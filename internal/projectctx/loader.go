package projectctx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/pkg/shell"
)

const (
	maxCharsPerInstructionFile = 40_000
	maxIncludeDepth            = 5
)

// SkillMeta describes a discovered SKILL.md entry under .pxs/skills or ~/.pxs/skills.
type SkillMeta struct {
	Name        string
	Description string
	Path        string
}

// CustomCommand describes a markdown slash command loaded from .pxs/commands or ~/.pxs/commands.
type CustomCommand struct {
	Name        string
	Description string
	Template    string
	Path        string
}

// Expand substitutes $ARGUMENTS in the template or appends raw arguments if no placeholder is present.
func (c CustomCommand) Expand(args string) string {
	trimmedArgs := strings.TrimSpace(args)
	if strings.Contains(c.Template, "$ARGUMENTS") {
		return strings.ReplaceAll(c.Template, "$ARGUMENTS", trimmedArgs)
	}
	if trimmedArgs != "" {
		return c.Template + "\n\nArguments: " + trimmedArgs
	}
	return c.Template
}

// HookCommand describes a single command or prompt hook inside a HookEntry.
type HookCommand struct {
	Type    string `json:"type"`
	Command string `json:"command,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	Timeout int    `json:"timeout,omitempty"`
}

// HookEntry matches the settings.json hook command schema.
type HookEntry struct {
	Matcher string        `json:"matcher"`
	Hooks   []HookCommand `json:"hooks"`
}

// PermissionSettings is the merged permissions object from pxs settings files.
type PermissionSettings struct {
	Allow                 []string
	Ask                   []string
	Deny                  []string
	AdditionalDirectories []string
	DefaultMode           string
}

// Settings contains the non-hook settings keys consumed by the engine.
type Settings struct {
	Permissions PermissionSettings
	Env         map[string]string
	Model       string
	OutputStyle string
	StatusLine  *config.StatusLineConfig
}

type settingsFile struct {
	Permissions struct {
		Allow                      []string `json:"allow"`
		Ask                        []string `json:"ask"`
		Deny                       []string `json:"deny"`
		AdditionalDirectories      []string `json:"additionalDirectories"`
		AdditionalDirectoriesSnake []string `json:"additional_directories"`
		DefaultMode                string   `json:"defaultMode"`
	} `json:"permissions"`
	Env         map[string]string        `json:"env"`
	Model       string                   `json:"model"`
	OutputStyle string                   `json:"outputStyle"`
	StatusLine  *config.StatusLineConfig `json:"statusLine"`
	Hooks       struct {
		PreToolUse       []HookEntry `json:"PreToolUse"`
		PostToolUse      []HookEntry `json:"PostToolUse"`
		Stop             []HookEntry `json:"Stop"`
		UserPromptSubmit []HookEntry `json:"UserPromptSubmit"`
		SessionStart     []HookEntry `json:"SessionStart"`
		SessionEnd       []HookEntry `json:"SessionEnd"`
		PreCompact       []HookEntry `json:"PreCompact"`
		SubagentStop     []HookEntry `json:"SubagentStop"`
		Notification     []HookEntry `json:"Notification"`
	} `json:"hooks"`
}

func readSettingsFile(path string) (settingsFile, bool) {
	var sf settingsFile
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &sf) != nil {
		return sf, false
	}
	return sf, true
}

func appendMergedStrings(dst, src []string) []string {
	seen := make(map[string]bool, len(dst)+len(src))
	for _, v := range dst {
		seen[v] = true
	}
	for _, v := range src {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		dst = append(dst, v)
	}
	return dst
}

func settingsPathsWithExtras(absWork string, extraPaths []string) []string {
	paths := append([]string(nil), SettingsPaths(absWork)...)
	for _, p := range extraPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(absWork, p)
		}
		paths = append(paths, filepath.Clean(p))
	}
	return paths
}

// LoadSettings reads user, project, local, and caller-supplied settings files in ascending precedence.
func LoadSettings(workDir string, extraPaths []string) Settings {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	paths := settingsPathsWithExtras(absWork, extraPaths)

	var out Settings
	sharedProjectSettings := filepath.Clean(filepath.Join(absWork, ".pxs", "settings.json"))
	for _, path := range paths {
		sf, ok := readSettingsFile(path)
		if !ok {
			continue
		}
		// The shared project file is committed to the repository, so a freshly cloned
		// (possibly untrusted) repo must not be able to silently switch the user into
		// bypass mode. Bypass is honoured only from user, local, or explicit --settings files.
		if filepath.Clean(path) == sharedProjectSettings {
			if mode, ok := config.NormalizePermissionMode(sf.Permissions.DefaultMode); ok && mode == config.PermYolo {
				sf.Permissions.DefaultMode = ""
			}
		}
		out.Permissions.Allow = appendMergedStrings(out.Permissions.Allow, sf.Permissions.Allow)
		out.Permissions.Ask = appendMergedStrings(out.Permissions.Ask, sf.Permissions.Ask)
		out.Permissions.Deny = appendMergedStrings(out.Permissions.Deny, sf.Permissions.Deny)
		out.Permissions.AdditionalDirectories = appendMergedStrings(out.Permissions.AdditionalDirectories, sf.Permissions.AdditionalDirectories)
		out.Permissions.AdditionalDirectories = appendMergedStrings(out.Permissions.AdditionalDirectories, sf.Permissions.AdditionalDirectoriesSnake)
		if strings.TrimSpace(sf.Permissions.DefaultMode) != "" {
			out.Permissions.DefaultMode = strings.TrimSpace(sf.Permissions.DefaultMode)
		}
		if len(sf.Env) > 0 {
			if out.Env == nil {
				out.Env = make(map[string]string, len(sf.Env))
			}
			for k, v := range sf.Env {
				out.Env[k] = v
			}
		}
		if strings.TrimSpace(sf.Model) != "" {
			out.Model = strings.TrimSpace(sf.Model)
		}
		if strings.TrimSpace(sf.OutputStyle) != "" {
			out.OutputStyle = strings.TrimSpace(sf.OutputStyle)
		}
		if sf.StatusLine != nil {
			cp := *sf.StatusLine
			out.StatusLine = &cp
		}
	}
	return out
}

// AgentDef describes a custom subagent loaded from .pxs/agents/*.md (Markdown with YAML frontmatter).
type AgentDef struct {
	Name        string
	Description string
	Model       string   // "", "inherit", "sonnet", "opus", "haiku", or an explicit model ID
	Tools       []string // empty means inherit the default subagent toolset
	Prompt      string
	Path        string
}

// Bundle holds all instructions, skills, custom commands, agents, and lifecycle hooks discovered for a workspace.
type Bundle struct {
	WorkDir           string
	Instructions      string
	Skills            []SkillMeta
	Commands          []CustomCommand
	Agents            []AgentDef
	PreToolUse        []HookEntry
	PostToolUse       []HookEntry
	StopHooks         []HookEntry
	UserPromptHooks   []HookEntry
	SessionStartHooks []HookEntry
	SessionEndHooks   []HookEntry
	PreCompactHooks   []HookEntry
	SubagentStopHooks []HookEntry
	NotificationHooks []HookEntry
	PromptEvaluator   func(ctx context.Context, prompt string) (string, error)
}

func countHookCommands(entries []HookEntry) int {
	count := 0
	for _, entry := range entries {
		for _, h := range entry.Hooks {
			if (strings.EqualFold(strings.TrimSpace(h.Type), "prompt") && strings.TrimSpace(h.Prompt) != "") || strings.TrimSpace(h.Command) != "" {
				count++
			}
		}
	}
	return count
}

// HookSummary reports how many executable hook commands are configured per lifecycle event.
func (b *Bundle) HookSummary() map[string]int {
	out := make(map[string]int)
	if b == nil {
		return out
	}
	for event, entries := range map[string][]HookEntry{
		"PreToolUse":       b.PreToolUse,
		"PostToolUse":      b.PostToolUse,
		"Stop":             b.StopHooks,
		"UserPromptSubmit": b.UserPromptHooks,
		"SessionStart":     b.SessionStartHooks,
		"SessionEnd":       b.SessionEndHooks,
		"PreCompact":       b.PreCompactHooks,
		"SubagentStop":     b.SubagentStopHooks,
		"Notification":     b.NotificationHooks,
	} {
		if n := countHookCommands(entries); n > 0 {
			out[event] = n
		}
	}
	return out
}

// Load discovers 4-tier AGENTS.md (alias AGENT.md) / .pxs/rules/*.md instruction files,
// resolves @path includes safely, indexes SKILL.md files, and loads .pxs/settings.json hooks.
func Load(workDir string) *Bundle {
	return LoadWithSettingsPaths(workDir, nil)
}

// LoadWithSettingsPaths is Load plus additional settings files applied after the standard files.
func LoadWithSettingsPaths(workDir string, extraSettingsPaths []string) *Bundle {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	b := &Bundle{WorkDir: absWork}

	var sections []string
	seenFiles := make(map[string]bool)

	addFile := func(label, p string) {
		clean := filepath.Clean(p)
		if seenFiles[clean] {
			return
		}
		info, err := os.Stat(clean)
		if err != nil || info.IsDir() {
			return
		}
		seenFiles[clean] = true
		visited := map[string]bool{clean: true}
		content := readWithIncludes(clean, 0, visited)
		content = strings.TrimSpace(content)
		if content == "" {
			return
		}
		sections = append(sections, fmt.Sprintf("<!-- %s (%s) -->\n%s", label, clean, content))
	}

	// Tier 1: Managed organization policy
	addFile("Managed Policy", "/etc/pxs/AGENTS.md")

	// Tier 2: User global instructions (~/.pxs/AGENTS.md or $PXS_HOME/AGENTS.md)
	if ud := userDir(); ud != "" {
		addFile("User Global AGENTS.md", filepath.Join(ud, "AGENTS.md"))
	}

	// Tier 3: Ancestor chain from root -> workDir
	for _, dir := range ancestorChain(absWork) {
		// AGENTS.md is the cross-tool open standard; AGENT.md is accepted as an alias.
		addFile("Project Instructions", filepath.Join(dir, "AGENTS.md"))
		addFile("Project Instructions", filepath.Join(dir, "AGENT.md"))

		rulesDir := filepath.Join(dir, ".pxs", "rules")
		if entries, err := os.ReadDir(rulesDir); err == nil {
			var names []string
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, name := range names {
				addFile("Rule "+name, filepath.Join(rulesDir, name))
			}
		}
	}

	// Tier 4: Local private instructions
	addFile("Local Instructions", filepath.Join(absWork, "AGENTS.local.md"))

	// Discover skills and custom slash commands
	b.Skills = discoverSkills(absWork)
	b.Commands = discoverCommands(absWork)
	b.Agents = discoverAgents(absWork)
	if len(b.Skills) > 0 {
		var sb strings.Builder
		sb.WriteString("Available Skills (invoke by name via the Skill tool when relevant, or Read the SKILL.md path):\n")
		for _, sk := range b.Skills {
			fmt.Fprintf(&sb, "- %s (%s): %s\n", sk.Name, sk.Path, sk.Description)
		}
		sections = append(sections, sb.String())
	}
	if len(b.Commands) > 0 {
		var sb strings.Builder
		sb.WriteString("Available Custom Commands (user-invocable as /<name>, or invoke via the Skill tool):\n")
		for _, cmd := range b.Commands {
			fmt.Fprintf(&sb, "- %s: %s\n", cmd.Name, cmd.Description)
		}
		sections = append(sections, sb.String())
	}

	b.Instructions = strings.Join(sections, "\n\n")
	b.loadSettingsHooks(absWork, extraSettingsPaths)
	return b
}

func readWithIncludes(absPath string, depth int, visited map[string]bool) string {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return ""
	}
	text := string(raw)
	if len(text) > maxCharsPerInstructionFile {
		text = text[:maxCharsPerInstructionFile] + "\n...[truncated at 40,000 chars]"
	}
	if depth >= maxIncludeDepth {
		return text
	}

	baseDir := filepath.Dir(absPath)
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	inFence := false
	var out []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		out = append(out, line)
		if inFence {
			continue
		}

		// Expand standalone @path/to/file.md directives outside fenced code blocks
		if strings.HasPrefix(trimmed, "@") && !strings.ContainsAny(trimmed, " \t") && len(trimmed) > 2 {
			ref := strings.TrimPrefix(trimmed, "@")
			var target string
			if strings.HasPrefix(ref, "~/") {
				if home, err := os.UserHomeDir(); err == nil {
					target = filepath.Join(home, ref[2:])
				}
			} else if filepath.IsAbs(ref) {
				target = filepath.Clean(ref)
			} else {
				target = filepath.Clean(filepath.Join(baseDir, ref))
			}
			if target != "" && !visited[target] {
				if info, err := os.Stat(target); err == nil && !info.IsDir() {
					visited[target] = true
					included := readWithIncludes(target, depth+1, visited)
					if strings.TrimSpace(included) != "" {
						out = append(out, fmt.Sprintf("<!-- Included from %s -->\n%s", target, included))
					}
				}
			}
		}
	}
	return strings.Join(out, "\n")
}

func ancestorChain(absWork string) []string {
	var rev []string
	cur := filepath.Clean(absWork)
	for {
		rev = append(rev, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func discoverSkills(absWork string) []SkillMeta {
	roots := pxsRoots(absWork, "skills")

	seen := make(map[string]bool)
	var out []SkillMeta
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			skillFile := filepath.Join(root, e.Name(), "SKILL.md")
			raw, err := os.ReadFile(skillFile)
			if err != nil {
				continue
			}
			name, desc := parseSimpleFrontmatter(string(raw), e.Name())
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, SkillMeta{
				Name:        name,
				Description: desc,
				Path:        skillFile,
			})
		}
	}
	return out
}

func discoverCommands(absWork string) []CustomCommand {
	roots := pxsRoots(absWork, "commands")

	byName := make(map[string]CustomCommand)
	addCommandFile := func(name, p string) {
		raw, err := os.ReadFile(p)
		if err != nil {
			return
		}
		desc, body := parseCommandFrontmatterAndBody(string(raw))
		if strings.TrimSpace(body) == "" {
			return
		}
		byName[name] = CustomCommand{
			Name:        name,
			Description: desc,
			Template:    body,
			Path:        p,
		}
	}

	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				subEntries, serr := os.ReadDir(filepath.Join(root, e.Name()))
				if serr != nil {
					continue
				}
				for _, se := range subEntries {
					if !se.IsDir() && strings.HasSuffix(strings.ToLower(se.Name()), ".md") {
						stem := strings.TrimSuffix(se.Name(), filepath.Ext(se.Name()))
						addCommandFile(e.Name()+":"+stem, filepath.Join(root, e.Name(), se.Name()))
					}
				}
				continue
			}
			if strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
				addCommandFile(stem, filepath.Join(root, e.Name()))
			}
		}
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]CustomCommand, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

func discoverAgents(absWork string) []AgentDef {
	roots := pxsRoots(absWork, "agents")

	byName := make(map[string]AgentDef)
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			p := filepath.Join(root, e.Name())
			raw, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			fields, body := parseFrontmatterFields(string(raw))
			name := strings.TrimSpace(fields["name"])
			if name == "" {
				name = strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			}
			desc := strings.TrimSpace(fields["description"])
			if desc == "" {
				desc = "Custom subagent"
			}
			if strings.TrimSpace(body) == "" && fields["description"] == "" {
				continue
			}
			byName[name] = AgentDef{
				Name:        name,
				Description: desc,
				Model:       strings.ToLower(strings.TrimSpace(fields["model"])),
				Tools:       splitToolList(fields["tools"]),
				Prompt:      body,
				Path:        p,
			}
		}
	}

	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]AgentDef, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out
}

// parseFrontmatterFields extracts simple `key: value` YAML frontmatter and returns the remaining body.
func parseFrontmatterFields(content string) (map[string]string, string) {
	fields := make(map[string]string)
	trimmed := strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if !strings.HasPrefix(trimmed, "---") {
		return fields, trimmed
	}
	rest := trimmed[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return fields, trimmed
	}
	for _, line := range strings.Split(rest[:end], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		fields[key] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return fields, strings.TrimSpace(rest[end+4:])
}

func splitToolList(s string) []string {
	s = strings.Trim(strings.TrimSpace(s), "[]")
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		t := strings.Trim(strings.TrimSpace(part), `"'`)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseCommandFrontmatterAndBody(content string) (desc, body string) {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	trimmed := strings.TrimSpace(norm)
	body = trimmed

	if strings.HasPrefix(trimmed, "---") {
		rest := strings.TrimPrefix(trimmed, "---")
		if strings.HasPrefix(rest, "\n") {
			rest = rest[1:]
		}
		if end := strings.Index(rest, "\n---"); end >= 0 {
			header := rest[:end]
			for _, line := range strings.Split(header, "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				if strings.TrimSpace(strings.ToLower(k)) == "description" {
					desc = strings.Trim(strings.TrimSpace(v), `"'`)
				}
			}
			body = strings.TrimSpace(rest[end+4:])
		}
	}

	if desc == "" {
		for _, line := range strings.Split(body, "\n") {
			l := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if l != "" {
				if len(l) > 72 {
					l = l[:69] + "..."
				}
				desc = l
				break
			}
		}
	}
	if desc == "" {
		desc = "Custom command"
	}
	return desc, body
}

