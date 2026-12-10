package acp

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
)

type acpSlashCommand struct {
	Name        string
	Description string
	HasArg      bool
}

var acpBuiltinSlashCommands = []acpSlashCommand{
	{Name: "/help", Description: "Show keyboard shortcuts & slash commands"},
	{Name: "/mode", Description: "Select permission mode (default, auto-edit, plan, bypass)", HasArg: true},
	{Name: "/bypass", Description: "Toggle bypass permissions mode (⏵⏵ bypass permissions on)", HasArg: true},
	{Name: "/preset", Description: "Switch 3-slot ProxyStacks preset (hybrid, flagship, ...)", HasArg: true},
	{Name: "/model", Description: "Pick or override Fast/Main/Plan slot models", HasArg: true},
	{Name: "/effort", Description: "Select reasoning effort (low, medium, high, max, off, auto)", HasArg: true},
	{Name: "/sandbox", Description: "Toggle OS command sandboxing", HasArg: true},
	{Name: "/resume", Description: "Pick and resume a saved DAG session", HasArg: true},
	{Name: "/undo", Description: "Rollback last turn's conversation & workspace files"},
	{Name: "/rewind", Description: "Rewind conversation and workspace to a turn checkpoint"},
	{Name: "/diff", Description: "Show colored unified diff of session file changes"},
	{Name: "/compact", Description: "Compact conversation history via Fast slot"},
	{Name: "/cost", Description: "Show token usage, cache hit ratio & ProxyStacks savings"},
	{Name: "/context", Description: "Show context-window usage breakdown"},
	{Name: "/doctor", Description: "Check workspace, sandbox, gateway, MCP & instructions health"},
	{Name: "/review", Description: "Review current git status and diff for bugs", HasArg: true},
	{Name: "/todo", Description: "Display active task checklist"},
	{Name: "/init", Description: "Analyze the codebase and create/update AGENTS.md"},
	{Name: "/memory", Description: "Show memory files · prefix a prompt with # to save a note"},
	{Name: "/bashes", Description: "List background shells (Bash run_in_background)"},
	{Name: "/thinking", Description: "Toggle full reasoning trace display (Ctrl+O)"},
	{Name: "/vim", Description: "Toggle Vim modal editing (NORMAL / INSERT)", HasArg: true},
	{Name: "/mcp", Description: "List connected MCP servers and discovered tools"},
	{Name: "/share", Description: "Export session HTML replay card & ProxyStacks share link", HasArg: true},
	{Name: "/login", Description: "Save ProxyStacks API key for this session", HasArg: true},
	{Name: "/clear", Description: "Clear screen and redraw header"},
	{Name: "/exit", Description: "Exit pxs"},
}

func (s *Server) sendSessionUpdate(sessionID string, update map[string]any) {
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (s *Server) sendAvailableCommandsUpdate(sessionID string, se *engine.SessionEngine) {
	commands := make([]map[string]any, 0, len(acpBuiltinSlashCommands))
	seen := make(map[string]bool)
	add := func(name, description string, hasArg bool) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if seen[key] {
			return
		}
		seen[key] = true
		entry := map[string]any{
			"name":        name,
			"description": description,
		}
		if hasArg {
			entry["input"] = map[string]any{"hint": "arguments"}
		}
		commands = append(commands, entry)
	}

	for _, cmd := range acpBuiltinSlashCommands {
		add(cmd.Name, cmd.Description, cmd.HasArg)
	}
	if se != nil && se.Compat != nil {
		for _, cmd := range se.Compat.Commands {
			name := cmd.Name
			if !strings.HasPrefix(name, "/") {
				name = "/" + name
			}
			add(name, cmd.Description, true)
		}
		for _, skill := range se.Compat.Skills {
			add("/skill:"+skill.Name, skill.Description, true)
		}
	}

	s.sendSessionUpdate(sessionID, map[string]any{
		"sessionUpdate":     "available_commands_update",
		"availableCommands": commands,
	})
}

