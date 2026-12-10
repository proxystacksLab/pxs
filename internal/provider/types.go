package provider

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/ir"
)

type WireKind string

const (
	WireAnthropic       WireKind = "anthropic"
	WireOpenAI          WireKind = "openai"
	WireOpenAIResponses WireKind = "responses"
)

const (
	SlotFast = "fast"
	SlotMain = "main"
	SlotPlan = "plan"
)

// ToolSpec describes a tool exposed to the active LLM turn.
type ToolSpec struct {
	Name         string           `json:"name"`
	Description  string           `json:"description"`
	InputSchema  json.RawMessage  `json:"input_schema"`
	CacheControl *ir.CacheControl `json:"cache_control,omitempty"`
}

// StreamCallbacks receives real-time deltas and early completed tool_use blocks
// while the HTTP SSE stream is still arriving from ProxyStacks.
type StreamCallbacks struct {
	OnTextDelta     func(text string)
	OnThinkingDelta func(thinking string)
	OnToolUseReady  func(block ir.ContentBlock)
}

// ChatRequest encapsulates one provider-agnostic LLM invocation.
type ChatRequest struct {
	SessionID       string
	Slot            string
	Model           string
	SystemStatic    string
	SystemProject   string
	Tools           []ToolSpec
	Messages        []ir.Message
	MaxTokens       int
	ThinkingBudget  int
	ReasoningEffort string
	JSONSchema      string
}

func normalizedReasoningEffort(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "low", "medium", "high", "max":
		return v, true
	default:
		return "", false
	}
}

func validJSONSchema(raw string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return nil, false
	}
	return json.RawMessage(trimmed), true
}

// APIError captures HTTP status codes and upstream messages for retry & reactive compaction.
type APIError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if len(msg) > 400 {
		msg = msg[:400] + "..."
	}
	return fmt.Sprintf("upstream API HTTP %d: %s", e.StatusCode, msg)
}

// IsRetryable returns true for rate limits and transient gateway/upstream failures.
func (e *APIError) IsRetryable() bool {
	switch e.StatusCode {
	case 408, 409, 429, 500, 502, 503, 504, 529:
		return true
	default:
		return false
	}
}

// IsContextOverflow detects prompt-too-long rejections across Anthropic and OpenAI gateways.
func (e *APIError) IsContextOverflow() bool {
	if e.StatusCode == 413 {
		return true
	}
	if e.StatusCode != 400 {
		return false
	}
	lower := strings.ToLower(e.Body)
	return strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "maximum context length") ||
		strings.Contains(lower, "too many tokens")
}