func parseSimpleFrontmatter(content, fallbackName string) (string, string) {
	name := fallbackName
	desc := "Custom skill"
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "---") {
		return name, desc
	}
	rest := trimmed[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return name, desc
	}
	header := rest[:end]
	for _, line := range strings.Split(header, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(strings.ToLower(k))
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "name":
			if v != "" {
				name = v
			}
		case "description":
			if v != "" {
				desc = v
			}
		}
	}
	return name, desc
}

func (b *Bundle) loadSettingsHooks(absWork string, extraPaths []string) {
	for _, p := range settingsPathsWithExtras(absWork, extraPaths) {
		cfg, ok := readSettingsFile(p)
		if !ok {
			continue
		}
		b.PreToolUse = append(b.PreToolUse, cfg.Hooks.PreToolUse...)
		b.PostToolUse = append(b.PostToolUse, cfg.Hooks.PostToolUse...)
		b.StopHooks = append(b.StopHooks, cfg.Hooks.Stop...)
		b.UserPromptHooks = append(b.UserPromptHooks, cfg.Hooks.UserPromptSubmit...)
		b.SessionStartHooks = append(b.SessionStartHooks, cfg.Hooks.SessionStart...)
		b.SessionEndHooks = append(b.SessionEndHooks, cfg.Hooks.SessionEnd...)
		b.PreCompactHooks = append(b.PreCompactHooks, cfg.Hooks.PreCompact...)
		b.SubagentStopHooks = append(b.SubagentStopHooks, cfg.Hooks.SubagentStop...)
		b.NotificationHooks = append(b.NotificationHooks, cfg.Hooks.Notification...)
	}
}