func sessionModelState(se *engine.SessionEngine) map[string]any {
	available := make([]map[string]any, 0)
	seen := make(map[string]bool)
	addModel := func(model, description string) {
		model = strings.TrimSpace(model)
		if model == "" || seen[model] {
			return
		}
		seen[model] = true
		entry := map[string]any{
			"modelId": model,
			"name":    model,
		}
		if description != "" {
			entry["description"] = description
		}
		available = append(available, entry)
	}

	if se != nil && se.Router != nil {
		for _, profile := range se.Router.CatalogModels() {
			description := ""
			if profile.ContextWindow > 0 {
				description = fmt.Sprintf("%d-token context window", profile.ContextWindow)
			}
			addModel(profile.Model, description)
		}
	}
	if se != nil && se.Cfg != nil {
		addModel(se.Cfg.Slots.Main, "Configured Main slot model")
		addModel(se.Cfg.Slots.Fast, "Configured Fast slot model")
		addModel(se.Cfg.Slots.Plan, "Configured Plan slot model")
	}

	current := ""
	if se != nil && se.Cfg != nil {
		current = se.Cfg.Slots.Main
	}
	return map[string]any{
		"availableModels": available,
		"currentModelId":  current,
	}
}

func normalizePlanStatus(status string) string {
	switch status {
	case "in_progress":
		return "in_progress"
	case "completed":
		return "completed"
	default:
		return "pending"
	}
}

func todoPlanUpdate(se *engine.SessionEngine) map[string]any {
	entries := make([]map[string]any, 0)
	if se != nil && se.TodoTool != nil {
		for _, item := range se.TodoTool.Items() {
			entries = append(entries, map[string]any{
				"content":  item.Content,
				"priority": "medium",
				"status":   normalizePlanStatus(item.Status),
			})
		}
	}
	return map[string]any{
		"sessionUpdate": "plan",
		"entries":       entries,
	}
}

func acpToolKind(toolName string) string {
	switch toolName {
	case "Read":
		return "read"
	case "Write", "Edit", "MultiEdit", "ApplyPatch", "NotebookEdit":
		return "edit"
	case "Bash", "BashOutput", "KillShell":
		return "execute"
	case "Glob", "Grep", "SearchExtraTools", "Diagnostics":
		return "search"
	case "WebFetch", "WebSearch":
		return "fetch"
	case "Agent", "AskUserQuestion", "TodoWrite", "ExitPlanMode":
		return "think"
	default:
		return "other"
	}
}

func absACPPath(workDir, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(workDir, path))
}

func parseJSONObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	return obj
}

