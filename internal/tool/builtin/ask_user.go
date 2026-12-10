package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/proxystacksLab/pxs/internal/tool"
)

// AskUserTool implements the AskUserQuestion tool so the agent can request
// structured clarification from the developer without halting the agent loop.
type AskUserTool struct{}

func (AskUserTool) Name() string { return "AskUserQuestion" }
func (AskUserTool) Description() string {
	return "Ask the user a clarifying question (optionally with multiple-choice options) and wait for their answer."
}
func (AskUserTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"question": {"type": "string", "description": "Clear, concise question to ask the user"},
			"options": {
				"type": "array",
				"items": {"type": "string"},
				"description": "Optional list of concise choices"
			}
		},
		"required": ["question"]
	}`)
}
func (AskUserTool) IsConcurrencySafe(json.RawMessage) bool               { return false }
func (AskUserTool) IsMutating(json.RawMessage) bool                      { return false }
func (AskUserTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (AskUserTool) Summarize(input json.RawMessage) string {
	var a struct {
		Question string `json:"question"`
	}
	_ = json.Unmarshal(input, &a)
	q := strings.TrimSpace(a.Question)
	if len(q) > 56 {
		q = q[:53] + "..."
	}
	return fmt.Sprintf("AskUserQuestion(%q)", q)
}

func (AskUserTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Question string   `json:"question"`
		Options  []string `json:"options"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Question) == "" {
		return tool.Result{Output: "Error: question is required", IsError: true}
	}
	if callCtx.AskUser == nil {
		return tool.Result{
			Output: "Interactive user prompt unavailable in non-interactive mode; proceed with the safest reasonable default and state your assumption.",
		}
	}
	ans, err := callCtx.AskUser(ctx, strings.TrimSpace(a.Question), a.Options)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("User prompt aborted: %v", err), IsError: true}
	}
	ans = strings.TrimSpace(ans)
	if ans == "" {
		ans = "(User submitted empty response)"
	}
	return tool.Result{Output: "User answer: " + ans}
}