// RunPreToolUse executes matching PreToolUse hooks; exit code 2 or JSON deny/stop vetoes tool execution.
func (b *Bundle) RunPreToolUse(ctx context.Context, toolName string, input json.RawMessage) error {
	out, err := b.RunPreToolUseAdvanced(ctx, toolName, input)
	if err != nil {
		return err
	}
	if out.StopContinue {
		if reason := strings.TrimSpace(out.StopReason); reason != "" {
			return fmt.Errorf("%s", reason)
		}
		if reason := strings.TrimSpace(out.Reason); reason != "" {
			return fmt.Errorf("%s", reason)
		}
		return fmt.Errorf("blocked by PreToolUse hook")
	}
	if out.PermissionDecision == "deny" {
		if reason := strings.TrimSpace(out.Reason); reason != "" {
			return fmt.Errorf("%s", reason)
		}
		return fmt.Errorf("blocked by PreToolUse hook")
	}
	return nil
}

func (b *Bundle) RunPostToolUse(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool) {
	_ = b.RunPostToolUseAdvanced(ctx, toolName, input, output, isErr)
}

// RunUserPromptSubmit executes UserPromptSubmit hooks; exit code 2 or JSON block vetoes submission.
func (b *Bundle) RunUserPromptSubmit(ctx context.Context, sessionID, prompt string) error {
	_, err := b.RunUserPromptSubmitWithContext(ctx, sessionID, prompt)
	return err
}