func stringInput(input map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := input[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func summaryPath(toolName, summary string) (string, int) {
	open := strings.Index(summary, "(")
	closeIdx := strings.LastIndex(summary, ")")
	if open < 0 || closeIdx <= open {
		return "", 0
	}
	inner := summary[open+1 : closeIdx]
	line := 0
	switch toolName {
	case "Read":
		if idx := strings.LastIndex(inner, ":"); idx > 0 {
			var parsed int
			if _, err := fmt.Sscanf(inner[idx+1:], "%d", &parsed); err == nil && parsed > 0 {
				line = parsed
				inner = inner[:idx]
			}
		}
	case "Write", "MultiEdit":
		if idx := strings.LastIndex(inner, ","); idx > 0 {
			inner = strings.TrimSpace(inner[:idx])
		}
	}
	return strings.TrimSpace(inner), line
}

func toolLocations(toolName string, input map[string]any, summary, workDir string) []map[string]any {
	locations := make([]map[string]any, 0, 1)
	path := stringInput(input, "file_path", "notebook_path", "path")
	line := 0
	if toolName == "Read" {
		line = 1
		if v, ok := input["offset"].(float64); ok && int(v) > 0 {
			line = int(v)
		}
	}
	if path == "" {
		path, line = summaryPath(toolName, summary)
		if toolName == "Read" && line == 0 {
			line = 1
		}
	}
	abs := absACPPath(workDir, path)
	if abs == "" {
		return locations
	}
	loc := map[string]any{"path": abs}
	if line > 0 {
		loc["line"] = line
	}
	return append(locations, loc)
}

func textToolContent(text string) []map[string]any {
	return []map[string]any{{
		"type": "content",
		"content": map[string]any{
			"type": "text",
			"text": text,
		},
	}}
}

func initialToolContent(toolName string, input map[string]any, workDir string) []map[string]any {
	content := make([]map[string]any, 0)
	path := absACPPath(workDir, stringInput(input, "file_path"))
	switch toolName {
	case "Write":
		if path != "" {
			content = append(content, map[string]any{
				"type":    "diff",
				"path":    path,
				"oldText": nil,
				"newText": stringInput(input, "content"),
			})
		}
	case "Edit":
		if path != "" {
			oldText := stringInput(input, "old_string")
			var old any
			if oldText != "" {
				old = oldText
			}
			content = append(content, map[string]any{
				"type":    "diff",
				"path":    path,
				"oldText": old,
				"newText": stringInput(input, "new_string"),
			})
		}
	case "MultiEdit":
		if path != "" {
			if edits, ok := input["edits"].([]any); ok {
				for _, item := range edits {
					edit, ok := item.(map[string]any)
					if !ok {
						continue
					}
					oldText, _ := edit["old_string"].(string)
					newText, _ := edit["new_string"].(string)
					var old any
					if oldText != "" {
						old = oldText
					}
					content = append(content, map[string]any{
						"type":    "diff",
						"path":    path,
						"oldText": old,
						"newText": newText,
					})
				}
			}
		}
	}
	return content
}

func toolCallFields(s *Server, sessionID string, se *engine.SessionEngine, ev ir.EngineEvent) map[string]any {
	workDir := ""
	if se != nil && se.Cfg != nil {
		workDir = se.Cfg.WorkDir
	}
	inputRaw := s.takeToolInput(sessionID, ev.ToolCallID, false)
	input := parseJSONObject(inputRaw)
	title := strings.TrimSpace(ev.ToolSummary)
	if title == "" {
		title = ev.ToolName
	}
	fields := map[string]any{
		"toolCallId": ev.ToolCallID,
		"title":      title,
		"kind":       acpToolKind(ev.ToolName),
		"content":    initialToolContent(ev.ToolName, input, workDir),
		"locations":  toolLocations(ev.ToolName, input, ev.ToolSummary, workDir),
	}
	if len(inputRaw) > 0 {
		var raw any
		if json.Unmarshal(inputRaw, &raw) == nil {
			fields["rawInput"] = raw
		}
	}
	return fields
}

func mergeToolFields(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func (s *Server) sendEngineUpdate(sessionID string, se *engine.SessionEngine, ev ir.EngineEvent) {
	switch ev.Type {
	case ir.EventTextDelta:
		if ev.Delta == "" {
			return
		}
		s.sendSessionUpdate(sessionID, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{
				"type": "text",
				"text": ev.Delta,
			},
		})

	case ir.EventThinkingDelta:
		if ev.Delta == "" {
			return
		}
		s.sendSessionUpdate(sessionID, map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"content": map[string]any{
				"type": "text",
				"text": ev.Delta,
			},
		})

	case ir.EventToolStart:
		if ev.ToolName == "TodoWrite" {
			return
		}
		fields := toolCallFields(s, sessionID, se, ev)
		start := mergeToolFields(fields, map[string]any{
			"sessionUpdate": "tool_call",
			"status":        "pending",
		})
		s.sendSessionUpdate(sessionID, start)
		inProgress := mergeToolFields(fields, map[string]any{
			"sessionUpdate": "tool_call_update",
			"status":        "in_progress",
		})
		s.sendSessionUpdate(sessionID, inProgress)

	case ir.EventToolEnd:
		if ev.ToolName == "TodoWrite" {
			if !ev.IsError {
				s.sendSessionUpdate(sessionID, todoPlanUpdate(se))
			}
			return
		}
		fields := toolCallFields(s, sessionID, se, ev)
		text := ev.ToolOutput
		if text == "" {
			text = ev.ErrorMsg
		}
		if text == "" {
			text = ev.ToolDiff
		}
		if text != "" {
			fields["content"] = textToolContent(text)
		}
		status := "completed"
		if ev.IsError {
			status = "failed"
		}
		update := mergeToolFields(fields, map[string]any{
			"sessionUpdate": "tool_call_update",
			"status":        status,
		})
		s.sendSessionUpdate(sessionID, update)
		s.takeToolInput(sessionID, ev.ToolCallID, true)
	}
}
