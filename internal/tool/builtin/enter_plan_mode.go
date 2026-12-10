package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// EnterPlanModeTool switches the active session into read-only Plan mode so the
// agent can explore the codebase and align with the user before making changes.
type EnterPlanModeTool struct {
	Policy *permission.Policy
}

func (EnterPlanModeTool) Name() string { return "EnterPlanMode" }

func (EnterPlanModeTool) Description() string {
	return "Call this tool proactively before making edits when facing an ambiguous, multi-file, or architectural task. Enters read-only Plan mode so you can explore the codebase safely and align with the user via ExitPlanMode before modifying files."
}

func (EnterPlanModeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"reason":{"type":"string","description":"Why planning mode is needed"}}}`)
}

func (EnterPlanModeTool) IsConcurrencySafe(json.RawMessage) bool               { return false }
func (EnterPlanModeTool) IsMutating(json.RawMessage) bool                      { return false }
func (EnterPlanModeTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (EnterPlanModeTool) Summarize(json.RawMessage) string                     { return "EnterPlanMode" }

func (t EnterPlanModeTool) Execute(_ context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Reason string `json:"reason"`
	}
	if trimmed := bytes.TrimSpace(input); len(trimmed) > 0 && string(trimmed) != "null" {
		if err := json.Unmarshal(trimmed, &a); err != nil {
			return tool.Result{Output: "Error: invalid arguments: " + err.Error(), IsError: true}
		}
	}
	if t.Policy == nil {
		return tool.Result{Output: "Error: permission policy is unavailable", IsError: true}
	}
	if t.Policy.Mode() == config.PermPlanOnly {
		return tool.Result{
			Output: "Already in plan mode. Explore the codebase with read-only tools and call ExitPlanMode when your plan is ready.",
		}
	}

	t.Policy.SetMode(config.PermPlanOnly)
	if r := strings.TrimSpace(a.Reason); r != "" {
		return tool.Result{
			Output: "Entered read-only Plan mode (" + r + "). Inspect relevant files and architecture with read-only tools, formulate a step-by-step implementation plan, and call ExitPlanMode once your plan is ready for user approval.",
		}
	}
	return tool.Result{
		Output: "Entered read-only Plan mode. Inspect relevant files and architecture with read-only tools, formulate a step-by-step implementation plan, and call ExitPlanMode once your plan is ready for user approval.",
	}
}