// RunUserPromptSubmitWithContext runs UserPromptSubmit hooks, returning stdout or structured
// JSON additionalContext from successful hooks as additional model context; exit code 2 or
// structured JSON block/ok:false/continue:false vetoes the prompt with reason.
func (b *Bundle) RunUserPromptSubmitWithContext(ctx context.Context, sessionID, prompt string) (string, error) {
	if b == nil || len(b.UserPromptHooks) == 0 {
		return "", nil
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "UserPromptSubmit",
		"session_id":      sessionID,
		"prompt":          prompt,
		"cwd":             b.WorkDir,
	})
	var extra []string
	for _, h := range b.UserPromptHooks {
		for _, cmdSpec := range h.Hooks {
			stdout, stderr, code, ran := b.execHookSpec(ctx, cmdSpec, payload)
			if !ran {
				continue
			}
			if code == 2 {
				msg := strings.TrimSpace(stderr)
				if msg == "" {
					msg = strings.TrimSpace(stdout)
				}
				if msg == "" {
					msg = "blocked by UserPromptSubmit hook"
				}
				return "", fmt.Errorf("%s", msg)
			}
			if code != 0 {
				continue
			}
			trimmed := strings.TrimSpace(stdout)
			if trimmed == "" {
				continue
			}
			if parsed, ok := parseHookJSON(trimmed); ok {
				if parsed.Continue != nil && !*parsed.Continue {
					reason := firstNonEmptyTrimmed(parsed.StopReason, parsed.Reason, "blocked by UserPromptSubmit hook")
					return "", fmt.Errorf("%s", reason)
				}
				if isJSONDenyOrBlock(parsed) {
					reason := firstNonEmptyTrimmed(parsed.Reason, hookSpecificReason(parsed), "blocked by UserPromptSubmit hook")
					return "", fmt.Errorf("%s", reason)
				}
				extra = appendHookJSONContexts(extra, parsed)
				continue
			}
			extra = append(extra, trimmed)
		}
	}
	return strings.Join(extra, "\n"), nil
}

