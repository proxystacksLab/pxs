package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// NotebookEditTool replaces, inserts, or deletes cells in a Jupyter .ipynb notebook.
type NotebookEditTool struct{}

type notebookEditArgs struct {
	NotebookPath string `json:"notebook_path"`
	CellID       string `json:"cell_id"`
	NewSource    string `json:"new_source"`
	CellType     string `json:"cell_type"`
	EditMode     string `json:"edit_mode"`
}

func (NotebookEditTool) Name() string { return "NotebookEdit" }
func (NotebookEditTool) Description() string {
	return "Edit a Jupyter notebook (.ipynb): replace a cell's source, insert a new cell after cell_id (or at the start when cell_id is empty), or delete a cell. cell_id is the cell's id or 'cell-N' (0-based index). Read the notebook first."
}
func (NotebookEditTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"notebook_path": {"type": "string", "description": "Path to the .ipynb file"},
			"cell_id": {"type": "string", "description": "Target cell id or 'cell-N' index; for insert, the new cell goes after it"},
			"new_source": {"type": "string", "description": "New cell source (ignored for delete)"},
			"cell_type": {"type": "string", "enum": ["code", "markdown"], "description": "Cell type (required for insert)"},
			"edit_mode": {"type": "string", "enum": ["replace", "insert", "delete"], "description": "Edit mode (default replace)"}
		},
		"required": ["notebook_path", "new_source"]
	}`)
}
func (NotebookEditTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (NotebookEditTool) IsMutating(json.RawMessage) bool        { return true }
func (NotebookEditTool) PreviewDiff(callCtx tool.CallContext, input json.RawMessage) string {
	var a notebookEditArgs
	if json.Unmarshal(input, &a) != nil || a.NotebookPath == "" {
		return ""
	}
	raw, err := os.ReadFile(resolvePath(callCtx.WorkDir, a.NotebookPath))
	if err != nil {
		return ""
	}
	updated, _, err := applyNotebookEdit(raw, a)
	if err != nil {
		return ""
	}
	return udiff.Unified("a/"+a.NotebookPath, "b/"+a.NotebookPath, string(raw), string(updated), 3)
}

func (NotebookEditTool) Summarize(input json.RawMessage) string {
	var a notebookEditArgs
	_ = json.Unmarshal(input, &a)
	mode := a.EditMode
	if mode == "" {
		mode = "replace"
	}
	return fmt.Sprintf("NotebookEdit(%s, %s %s)", a.NotebookPath, mode, a.CellID)
}

func (NotebookEditTool) Execute(_ context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a notebookEditArgs
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.NotebookPath) == "" {
		return tool.Result{Output: "Error: notebook_path is required", IsError: true}
	}
	if !strings.HasSuffix(strings.ToLower(a.NotebookPath), ".ipynb") {
		return tool.Result{Output: "Error: notebook_path must be a .ipynb file", IsError: true}
	}
	absPath := resolvePath(callCtx.WorkDir, a.NotebookPath)
	unlock := callCtx.Tracker.LockFile(absPath)
	defer unlock()

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error reading %s: %v", a.NotebookPath, err), IsError: true}
	}
	if _, readOK := callCtx.Tracker.HasRead(absPath); !readOK {
		return tool.Result{Output: fmt.Sprintf("Error: you must call Read(%q) before editing it.", a.NotebookPath), IsError: true}
	}
	if staleErr := checkStaleRead(callCtx, absPath, a.NotebookPath); staleErr != "" {
		return tool.Result{Output: staleErr, IsError: true}
	}

	updated, summary, err := applyNotebookEdit(raw, a)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("NotebookEdit failed on %s: %v", a.NotebookPath, err), IsError: true}
	}
	if err := atomicWrite(absPath, updated); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error writing %s: %v", a.NotebookPath, err), IsError: true}
	}
	if info, err := os.Stat(absPath); err == nil {
		callCtx.Tracker.RecordRead(absPath, info.ModTime())
	}
	return tool.Result{
		Output: fmt.Sprintf("%s in %s.", summary, a.NotebookPath),
		Diff:   udiff.Unified("a/"+a.NotebookPath, "b/"+a.NotebookPath, string(raw), string(updated), 3),
	}
}

func applyNotebookEdit(raw []byte, a notebookEditArgs) ([]byte, string, error) {
	var nb map[string]any
	if err := json.Unmarshal(raw, &nb); err != nil {
		return nil, "", fmt.Errorf("invalid notebook JSON: %w", err)
	}
	cells, _ := nb["cells"].([]any)

	mode := strings.ToLower(strings.TrimSpace(a.EditMode))
	if mode == "" {
		mode = "replace"
	}
	cellType := strings.ToLower(strings.TrimSpace(a.CellType))
	if cellType != "" && cellType != "code" && cellType != "markdown" {
		return nil, "", fmt.Errorf("cell_type must be code or markdown")
	}
	idx := -1
	if strings.TrimSpace(a.CellID) != "" {
		idx = findNotebookCell(cells, strings.TrimSpace(a.CellID))
		if idx < 0 {
			return nil, "", fmt.Errorf("cell %q not found", a.CellID)
		}
	}

	var summary string
	switch mode {
	case "replace":
		if idx < 0 {
			return nil, "", fmt.Errorf("cell_id is required for replace")
		}
		cell, _ := cells[idx].(map[string]any)
		if cell == nil {
			return nil, "", fmt.Errorf("cell %q is malformed", a.CellID)
		}
		cell["source"] = splitNotebookSource(a.NewSource)
		if cellType != "" {
			cell["cell_type"] = cellType
		}
		if ct, _ := cell["cell_type"].(string); ct == "code" {
			cell["outputs"] = []any{}
			cell["execution_count"] = nil
		} else {
			delete(cell, "outputs")
			delete(cell, "execution_count")
		}
		summary = fmt.Sprintf("Replaced cell %s", a.CellID)

	case "insert":
		if cellType == "" {
			cellType = "code"
		}
		newCell := map[string]any{
			"cell_type": cellType,
			"id":        newCellID(),
			"metadata":  map[string]any{},
			"source":    splitNotebookSource(a.NewSource),
		}
		if cellType == "code" {
			newCell["outputs"] = []any{}
			newCell["execution_count"] = nil
		}
		pos := idx + 1
		cells = append(cells, nil)
		copy(cells[pos+1:], cells[pos:])
		cells[pos] = newCell
		summary = fmt.Sprintf("Inserted %s cell %s at position %d", cellType, newCell["id"], pos)

	case "delete":
		if idx < 0 {
			return nil, "", fmt.Errorf("cell_id is required for delete")
		}
		cells = append(cells[:idx], cells[idx+1:]...)
		summary = fmt.Sprintf("Deleted cell %s", a.CellID)

	default:
		return nil, "", fmt.Errorf("unknown edit_mode %q", a.EditMode)
	}
	nb["cells"] = cells

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(nb); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), summary, nil
}

func findNotebookCell(cells []any, cellID string) int {
	for i, c := range cells {
		if m, ok := c.(map[string]any); ok {
			if id, _ := m["id"].(string); id != "" && id == cellID {
				return i
			}
		}
	}
	numeric := strings.TrimPrefix(cellID, "cell-")
	if n, err := strconv.Atoi(numeric); err == nil && n >= 0 && n < len(cells) {
		return n
	}
	return -1
}

func splitNotebookSource(src string) []any {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	parts := strings.SplitAfter(src, "\n")
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func newCellID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "pxs00000"
	}
	return hex.EncodeToString(b[:])
}
