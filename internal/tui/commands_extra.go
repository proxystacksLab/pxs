package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/share"
)

// extraSlashCommandNames is the dispatch surface implemented in this file.
// Keeping these handlers outside repl.go keeps the interactive input loop small.
var extraSlashCommandNames = map[string]bool{
	"/status":       true,
	"/config":       true,
	"/permissions":  true,
	"/hooks":        true,
	"/agents":       true,
	"/add-dir":      true,
	"/export":       true,
	"/output-style": true,
	"/statusline":   true,
	"/logout":       true,
}

func isExtraSlashCommand(cmd string) bool {
	return extraSlashCommandNames[strings.ToLower(strings.TrimSpace(cmd))]
}

func handleExtraSlashCommandTTY(
	se *engine.SessionEngine,
	cmdLine string,
	renderer *InlineRenderer,
	keyCh <-chan KeyEvent,
	resizeCh <-chan os.Signal,
	stdoutFD int,
) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 || !isExtraSlashCommand(fields[0]) {
		return false
	}
	cmd := strings.ToLower(fields[0])
	args := slashCommandArgs(cmdLine)

	if cmd == "/output-style" && args == "" {
		renderer.Commit(outputStyleSelectionLines(se, keyCh != nil)...)
		if keyCh == nil {
			return true
		}
		items := outputStylePopupItems(projectctx.OutputStyles(se.Cfg.WorkDir))
		if len(items) == 0 {
			return true
		}
		if chosen, ok := runSelectorModalTTY("Output Style", items, renderer, keyCh, resizeCh, stdoutFD); ok {
			se.Cfg.OutputStyle = chosen
			renderer.Commit(fmt.Sprintf("Output style set to %s (session only)", chosen))
		}
		return true
	}

	lines, _ := extraSlashLines(se, cmd, args)
	renderer.Commit(lines...)
	return true
}

func handleExtraSlashCommandNonTTY(se *engine.SessionEngine, cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 || !isExtraSlashCommand(fields[0]) {
		return false
	}
	cmd := strings.ToLower(fields[0])
	args := slashCommandArgs(cmdLine)
	lines, _ := extraSlashLines(se, cmd, args)
	for _, line := range lines {
		fmt.Println(StripANSI(line))
	}
	return true
}

func extraSlashLines(se *engine.SessionEngine, cmd, args string) ([]string, bool) {
	switch cmd {
	case "/status":
		return statusSlashLines(se), true
	case "/config":
		return configDumpLines(se), true
	case "/permissions":
		return permissionsSlashLines(se, args), true
	case "/hooks":
		return hooksSlashLines(se), true
	case "/agents":
		return agentsSlashLines(se), true
	case "/add-dir":
		return addDirSlashLines(se, args), true
	case "/export":
		path, err := exportConversationMarkdown(se, args)
		if err != nil {
			return []string{"Export failed: " + err.Error()}, true
		}
		return []string{"Exported conversation Markdown: " + path}, true
	case "/output-style":
		return outputStyleSlashLines(se, args), true
	case "/statusline":
		return statuslineSlashLines(se, args), true
	case "/logout":
		return logoutSlashLines(se), true
	}
	return nil, false
}