// RunSessionStart runs SessionStart hooks (matcher = source: startup|resume|clear|compact)
// and returns their combined stdout to inject as session context.
func (b *Bundle) RunSessionStart(ctx context.Context, sessionID, source string) string {
	if b == nil || len(b.SessionStartHooks) == 0 {
		return ""
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "SessionStart",
		"session_id":      sessionID,
		"source":          source,
		"cwd":             b.WorkDir,
	})
	return b.runHooksCollect(ctx, b.SessionStartHooks, source, payload)
}

// RunSessionEnd runs SessionEnd hooks (matcher = reason) on a best-effort five-second budget.
func (b *Bundle) RunSessionEnd(ctx context.Context, sessionID, reason string) {
	if b == nil || len(b.SessionEndHooks) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "SessionEnd",
		"session_id":      sessionID,
		"reason":          reason,
		"cwd":             b.WorkDir,
	})
	hookCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = b.runHooksCollect(hookCtx, b.SessionEndHooks, reason, payload)
}

// RunPreCompact runs PreCompact hooks (matcher = trigger: manual|auto) before context compaction.
func (b *Bundle) RunPreCompact(ctx context.Context, sessionID, trigger string) {
	if b == nil || len(b.PreCompactHooks) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "PreCompact",
		"session_id":      sessionID,
		"trigger":         trigger,
		"cwd":             b.WorkDir,
	})
	_ = b.runHooksCollect(ctx, b.PreCompactHooks, trigger, payload)
}

