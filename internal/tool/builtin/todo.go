package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/proxystacksLab/pxs/internal/tool"
)

type TodoItem struct {
	Content string `json:"content"`
	Status  string `json:"status"` // "pending" | "in_progress" | "completed"
}

type TodoTool struct {
	mu    sync.RWMutex
	items []TodoItem
}

func NewTodoTool() *TodoTool {
	return &TodoTool{}
}

func (t *TodoTool) Items() []TodoItem {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return append([]TodoItem(nil), t.items...)
}

func (*TodoTool) Name() string { return "TodoWrite" }
func (*TodoTool) Description() string {
	return "Maintain a structured checklist of pending, in_progress, and completed steps for multi-step coding tasks."
}
func (*TodoTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"todos": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"content": {"type": "string"},
						"status": {"type": "string", "enum": ["pending", "in_progress", "completed"]}
					},
					"required": ["content", "status"]
				}
			}
		},
		"required": ["todos"]
	}`)
}
func (*TodoTool) IsConcurrencySafe(json.RawMessage) bool               { return false }
func (*TodoTool) IsMutating(json.RawMessage) bool                      { return false }
func (*TodoTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (*TodoTool) Summarize(input json.RawMessage) string {
	var a struct {
		Todos []TodoItem `json:"todos"`
	}
	_ = json.Unmarshal(input, &a)
	done := 0
	for _, it := range a.Todos {
		if it.Status == "completed" {
			done++
		}
	}
	return fmt.Sprintf("TodoWrite(%d/%d completed)", done, len(a.Todos))
}

func (t *TodoTool) Execute(_ context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Todos []TodoItem `json:"todos"`
	}
	if err := json.Unmarshal(input, &a); err != nil {
		return tool.Result{Output: fmt.Sprintf("Invalid todos JSON: %v", err), IsError: true}
	}
	t.mu.Lock()
	t.items = append([]TodoItem(nil), a.Todos...)
	t.mu.Unlock()

	var sb strings.Builder
	sb.WriteString("Updated task checklist:\n")
	for _, it := range a.Todos {
		mark := "[ ]"
		switch it.Status {
		case "in_progress":
			mark = "[~]"
		case "completed":
			mark = "[x]"
		}
		fmt.Fprintf(&sb, "  %s %s\n", mark, it.Content)
	}
	return tool.Result{Output: sb.String()}
}
