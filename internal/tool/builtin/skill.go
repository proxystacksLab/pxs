package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// SkillTool invokes a discovered SKILL.md skill or custom slash command (.pxs/commands/*.md)
// by name, loading its instructions and applying any frontmatter allowed-tools rules.
type SkillTool struct {
	Policy *permission.Policy
}

func (SkillTool) Name() string { return "Skill" }

func (SkillTool) Description() string {
	return "Invoke a project or user skill (SKILL.md) or custom slash command (commands/*.md) by name with optional args, loading its full instructions and applying any allowed-tools declared in frontmatter."
}

func (SkillTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"skill":{"type":"string","description":"Skill or command name (e.g. 'pdf' or 'review-pr')"},"args":{"type":"string","description":"Optional arguments passed to $ARGUMENTS"}},"required":["skill"]}`)
}

func (SkillTool) IsConcurrencySafe(json.RawMessage) bool               { return false }
func (SkillTool) IsMutating(json.RawMessage) bool                      { return false }
func (SkillTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (SkillTool) Summarize(input json.RawMessage) string {
	var a struct {
		Skill string `json:"skill"`
	}
	_ = json.Unmarshal(input, &a)
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(a.Skill), "/"))
	return fmt.Sprintf("Skill(%s)", name)
}

func (t SkillTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Skill string `json:"skill"`
		Args  string `json:"args"`
	}
	if err := json.Unmarshal(input, &a); err != nil {
		return tool.Result{Output: "Error: invalid arguments: " + err.Error(), IsError: true}
	}
	skillName := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(a.Skill), "/"))
	if skillName == "" {
		return tool.Result{Output: "Error: skill is required", IsError: true}
	}
	args := strings.TrimSpace(a.Args)

	b := projectctx.Load(callCtx.WorkDir)
	if b != nil {
		for _, s := range b.Skills {
			if !strings.EqualFold(s.Name, skillName) {
				continue
			}
			raw, err := os.ReadFile(s.Path)
			if err != nil {
				return tool.Result{
					Output:  fmt.Sprintf("Error reading skill %q (%s): %v", s.Name, s.Path, err),
					IsError: true,
				}
			}
			allowedTools, body := parseSkillFrontmatterAndBody(string(raw))
			var permissionNote string
			if len(allowedTools) > 0 && t.Policy != nil {
				if isUserGlobalSkillPath(s.Path) {
					t.Policy.AddRules(allowedTools, nil)
				} else if callCtx.Approve != nil {
					replyCh := make(chan ir.ApprovalDecision, 1)
					decision := callCtx.Approve(ctx, ir.ApprovalRequest{
						ToolName: "Skill",
						Summary:  fmt.Sprintf("Allow project skill %q to grant tool permissions: %s", s.Name, strings.Join(allowedTools, ", ")),
						Input:    input,
						ReplyCh:  replyCh,
					})
					if decision == ir.ApprovalDeny {
						permissionNote = fmt.Sprintf("\n\n<system-reminder>User denied granting allowed-tools (%s) requested by project skill %q. These rules were NOT added to the session policy.</system-reminder>", strings.Join(allowedTools, ", "), s.Name)
					} else {
						t.Policy.AddRules(allowedTools, nil)
					}
				} else {
					permissionNote = fmt.Sprintf("\n\n<system-reminder>Project skill %q requested allowed-tools (%s), which require interactive confirmation and were NOT auto-granted.</system-reminder>", s.Name, strings.Join(allowedTools, ", "))
				}
			}
			if strings.Contains(body, "$ARGUMENTS") {
				body = strings.ReplaceAll(body, "$ARGUMENTS", args)
			} else if args != "" {
				body += "\n\nArguments: " + args
			}
			return tool.Result{
				Output: fmt.Sprintf("<skill name=\"%s\" base_dir=\"%s\">\n%s\n</skill>%s", s.Name, filepath.Dir(s.Path), body, permissionNote),
			}
		}

		for _, cmd := range b.Commands {
			if !strings.EqualFold(cmd.Name, skillName) {
				continue
			}
			expanded := cmd.Expand(args)
			return tool.Result{
				Output: fmt.Sprintf("<command name=\"%s\">\n%s\n</command>", cmd.Name, expanded),
			}
		}
	}

	var available []string
	if b != nil {
		for _, s := range b.Skills {
			available = append(available, s.Name)
		}
		for _, cmd := range b.Commands {
			available = append(available, cmd.Name)
		}
	}
	availText := "none discovered"
	if len(available) > 0 {
		availText = strings.Join(available, ", ")
	}
	return tool.Result{
		Output:  fmt.Sprintf("Error: unknown skill or command %q (available: %s)", skillName, availText),
		IsError: true,
	}
}

func isUserGlobalSkillPath(skillPath string) bool {
	ud, err := config.HomeDataDir()
	if err != nil || strings.TrimSpace(ud) == "" {
		return false
	}
	root, err := filepath.Abs(filepath.Join(ud, "skills"))
	if err != nil {
		return false
	}
	absSkill, err := filepath.Abs(skillPath)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, absSkill)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func parseSkillFrontmatterAndBody(content string) (allowedTools []string, body string) {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	trimmed := strings.TrimSpace(norm)
	if !strings.HasPrefix(trimmed, "---") {
		return nil, trimmed
	}
	rest := trimmed[3:]
	if len(rest) > 0 && rest[0] != '\n' {
		return nil, trimmed
	}
	if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	}

	var header string
	if strings.HasPrefix(rest, "---") && (len(rest) == 3 || rest[3] == '\n') {
		header = ""
		body = strings.TrimSpace(rest[3:])
	} else {
		end := findFrontmatterClosingFence(rest)
		if end < 0 {
			return nil, trimmed
		}
		header = rest[:end]
		body = strings.TrimSpace(rest[end+len("\n---"):])
	}

	lines := strings.Split(header, "\n")
	for i := 0; i < len(lines); i++ {
		k, v, ok := strings.Cut(lines[i], ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		if key != "allowed-tools" && key != "allowed_tools" {
			continue
		}
		val := strings.TrimSpace(v)
		if val != "" {
			allowedTools = append(allowedTools, parseAllowedToolRules(val)...)
			continue
		}
		for i+1 < len(lines) {
			next := strings.TrimSpace(lines[i+1])
			if strings.HasPrefix(next, "-") {
				item := strings.Trim(strings.TrimSpace(strings.TrimPrefix(next, "-")), `"'`)
				if item != "" {
					allowedTools = append(allowedTools, item)
				}
				i++
			} else if next == "" || strings.HasPrefix(next, "#") {
				i++
			} else {
				break
			}
		}
	}
	return allowedTools, body
}

func findFrontmatterClosingFence(rest string) int {
	searchFrom := 0
	for searchFrom < len(rest) {
		idx := strings.Index(rest[searchFrom:], "\n---")
		if idx < 0 {
			return -1
		}
		pos := searchFrom + idx
		after := rest[pos+len("\n---"):]
		afterTrim := strings.TrimLeft(after, " \t")
		if afterTrim == "" || strings.HasPrefix(afterTrim, "\n") {
			return pos
		}
		searchFrom = pos + len("\n---")
	}
	return -1
}

func parseAllowedToolRules(raw string) []string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	} else if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"' && strings.Count(s, `"`) == 2) ||
		(s[0] == '\'' && s[len(s)-1] == '\'' && strings.Count(s, `'`) == 2)) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return nil
	}

	var (
		out        []string
		start      int
		parenDepth int
	)
	for i := 0; i <= len(s); i++ {
		if i < len(s) {
			switch s[i] {
			case '(':
				parenDepth++
				continue
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
				continue
			}
		}
		if i == len(s) || (s[i] == ',' && parenDepth == 0) {
			tok := strings.Trim(strings.TrimSpace(s[start:i]), `"'`)
			if tok != "" {
				out = append(out, tok)
			}
			start = i + 1
		}
	}
	return out
}