func statusSlashLines(se *engine.SessionEngine) []string {
	cfg := se.Cfg
	lines := []string{
		"Status",
		fmt.Sprintf("  Version         : %s (commit %s)", config.Version, config.Commit),
		fmt.Sprintf("  Session         : %s", se.SessionID()),
		fmt.Sprintf("  Working dir     : %s", cfg.WorkDir),
	}
	if len(cfg.AdditionalDirs) == 0 {
		lines = append(lines, "  Additional dirs : (none)")
	} else {
		lines = append(lines, "  Additional dirs : "+strings.Join(cfg.AdditionalDirs, ", "))
	}
	lines = append(lines,
		fmt.Sprintf("  Permission mode : %s", se.Policy.Mode()),
		fmt.Sprintf("  Fast model      : %s", cfg.Slots.Fast),
		fmt.Sprintf("  Main model      : %s", cfg.Slots.Main),
		fmt.Sprintf("  Plan model      : %s", cfg.Slots.Plan),
		fmt.Sprintf("  Effort          : %s", effortDisplay(cfg.ReasoningEffort)),
		fmt.Sprintf("  Sandbox         : %s", onOffLabel(cfg.Sandbox)),
	)

	if se.MCP == nil || len(se.MCP.Status()) == 0 {
		lines = append(lines, "  MCP servers     : (none connected)")
	} else {
		lines = append(lines, "  MCP servers     :")
		for _, srv := range se.MCP.Status() {
			lines = append(lines, fmt.Sprintf("    - %s: connected (%d tools)", srv.Name, len(srv.ToolNames)))
		}
	}
	if bal := se.Router.LastBalanceUSD(); bal != nil {
		lines = append(lines, fmt.Sprintf("  Last balance    : $%.2f", *bal))
	} else {
		lines = append(lines, "  Last balance    : unknown")
	}
	return lines
}

func onOffLabel(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func configDumpLines(se *engine.SessionEngine) []string {
	cfg := se.Cfg
	env := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		env[k] = v
		if isSensitiveEnvKey(k) {
			env[k] = maskSecret(v)
		}
	}

	statusLine := any(nil)
	if cfg.StatusLine != nil {
		statusLine = map[string]any{
			"type":    cfg.StatusLine.Type,
			"command": cfg.StatusLine.Command,
			"padding": cfg.StatusLine.Padding,
		}
	}
	payload := map[string]any{
		"api_key":                maskSecret(cfg.APIKey),
		"base_url":               cfg.BaseURL,
		"wire_protocol":          cfg.WireProtocol,
		"preset":                 cfg.Preset,
		"slots":                  cfg.Slots,
		"fallback_model":         cfg.FallbackModel,
		"permission_mode":        cfg.PermissionMode,
		"auto_compact":           cfg.AutoCompact,
		"max_turns":              cfg.MaxTurns,
		"sandbox":                cfg.Sandbox,
		"reasoning_effort":       effortDisplay(cfg.ReasoningEffort),
		"verbose":                cfg.Verbose,
		"session_id_override":    cfg.SessionIDOverride,
		"permission_prompt_tool": cfg.PermissionPromptTool,
		"work_dir":               cfg.WorkDir,
		"data_dir":               cfg.DataDir,
		"additional_directories": cfg.AdditionalDirs,
		"mcp_config_paths":       cfg.MCPConfigPaths,
		"settings_files":         loadedSettingsFilePaths(cfg),
		"output_style":           cfg.OutputStyle,
		"status_line":            statusLine,
		"env":                    env,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return []string{"Config serialization failed: " + err.Error()}
	}
	lines := []string{"Effective config (secrets masked):"}
	lines = append(lines, strings.Split(string(raw), "\n")...)
	return lines
}

func isSensitiveEnvKey(key string) bool {
	k := strings.ToUpper(key)
	return strings.Contains(k, "KEY") || strings.Contains(k, "TOKEN") || strings.Contains(k, "SECRET") || strings.Contains(k, "PASSWORD")
}

func maskSecret(secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return ""
	}
	r := []rune(secret)
	if len(r) <= 8 {
		return "***"
	}
	return string(r[:3]) + "***" + string(r[len(r)-4:])
}

func loadedSettingsFilePaths(cfg *config.Config) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(cfg.WorkDir, path)
		}
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		clean := filepath.Clean(path)
		if seen[clean] {
			return
		}
		if info, err := os.Stat(clean); err != nil || info.IsDir() {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}
	for _, p := range projectctx.SettingsPaths(cfg.WorkDir) {
		add(p)
	}
	for _, p := range cfg.SettingsPaths {
		add(p)
	}
	return out
}