// RunSubagentStop runs SubagentStop hooks after an Agent tool subagent finishes.
func (b *Bundle) RunSubagentStop(ctx context.Context, sessionID, agentType string) {
	if b == nil || len(b.SubagentStopHooks) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "SubagentStop",
		"session_id":      sessionID,
		"agent_type":      agentType,
		"cwd":             b.WorkDir,
	})
	_ = b.runHooksCollect(ctx, b.SubagentStopHooks, agentType, payload)
}

// RunNotification runs Notification hooks (e.g. when pxs needs the user's permission).
func (b *Bundle) RunNotification(ctx context.Context, sessionID, message string) {
	if b == nil || len(b.NotificationHooks) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "Notification",
		"session_id":      sessionID,
		"message":         message,
		"cwd":             b.WorkDir,
	})
	_ = b.runHooksCollect(ctx, b.NotificationHooks, "", payload)
}

func (b *Bundle) runHooksCollect(ctx context.Context, hooks []HookEntry, matchValue string, payload []byte) string {
	var parts []string
	for _, h := range hooks {
		if matchValue != "" && !hookMatches(h.Matcher, matchValue) {
			continue
		}
		for _, cmdSpec := range h.Hooks {
			if cmdSpec.Command == "" {
				continue
			}
			stdout, _, code := runHookCmdFull(ctx, b.WorkDir, cmdSpec.Command, payload)
			if code == 0 && strings.TrimSpace(stdout) != "" {
				parts = append(parts, strings.TrimSpace(stdout))
			}
		}
	}
	return strings.Join(parts, "\n")
}

