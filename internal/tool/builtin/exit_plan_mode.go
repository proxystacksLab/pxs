package builtin

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// Choices presented to the user when the agent finishes planning.
const (
	PlanChoiceAutoAccept = "Yes, and auto-accept edits"
	PlanChoiceManual     = "Yes, and manually approve edits"
	PlanChoiceKeep       = "No, keep planning"
)

// ExitPlanModeTool presents a finished plan for approval and leaves read-only Plan mode.
type ExitPlanModeTool struct {
	Policy *permission.Policy
}

func (ExitPlanModeTool) Name() string { return "ExitPlanMode" }
func (ExitPlanModeTool) Description() string {
	return "Use ONLY while in Plan mode, once your implementation plan is complete. Presents the plan to the user for approval; if approved, Plan mode ends and you may start editing files."
}
func (ExitPlanModeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"plan": {"type": "string", "description": "Concise, step-by-step implementation plan in Markdown"}
		},
		"required": ["plan"]
	}`)
}
func (ExitPlanModeTool) IsConcurrencySafe(json.RawMessage) bool               { return false }
func (ExitPlanModeTool) IsMutating(json.RawMessage) bool                      { return false }
func (ExitPlanModeTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (ExitPlanModeTool) Summarize(json.RawMessage) string                     { return "ExitPlanMode" }

func (t ExitPlanModeTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Plan string `json:"plan"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Plan) == "" {
		return tool.Result{Output: "Error: plan is required", IsError: true}
	}
	if t.Policy == nil || t.Policy.Mode() != config.PermPlanOnly {
		return tool.Result{Output: "Not currently in plan mode; continue with the implementation."}
	}
	if callCtx.AskUser == nil {
		return tool.Result{Output: "Plan presented, but interactive approval is unavailable in non-interactive mode. Remain in plan mode: stop here and wait for the user to review the plan."}
	}

	ans, err := callCtx.AskUser(ctx, "Ready to code? Here is the plan:\n\n"+strings.TrimSpace(a.Plan),
		[]string{PlanChoiceAutoAccept, PlanChoiceManual, PlanChoiceKeep})
	if err != nil {
		return tool.Result{Output: "User dismissed the plan approval prompt; stay in plan mode and wait for feedback."}
	}
	switch strings.TrimSpace(ans) {
	case PlanChoiceAutoAccept:
		t.Policy.SetMode(config.PermAutoEdit)
		return tool.Result{Output: "User approved the plan. Plan mode is off and file edits are auto-accepted. Proceed with the implementation now."}
	case PlanChoiceManual:
		t.Policy.SetMode(config.PermDefault)
		return tool.Result{Output: "User approved the plan. Plan mode is off; edits require per-change approval. Proceed with the implementation now."}
	default:
		return tool.Result{Output: "User rejected the plan and wants to keep planning. Stay in plan mode, ask what to change, and revise the plan."}
	}
}