func permissionsSlashLines(se *engine.SessionEngine, args string) []string {
	args = strings.TrimSpace(args)
	if args == "" {
		allow, ask, deny := se.Policy.Rules()
		lines := []string{"Permission rules:"}
		appendRuleSection := func(name string, rules []string) {
			lines = append(lines, "  "+name+":")
			if len(rules) == 0 {
				lines = append(lines, "    (none)")
				return
			}
			for _, rule := range rules {
				lines = append(lines, "    - "+rule)
			}
		}
		appendRuleSection("allow", allow)
		appendRuleSection("ask", ask)
		appendRuleSection("deny", deny)
		return lines
	}

	fields := strings.Fields(args)
	action := strings.ToLower(fields[0])
	rule := strings.TrimSpace(strings.TrimPrefix(args, fields[0]))
	if rule == "" || (action != "allow" && action != "ask" && action != "deny") {
		return []string{"Usage: /permissions [allow|ask|deny <rule>]"}
	}
	switch action {
	case "allow":
		se.Policy.AddRules([]string{rule}, nil)
	case "deny":
		se.Policy.AddRules(nil, []string{rule})
	case "ask":
		if adder, ok := any(se.Policy).(interface{ AddAskRules([]string) }); ok {
			adder.AddAskRules([]string{rule})
		} else if adder, ok := any(se.Policy).(interface{ AddAskRule(string) }); ok {
			adder.AddAskRule(rule)
		} else {
			return []string{"ask rules are configured in settings.json"}
		}
	}
	return []string{fmt.Sprintf("Added session %s rule: %s", action, rule)}
}

func hooksSlashLines(se *engine.SessionEngine) []string {
	if se.Compat == nil {
		return []string{"Hooks: (none configured)"}
	}
	summary := se.Compat.HookSummary()
	if len(summary) == 0 {
		return []string{"Hooks: (none configured)"}
	}
	events := make([]string, 0, len(summary))
	for event := range summary {
		events = append(events, event)
	}
	sort.Strings(events)
	lines := []string{"Hooks:"}
	for _, event := range events {
		lines = append(lines, fmt.Sprintf("  %-18s %d command(s)", event, summary[event]))
	}
	return lines
}

func agentsSlashLines(se *engine.SessionEngine) []string {
	lines := []string{
		"Subagents:",
		"  Built-in:",
		"    - Explore — fast read-only codebase search (model: fast slot; tools: Read, Glob, Grep, WebSearch, Diagnostics, LSP; source: built-in)",
		"    - Plan — deep architecture and implementation planning (model: plan slot; tools: Read, Glob, Grep, WebSearch, Diagnostics, LSP; source: built-in)",
		"    - Fork — general subtask with parent conversation context (model: main slot; tools: default toolset; source: built-in)",
	}
	custom := []projectctx.AgentDef(nil)
	if se.Compat != nil {
		custom = se.Compat.Agents
	}
	if len(custom) == 0 {
		lines = append(lines, "  Custom: (none)")
		return lines
	}
	lines = append(lines, "  Custom:")
	for _, agent := range custom {
		tools := strings.Join(agent.Tools, ", ")
		if tools == "" {
			tools = "default toolset"
		}
		model := strings.TrimSpace(agent.Model)
		if model == "" {
			model = "inherit"
		}
		desc := strings.TrimSpace(agent.Description)
		if desc == "" {
			desc = "Custom subagent"
		}
		lines = append(lines, fmt.Sprintf("    - %s — %s (model: %s; tools: %s; source: %s)",
			agent.Name, desc, model, tools, shortenHomePath(agent.Path)))
	}
	return lines
}

