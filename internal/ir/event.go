package ir

import "encoding/json"

type EventType string

const (
	EventRequestStart    EventType = "request_start"
	EventTextDelta       EventType = "text_delta"
	EventThinkingDelta   EventType = "thinking_delta"
	EventToolStart       EventType = "tool_start"
	EventToolProgress    EventType = "tool_progress"
	EventToolEnd         EventType = "tool_end"
	EventApprovalRequest EventType = "approval_request"
	EventCompactStart    EventType = "compact_start"
	EventCompactEnd      EventType = "compact_end"
	EventBalanceUpdate   EventType = "balance_update"
	EventTurnDone        EventType = "turn_done"
	EventError           EventType = "error"
)

type ApprovalDecision int

const (
	ApprovalDeny ApprovalDecision = iota
	ApprovalAllowOnce
	ApprovalAllowSession
)

type ApprovalRequest struct {
	ToolCallID string
	ToolName   string
	Summary    string
	Diff       string
	Input      json.RawMessage
	ReplyCh    chan ApprovalDecision
}

// EngineEvent is emitted over a channel by QueryLoop/SessionEngine to any attached surface
// (BubbleTea TUI, stream-json CLI, ACP IDE bridge, or local daemon SSE).
type EngineEvent struct {
	Type          EventType        `json:"type"`
	SessionID     string           `json:"session_id,omitempty"`
	Turn          int              `json:"turn,omitempty"`
	Model         string           `json:"model,omitempty"`
	Slot          string           `json:"slot,omitempty"`
	Delta         string           `json:"delta,omitempty"`
	ToolCallID    string           `json:"tool_call_id,omitempty"`
	ToolName      string           `json:"tool_name,omitempty"`
	ToolSummary   string           `json:"tool_summary,omitempty"`
	ToolDiff      string           `json:"tool_diff,omitempty"`
	ToolOutput    string           `json:"-"`
	IsError       bool             `json:"is_error,omitempty"`
	Usage         *Usage           `json:"usage,omitempty"`
	Cost          *CostBreakdown   `json:"cost,omitempty"`
	BalanceUSD    *float64         `json:"balance_usd,omitempty"`
	CompactReason string           `json:"compact_reason,omitempty"`
	TokensBefore  int              `json:"tokens_before,omitempty"`
	TokensAfter   int              `json:"tokens_after,omitempty"`
	Approval      *ApprovalRequest `json:"-"`
	Err           error            `json:"-"`
	ErrorMsg      string           `json:"error,omitempty"`
}
