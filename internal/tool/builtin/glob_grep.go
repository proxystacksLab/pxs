package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/proxystacksLab/pxs/internal/pkg/glob"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type GlobTool struct{}

func (GlobTool) Name() string { return "Glob" }
func (GlobTool) Description() string {
	return "Fast file path pattern matching supporting **, *, ?, and {a,b} alternation, sorted by modification time."
}
func (GlobTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"pattern": {"type": "string", "description": "Glob pattern such as '**/*.go' or 'src/**/*.{ts,tsx}'"},
			"path": {"type": "string", "description": "Optional subdirectory to search within"}
		},
		"required": ["pattern"]
	}`)
}
func (GlobTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (GlobTool) IsMutating(json.RawMessage) bool                      { return false }
func (GlobTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (GlobTool) Summarize(input json.RawMessage) string {
	var a struct {
		Pattern string `json:"pattern"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("Glob(%s)", a.Pattern)
}

func (GlobTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Pattern) == "" {
		return tool.Result{Output: "Error: pattern is required", IsError: true}
	}
	root := callCtx.WorkDir
	if strings.TrimSpace(a.Path) != "" {
		root = resolvePath(callCtx.WorkDir, a.Path)
	}
	matches, err := glob.FindFiles(ctx, root, a.Pattern, 300)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Glob error: %v", err), IsError: true}
	}
	if len(matches) == 0 {
		return tool.Result{Output: "No matching files found."}
	}
	var sb strings.Builder
	kept := 0
	for _, m := range matches {
		if callCtx.CanReadFile != nil {
			abs := m.AbsPath
			if abs == "" {
				abs = filepath.Join(root, filepath.FromSlash(m.RelPath))
			}
			if !callCtx.CanReadFile(abs) {
				continue
			}
		}
		sb.WriteString(m.RelPath + "\n")
		kept++
	}
	if kept == 0 {
		return tool.Result{Output: "No matching files found."}
	}
	if len(matches) == 300 {
		sb.WriteString("... (results capped at 300 files; refine your glob pattern)\n")
	}
	return tool.Result{Output: sb.String()}
}

type GrepTool struct{}

func (GrepTool) Name() string { return "Grep" }
func (GrepTool) Description() string {
	return "Concurrent regular-expression content search across workspace files, skipping binary and gitignored files."
}
func (GrepTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"pattern": {"type": "string", "description": "Regular expression pattern to search for"},
			"path": {"type": "string", "description": "Optional directory or file path to scope search"},
			"glob": {"type": "string", "description": "Optional file glob filter, e.g. '*.go'"},
			"case_insensitive": {"type": "boolean", "description": "Case-insensitive regex match"}
		},
		"required": ["pattern"]
	}`)
}
func (GrepTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (GrepTool) IsMutating(json.RawMessage) bool                      { return false }
func (GrepTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (GrepTool) Summarize(input json.RawMessage) string {
	var a struct {
		Pattern string `json:"pattern"`
		Glob    string `json:"glob"`
	}
	_ = json.Unmarshal(input, &a)
	if a.Glob != "" {
		return fmt.Sprintf("Grep(%q in %s)", a.Pattern, a.Glob)
	}
	return fmt.Sprintf("Grep(%q)", a.Pattern)
}

func (GrepTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		Glob            string `json:"glob"`
		CaseInsensitive bool   `json:"case_insensitive"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Pattern) == "" {
		return tool.Result{Output: "Error: pattern is required", IsError: true}
	}

	expr := a.Pattern
	if a.CaseInsensitive && !strings.HasPrefix(expr, "(?i)") {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Invalid regex %q: %v", a.Pattern, err), IsError: true}
	}

	root := callCtx.WorkDir
	if strings.TrimSpace(a.Path) != "" {
		root = resolvePath(callCtx.WorkDir, a.Path)
	}
	hits, err := glob.Grep(ctx, root, re, a.Glob, 200)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Grep error: %v", err), IsError: true}
	}
	if len(hits) == 0 {
		return tool.Result{Output: "No matches found."}
	}

	var sb strings.Builder
	kept := 0
	for _, h := range hits {
		if callCtx.CanReadFile != nil && !callCtx.CanReadFile(filepath.Join(root, filepath.FromSlash(h.RelPath))) {
			continue
		}
		fmt.Fprintf(&sb, "%s:%d: %s\n", h.RelPath, h.LineNum, h.Line)
		kept++
	}
	if kept == 0 {
		return tool.Result{Output: "No matches found."}
	}
	if len(hits) == 200 {
		sb.WriteString("... (capped at 200 matches; narrow pattern or pass glob filter)\n")
	}
	return tool.Result{Output: sb.String()}
}