func addDirSlashLines(se *engine.SessionEngine, args string) []string {
	dir := unquoteCommandPath(strings.TrimSpace(args))
	if dir == "" {
		return []string{"Usage: /add-dir <path>"}
	}
	if err := se.AddWorkDir(dir); err != nil {
		return []string{"Add directory failed: " + err.Error()}
	}
	displayDir := dir
	if !filepath.IsAbs(displayDir) {
		displayDir = filepath.Join(se.Cfg.WorkDir, displayDir)
	}
	if abs, err := filepath.Abs(displayDir); err == nil {
		displayDir = abs
	}
	return []string{"Additional working directory added: " + filepath.Clean(displayDir)}
}

func unquoteCommandPath(path string) string {
	if len(path) >= 2 {
		if (path[0] == '"' && path[len(path)-1] == '"') || (path[0] == '\'' && path[len(path)-1] == '\'') {
			return path[1 : len(path)-1]
		}
	}
	return path
}

func outputStylePopupItems(styles []projectctx.OutputStyle) []PopupItem {
	items := make([]PopupItem, 0, len(styles))
	for _, style := range styles {
		desc := style.Description
		if style.Path != "" {
			if desc != "" {
				desc += " · "
			}
			desc += shortenHomePath(style.Path)
		}
		items = append(items, PopupItem{Label: style.Name, Description: desc, Value: style.Name})
	}
	return items
}

func outputStyleSelectionLines(se *engine.SessionEngine, interactive bool) []string {
	styles := projectctx.OutputStyles(se.Cfg.WorkDir)
	lines := []string{fmt.Sprintf("Output style: %s", outputStyleDisplay(se.Cfg.OutputStyle))}
	if len(styles) == 0 {
		return append(lines, "  (no output styles found)")
	}
	if interactive {
		lines = append(lines, "  Select a style from the picker, or use /output-style <name>:")
	} else {
		lines = append(lines, "  Available styles:")
	}
	for _, style := range styles {
		desc := style.Description
		if style.Path != "" {
			if desc != "" {
				desc += " · "
			}
			desc += shortenHomePath(style.Path)
		}
		lines = append(lines, fmt.Sprintf("    - %s — %s", style.Name, desc))
	}
	return lines
}

func outputStyleDisplay(name string) string {
	if strings.TrimSpace(name) == "" {
		return "default"
	}
	return name
}

func outputStyleSlashLines(se *engine.SessionEngine, args string) []string {
	args = strings.TrimSpace(args)
	if args == "" {
		return outputStyleSelectionLines(se, false)
	}
	name := canonicalOutputStyleName(se.Cfg.WorkDir, args)
	se.Cfg.OutputStyle = name
	return []string{fmt.Sprintf("Output style set to %s (session only)", name)}
}

func canonicalOutputStyleName(workDir, name string) string {
	for _, style := range projectctx.OutputStyles(workDir) {
		if strings.EqualFold(style.Name, name) {
			return style.Name
		}
	}
	return name
}

func statuslineSlashLines(se *engine.SessionEngine, args string) []string {
	args = strings.TrimSpace(args)
	if args == "" {
		if se.Cfg.StatusLine == nil || strings.TrimSpace(se.Cfg.StatusLine.Command) == "" {
			return []string{"Status line: default"}
		}
		return []string{fmt.Sprintf("Status line: %s command `%s`", se.Cfg.StatusLine.Type, se.Cfg.StatusLine.Command)}
	}
	if strings.EqualFold(args, "off") {
		se.Cfg.StatusLine = nil
		return []string{"Custom status line disabled (session only)"}
	}
	padding := 0
	if se.Cfg.StatusLine != nil {
		padding = se.Cfg.StatusLine.Padding
	}
	se.Cfg.StatusLine = &config.StatusLineConfig{Type: "command", Command: args, Padding: padding}
	return []string{"Custom status line command set (session only): " + args}
}

func logoutSlashLines(se *engine.SessionEngine) []string {
	if err := config.RemoveCredentials(); err != nil {
		return []string{"Logout failed: " + err.Error()}
	}
	return []string{"Signed out. Run /login to authenticate again."}
}

