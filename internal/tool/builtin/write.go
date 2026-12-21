package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type WriteTool struct{}

func (WriteTool) Name() string { return "Write" }
func (WriteTool) Description() string {
	return "Create a new file or overwrite an existing file atomically. For existing files, prefer Edit unless replacing most of the file."
}
func (WriteTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"file_path": {"type": "string", "description": "Target file path"},
			"content": {"type": "string", "description": "Complete file content to write"}
		},
		"required": ["file_path", "content"]
	}`)
}
func (WriteTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (WriteTool) IsMutating(json.RawMessage) bool        { return true }

func (WriteTool) Summarize(input json.RawMessage) string {
	var a struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	_ = json.Unmarshal(input, &a)
	lines := strings.Count(a.Content, "\n") + 1
	return fmt.Sprintf("Write(%s, %d lines)", a.FilePath, lines)
}

func readTextFileForTool(ctx context.Context, callCtx tool.CallContext, absPath string) (string, error) {
	if callCtx.FS != nil {
		return callCtx.FS.ReadTextFile(ctx, absPath)
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func writeTextFileForTool(ctx context.Context, callCtx tool.CallContext, absPath, content string) error {
	if callCtx.FS != nil {
		return callCtx.FS.WriteTextFile(ctx, absPath, content)
	}
	return atomicWrite(absPath, []byte(content))
}

func readExistingTextForWrite(ctx context.Context, callCtx tool.CallContext, absPath string) (string, bool, error) {
	if callCtx.FS != nil {
		text, readErr := callCtx.FS.ReadTextFile(ctx, absPath)
		if readErr == nil {
			return text, true, nil
		}
		if _, statErr := os.Stat(absPath); statErr == nil {
			return "", true, readErr
		} else if !os.IsNotExist(statErr) {
			return "", false, statErr
		}
		return "", false, nil
	}
	if raw, err := os.ReadFile(absPath); err == nil {
		return string(raw), true, nil
	}
	return "", false, nil
}

func recordWrittenFileState(callCtx tool.CallContext, absPath string) {
	if callCtx.FS != nil {
		callCtx.Tracker.RecordRead(absPath, time.Now())
		return
	}
	if info, err := os.Stat(absPath); err == nil {
		callCtx.Tracker.RecordRead(absPath, info.ModTime())
	}
}

func checkStaleRead(callCtx tool.CallContext, absPath, displayPath string) string {
	if callCtx.Tracker == nil || callCtx.FS != nil {
		return ""
	}
	recorded, ok := callCtx.Tracker.HasRead(absPath)
	if !ok || recorded.IsZero() {
		return ""
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Sprintf("Error: %s was deleted after it was last read. Call Read(%q) or use Write to recreate it.", displayPath, displayPath)
		}
		return ""
	}
	if !info.ModTime().Equal(recorded) {
		return fmt.Sprintf("Error: %s was modified externally since your last Read (recorded %s, current %s). Call Read(%q) again before modifying it.",
			displayPath, recorded.UTC().Format(time.RFC3339Nano), info.ModTime().UTC().Format(time.RFC3339Nano), displayPath)
	}
	return ""
}

func (WriteTool) PreviewDiff(callCtx tool.CallContext, input json.RawMessage) string {
	var a struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	if json.Unmarshal(input, &a) != nil || a.FilePath == "" {
		return ""
	}
	absPath := resolvePath(callCtx.WorkDir, a.FilePath)
	oldText, _, _ := readExistingTextForWrite(context.Background(), callCtx, absPath)
	return udiff.Unified("a/"+a.FilePath, "b/"+a.FilePath, oldText, a.Content, 3)
}

func (WriteTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.FilePath) == "" {
		return tool.Result{Output: "Error: file_path is required", IsError: true}
	}

	absPath := resolvePath(callCtx.WorkDir, a.FilePath)
	unlock := callCtx.Tracker.LockFile(absPath)
	defer unlock()

	oldText, existed, err := readExistingTextForWrite(ctx, callCtx, absPath)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error reading %s: %v", a.FilePath, err), IsError: true}
	}
	if existed && len(oldText) > 0 {
		// Enforce Read-Before-Edit on non-empty existing files to avoid blind clobbering
		if _, readOK := callCtx.Tracker.HasRead(absPath); !readOK {
			return tool.Result{
				Output:  fmt.Sprintf("Error: %s already exists and has not been read in this session. Call Read(%q) first before overwriting.", a.FilePath, a.FilePath),
				IsError: true,
			}
		}
		if staleErr := checkStaleRead(callCtx, absPath, a.FilePath); staleErr != "" {
			return tool.Result{Output: staleErr, IsError: true}
		}
	}

	if err := writeTextFileForTool(ctx, callCtx, absPath, a.Content); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error writing %s: %v", a.FilePath, err), IsError: true}
	}
	recordWrittenFileState(callCtx, absPath)

	diff := udiff.Unified("a/"+a.FilePath, "b/"+a.FilePath, oldText, a.Content, 3)
	verb := "Created"
	if existed {
		verb = "Updated"
	}
	return tool.Result{
		Output: fmt.Sprintf("%s %s (%d bytes).", verb, a.FilePath, len(a.Content)),
		Diff:   diff,
	}
}
