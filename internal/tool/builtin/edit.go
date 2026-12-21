package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type EditTool struct{}

func (EditTool) Name() string { return "Edit" }
func (EditTool) Description() string {
	return "Perform exact or line-trimmed string replacements in an existing file. You MUST Read the file before calling Edit."
}
func (EditTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"file_path": {"type": "string", "description": "Path to the file to modify"},
			"old_string": {"type": "string", "description": "Exact existing text snippet to replace"},
			"new_string": {"type": "string", "description": "Replacement text"},
			"replace_all": {"type": "boolean", "description": "Replace every occurrence if true (default false)"}
		},
		"required": ["file_path", "old_string", "new_string"]
	}`)
}
func (EditTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (EditTool) IsMutating(json.RawMessage) bool        { return true }

func (EditTool) Summarize(input json.RawMessage) string {
	var a struct {
		FilePath string `json:"file_path"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("Edit(%s)", a.FilePath)
}

func (EditTool) PreviewDiff(callCtx tool.CallContext, input json.RawMessage) string {
	var a editArgs
	if json.Unmarshal(input, &a) != nil || a.FilePath == "" {
		return ""
	}
	absPath := resolvePath(callCtx.WorkDir, a.FilePath)
	oldText, err := readTextFileForTool(context.Background(), callCtx, absPath)
	if err != nil {
		return ""
	}
	updated, _, err := computeEditReplacement(oldText, a.OldString, a.NewString, a.ReplaceAll)
	if err != nil {
		return ""
	}
	return udiff.Unified("a/"+a.FilePath, "b/"+a.FilePath, oldText, updated, 3)
}

type editArgs struct {
	FilePath   string `json:"file_path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

func (EditTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a editArgs
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.FilePath) == "" {
		return tool.Result{Output: "Error: file_path, old_string, and new_string are required", IsError: true}
	}
	if a.OldString == "" {
		return tool.Result{Output: "Error: old_string cannot be empty (use Write to create a new file)", IsError: true}
	}
	if a.OldString == a.NewString {
		return tool.Result{Output: "Error: old_string and new_string are identical", IsError: true}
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

	updated, count, err := computeEditReplacement(oldText, a.OldString, a.NewString, a.ReplaceAll)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Edit failed on %s: %v", a.FilePath, err), IsError: true}
	}

	if err := writeTextFileForTool(ctx, callCtx, absPath, updated); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error writing %s: %v", a.FilePath, err), IsError: true}
	}
	recordWrittenFileState(callCtx, absPath)

	diff := udiff.Unified("a/"+a.FilePath, "b/"+a.FilePath, oldText, updated, 3)
	return tool.Result{
		Output: fmt.Sprintf("Edited %s (%d replacement(s) applied).", a.FilePath, count),
		Diff:   diff,
	}
}

// computeEditReplacement attempts exact matching first, then falls back to line-trimmed
// matching so minor trailing-space differences across models do not waste LLM retry turns.
func computeEditReplacement(src, oldStr, newStr string, replaceAll bool) (string, int, error) {
	// Normalize CRLF if file uses LF
	if !strings.Contains(src, "\r\n") && strings.Contains(oldStr, "\r\n") {
		oldStr = strings.ReplaceAll(oldStr, "\r\n", "\n")
		newStr = strings.ReplaceAll(newStr, "\r\n", "\n")
	}

	exactCount := strings.Count(src, oldStr)
	if exactCount > 0 {
		if exactCount > 1 && !replaceAll {
			return "", 0, fmt.Errorf("old_string matched %d locations; include more surrounding context lines or set replace_all=true", exactCount)
		}
		if replaceAll {
			return strings.ReplaceAll(src, oldStr, newStr), exactCount, nil
		}
		return strings.Replace(src, oldStr, newStr, 1), 1, nil
	}

	// Fallback: line-by-line right-trimmed comparison
	srcLines := strings.Split(src, "\n")
	oldLines := strings.Split(oldStr, "\n")
	if len(oldLines) == 0 || len(oldLines) > len(srcLines) {
		return "", 0, fmt.Errorf("old_string not found in file")
	}

	var matchStarts []int
	for i := 0; i <= len(srcLines)-len(oldLines); i++ {
		ok := true
		for j := 0; j < len(oldLines); j++ {
			if strings.TrimRight(srcLines[i+j], " \t\r") != strings.TrimRight(oldLines[j], " \t\r") {
				ok = false
				break
			}
		}
		if ok {
			matchStarts = append(matchStarts, i)
		}
	}

	if len(matchStarts) == 0 {
		return "", 0, fmt.Errorf("old_string not found in file; re-read the file to verify current contents")
	}
	if len(matchStarts) > 1 && !replaceAll {
		return "", 0, fmt.Errorf("old_string matched %d locations (whitespace-normalized); add more context lines", len(matchStarts))
	}

	var outLines []string
	newLines := strings.Split(newStr, "\n")
	cursor := 0
	applied := 0
	for _, mStart := range matchStarts {
		if mStart < cursor {
			continue
		}
		outLines = append(outLines, srcLines[cursor:mStart]...)
		outLines = append(outLines, newLines...)
		cursor = mStart + len(oldLines)
		applied++
		if !replaceAll {
			break
		}
	}
	outLines = append(outLines, srcLines[cursor:]...)
	return strings.Join(outLines, "\n"), applied, nil
}