func exportConversationMarkdown(se *engine.SessionEngine, outPath string) (string, error) {
	if se == nil || se.Store == nil || se.Cfg == nil {
		return "", fmt.Errorf("session engine is not initialized")
	}
	sessionID := se.SessionID()
	if strings.TrimSpace(outPath) == "" {
		outPath = filepath.Join(se.Cfg.WorkDir, "pxs-export-"+sessionID+".md")
	} else {
		outPath = unquoteCommandPath(strings.TrimSpace(outPath))
		if !filepath.IsAbs(outPath) {
			outPath = filepath.Join(se.Cfg.WorkDir, outPath)
		}
	}
	outPath = filepath.Clean(outPath)

	entries, err := se.Store.LoadBranch(sessionID, "")
	if err != nil {
		return "", err
	}
	meta, _ := se.Store.GetSession(sessionID)
	title := "pxs Session Export"
	if meta != nil && strings.TrimSpace(meta.Title) != "" {
		title = meta.Title
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", markdownText(title))
	fmt.Fprintf(&b, "- Session: `%s`\n", sessionID)
	fmt.Fprintf(&b, "- Exported: `%s`\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- Workspace: `%s`\n\n", markdownInlineCode(se.Cfg.WorkDir))

	for _, entry := range entries {
		if entry.Kind == ir.EntryCompactBoundary {
			b.WriteString("---\n\n*Context compacted; earlier conversation preserved as a summary.*\n\n")
			continue
		}
		if entry.Kind != ir.EntryMessage || entry.Message == nil || entry.Message.IsMeta {
			continue
		}
		writeMessageMarkdown(&b, se, entry.Message)
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(outPath, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return outPath, nil
}

func writeMessageMarkdown(b *strings.Builder, se *engine.SessionEngine, m *ir.Message) {
	visible := false
	for _, block := range m.Content {
		if (block.Type == ir.BlockText && strings.TrimSpace(block.Text) != "") || block.Type == ir.BlockToolUse || block.Type == ir.BlockToolResult {
			visible = true
			break
		}
	}
	if !visible {
		return
	}
	role := "User"
	if m.Role == ir.RoleAssistant {
		role = "Assistant"
	}
	fmt.Fprintf(b, "## %s\n\n", role)
	for _, block := range m.Content {
		switch block.Type {
		case ir.BlockText:
			text := strings.TrimSpace(share.RedactSecrets(block.Text))
			if text != "" {
				b.WriteString(text + "\n\n")
			}
		case ir.BlockToolUse:
			fmt.Fprintf(b, "**Tool call:** `%s`\n\n", markdownInlineCode(toolUseSummary(se, block)))
		case ir.BlockToolResult:
			state := "completed"
			if block.IsError {
				state = "failed"
			}
			result := inlineWhitespace(share.RedactSecrets(block.ResultText()))
			if result != "" {
				fmt.Fprintf(b, "**Tool result (%s):** %s\n\n", state, markdownText(clipRunes(result, 180)))
			} else {
				fmt.Fprintf(b, "**Tool result:** %s\n\n", state)
			}
		}
	}
}

func toolUseSummary(se *engine.SessionEngine, block ir.ContentBlock) string {
	if se != nil && se.Registry != nil {
		if tool, ok := se.Registry.Lookup(block.Name); ok {
			if summary := strings.TrimSpace(tool.Summarize(block.Input)); summary != "" {
				return summary
			}
		}
	}
	var compacted bytes.Buffer
	if len(block.Input) > 0 && json.Compact(&compacted, block.Input) == nil {
		return fmt.Sprintf("%s(%s)", block.Name, clipRunes(compacted.String(), 160))
	}
	return block.Name
}

func inlineWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if max <= 0 || len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func markdownText(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func markdownInlineCode(s string) string {
	return strings.ReplaceAll(s, "`", "\\`")
}