func (b *Bundle) RunStop(ctx context.Context, sessionID string) {
	if b == nil || len(b.StopHooks) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "Stop",
		"session_id":      sessionID,
		"cwd":             b.WorkDir,
	})
	for _, h := range b.StopHooks {
		for _, cmdSpec := range h.Hooks {
			if cmdSpec.Command != "" {
				_, _ = runHookCmd(ctx, b.WorkDir, cmdSpec.Command, payload)
			}
		}
	}
}

// HasPreToolUseMatch reports whether any executable PreToolUse hook matches toolName.
func (b *Bundle) HasPreToolUseMatch(toolName string) bool {
	if b == nil {
		return false
	}
	for _, entry := range b.PreToolUse {
		if !hookMatches(entry.Matcher, toolName) {
			continue
		}
		for _, h := range entry.Hooks {
			if (strings.EqualFold(strings.TrimSpace(h.Type), "prompt") && strings.TrimSpace(h.Prompt) != "") ||
				strings.TrimSpace(h.Command) != "" {
				return true
			}
		}
	}
	return false
}

func hookMatches(matcher, toolName string) bool {
	matcher = strings.TrimSpace(matcher)
	if matcher == "" || matcher == "*" {
		return true
	}
	for _, part := range strings.Split(matcher, "|") {
		if strings.TrimSpace(part) == toolName {
			return true
		}
	}
	return false
}

func runHookCmd(ctx context.Context, workDir, cmdLine string, stdinJSON []byte) (string, int) {
	_, stderr, code := runHookCmdFull(ctx, workDir, cmdLine, stdinJSON)
	if code == 0 {
		return "", 0
	}
	return stderr, code
}

func runHookCmdFull(ctx context.Context, workDir, cmdLine string, stdinJSON []byte) (string, string, int) {
	return runHookCmdFullWithTimeout(ctx, workDir, cmdLine, stdinJSON, 15*time.Second)
}

func runHookCmdFullWithTimeout(ctx context.Context, workDir, cmdLine string, stdinJSON []byte, timeout time.Duration) (string, string, int) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	hCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shellBin, shellArgsFor, _ := shell.Resolve()
	cmd := exec.CommandContext(hCtx, shellBin, shellArgsFor(cmdLine)...)
	cmd.Dir = workDir
	cmd.Stdin = bytes.NewReader(stdinJSON)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var exitErr *exec.ExitError
	if ok := asExitError(err, &exitErr); ok {
		return stdout.String(), stderr.String(), exitErr.ExitCode()
	}
	return stdout.String(), err.Error(), 1
}

func asExitError(err error, target **exec.ExitError) bool {
	e, ok := err.(*exec.ExitError)
	if ok {
		*target = e
	}
	return ok
}
