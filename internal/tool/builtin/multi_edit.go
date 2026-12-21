package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// MultiEditTool applies several sequential find-and-replace edits to one file atomically.
type MultiEditTool struct{}

type multiEditArgs struct {
	FilePath string     `json:"file_path"`
	Edits    []editArgs `json:"edits"`
}

func (MultiEditTool) Name() string { return "MultiEdit" }
func (MultiEditTool) Description() string {
	return "Apply multiple sequential find-and-replace edits to a single file atomically: every edit is applied in order to the result of the previous one, and if any edit fails no changes are written. You MUST Read the file first."
}
func (MultiEditTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"file_path": {"type": "string", "description": "Path to the file to modify"},
			"edits": {
				"type": "array",
				"minItems": 1,
				"description": "Edits applied sequentially",
				"items": {
					"type": "object",
					"properties": {
						"old_string": {"type": "string", "description": "Exact text to replace"},
						"new_string": {"type": "string", "description": "Replacement text"},
						"replace_all": {"type": "boolean", "description": "Replace every occurrence (default false)"}
					},
					"required": ["old_string", "new_string"]
				}
			}
		},
		"required": ["file_path", "edits"]
	}`)
}
func (MultiEditTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (MultiEditTool) IsMutating(json.RawMessage) bool        { return true }

func (MultiEditTool) Summarize(input json.RawMessage) string {
	var a multiEditArgs
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("MultiEdit(%s, %d edits)", a.FilePath, len(a.Edits))
}

func applyMultiEdits(src string, edits []editArgs) (string, int, error) {
	cur := src
	total := 0
	for i, e := range edits {
		if e.OldString == "" {
			return "", 0, fmt.Errorf("edit #%d: old_string cannot be empty", i+1)
		}
		if e.OldString == e.NewString {
			return "", 0, fmt.Errorf("edit #%d: old_string and new_string are identical", i+1)
		}
		next, n, err := computeEditReplacement(cur, e.OldString, e.NewString, e.ReplaceAll)
		if err != nil {
			return "", 0, fmt.Errorf("edit #%d: %v", i+1, err)
		}
		cur = next
		total += n
	}
	return cur, total, nil
}

func (MultiEditTool) PreviewDiff(callCtx tool.CallContext, input json.RawMessage) string {
	var a multiEditArgs
	if json.Unmarshal(input, &a) != nil || a.FilePath == "" {
		return ""
	}
	absPath := resolvePath(callCtx.WorkDir, a.FilePath)
	oldText, err := readTextFileForTool(context.Background(), callCtx, absPath)
	if err != nil {
		return ""
	}
	updated, _, err := applyMultiEdits(oldText, a.Edits)
	if err != nil {
		return ""
	}
	return udiff.Unified("a/"+a.FilePath, "b/"+a.FilePath, oldText, updated, 3)
}

func (MultiEditTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a multiEditArgs
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.FilePath) == "" || len(a.Edits) == 0 {
		return tool.Result{Output: "Error: file_path and a non-empty edits array are required", IsError: true}
	}

	absPath := resolvePath(callCtx.WorkDir, a.FilePath)
	unlock := callCtx.Tracker.LockFile(absPath)
	defer unlock()

	if _, readOK := callCtx.Tracker.HasRead(absPath); !readOK {
		return tool.Result{
			Output:  fmt.Sprintf("Error: you must call Read(%q) before editing it.", a.FilePath),
			IsError: true,
		}
	}
	if staleErr := checkStaleRead(callCtx, absPath, a.FilePath); staleErr != "" {
		return tool.Result{Output: staleErr, IsError: true}
	}
	oldText, err := readTextFileForTool(ctx, callCtx, absPath)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error reading %s: %v", a.FilePath, err), IsError: true}
	}
	updated, count, err := applyMultiEdits(oldText, a.Edits)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("MultiEdit failed on %s: %v (no changes written)", a.FilePath, err), IsError: true}
	}
	if err := writeTextFileForTool(ctx, callCtx, absPath, updated); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error writing %s: %v", a.FilePath, err), IsError: true}
	}
	recordWrittenFileState(callCtx, absPath)
	return tool.Result{
		Output: fmt.Sprintf("Applied %d edit(s) (%d replacement(s)) to %s.", len(a.Edits), count, a.FilePath),
		Diff:   udiff.Unified("a/"+a.FilePath, "b/"+a.FilePath, oldText, updated, 3),
	}
}
