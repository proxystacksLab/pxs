package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// ApplyPatchTool implements the Codex/GPT-5 V4A context-anchored multi-file patch grammar
// (`*** Begin Patch` ... `*** End Patch`) from scratch in pure Go.
type ApplyPatchTool struct{}

func (ApplyPatchTool) Name() string { return "ApplyPatch" }
func (ApplyPatchTool) Description() string {
	return "Apply a multi-file context-anchored patch using '*** Begin Patch', '*** Add File: <path>', '*** Update File: <path>', '*** Delete File: <path>', and '*** End Patch'."
}
func (ApplyPatchTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"patch": {"type": "string", "description": "Complete V4A patch text bounded by *** Begin Patch and *** End Patch"}
		},
		"required": ["patch"]
	}`)
}
func (ApplyPatchTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (ApplyPatchTool) IsMutating(json.RawMessage) bool        { return true }

func (ApplyPatchTool) Summarize(input json.RawMessage) string {
	var a struct {
		Patch string `json:"patch"`
	}
	_ = json.Unmarshal(input, &a)
	paths := tool.ExtractPatchPaths(a.Patch)
	if len(paths) == 1 {
		return fmt.Sprintf("ApplyPatch(%s)", paths[0])
	}
	return fmt.Sprintf("ApplyPatch(%d files)", len(paths))
}

func (ApplyPatchTool) PreviewDiff(callCtx tool.CallContext, input json.RawMessage) string {
	var a struct {
		Patch string `json:"patch"`
	}
	if json.Unmarshal(input, &a) != nil {
		return ""
	}
	plan, err := planPatchOps(callCtx.WorkDir, a.Patch)
	if err != nil {
		return ""
	}
	var sb strings.Builder
	for _, op := range plan {
		d := udiff.Unified("a/"+op.relPath, "b/"+op.targetRel, op.oldContent, op.newContent, 3)
		if d != "" {
			sb.WriteString(d)
		}
	}
	return sb.String()
}

func (ApplyPatchTool) Execute(_ context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Patch string `json:"patch"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Patch) == "" {
		return tool.Result{Output: "Error: patch is required", IsError: true}
	}

	plan, err := planPatchOps(callCtx.WorkDir, a.Patch)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Patch validation failed: %v", err), IsError: true}
	}
	if len(plan) == 0 {
		return tool.Result{Output: "Error: patch contained no file operations", IsError: true}
	}

	var summary []string
	var diffs strings.Builder

	for _, op := range plan {
		if op.deleteFile {
			if err := os.Remove(op.absOrig); err != nil && !errors.Is(err, os.ErrNotExist) {
				return tool.Result{Output: fmt.Sprintf("Failed deleting %s: %v", op.relPath, err), IsError: true}
			}
			summary = append(summary, "D "+op.relPath)
			diffs.WriteString(udiff.Unified("a/"+op.relPath, "/dev/null", op.oldContent, "", 3))
			continue
		}

		if err := atomicWrite(op.absTarget, []byte(op.newContent)); err != nil {
			return tool.Result{Output: fmt.Sprintf("Failed writing %s: %v", op.targetRel, err), IsError: true}
		}
		if op.absOrig != op.absTarget {
			_ = os.Remove(op.absOrig)
		}
		if info, err := os.Stat(op.absTarget); err == nil {
			callCtx.Tracker.RecordRead(op.absTarget, info.ModTime())
		}
		prefix := "M "
		if op.addFile {
			prefix = "A "
		}
		summary = append(summary, prefix+op.targetRel)
		diffs.WriteString(udiff.Unified("a/"+op.relPath, "b/"+op.targetRel, op.oldContent, op.newContent, 3))
	}

	return tool.Result{
		Output: "Applied patch:\n" + strings.Join(summary, "\n"),
		Diff:   diffs.String(),
	}
}

type plannedFileOp struct {
	relPath    string
	targetRel  string
	absOrig    string
	absTarget  string
	addFile    bool
	deleteFile bool
	oldContent string
	newContent string
}

type patchHunk struct {
	lines []string // raw hunk lines prefixed with ' ', '-', or '+'
}

func planPatchOps(workDir, rawPatch string) ([]plannedFileOp, error) {
	text := strings.ReplaceAll(rawPatch, "\r\n", "\n")
	lines := strings.Split(text, "\n")

	// Locate *** Begin Patch (if omitted, tolerate bare *** Update/Add/Delete headers)
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i < len(lines) && strings.TrimSpace(lines[i]) == "*** Begin Patch" {
		i++
	}

	var ops []plannedFileOp
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}
		if trimmed == "*** End Patch" {
			break
		}

		switch {
		case strings.HasPrefix(line, "*** Add File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
			i++
			var body []string
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				l := lines[i]
				if strings.HasPrefix(l, "+") {
					body = append(body, l[1:])
				} else if l != "" {
					return nil, fmt.Errorf("Add File %s: expected '+' prefix on line %q", rel, l)
				}
				i++
			}
			abs := resolvePath(workDir, rel)
			content := strings.Join(body, "\n")
			if len(body) > 0 {
				content += "\n"
			}
			ops = append(ops, plannedFileOp{
				relPath:    rel,
				targetRel:  rel,
				absOrig:    abs,
				absTarget:  abs,
				addFile:    true,
				newContent: content,
			})

		case strings.HasPrefix(line, "*** Delete File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
			i++
			abs := resolvePath(workDir, rel)
			oldBytes, err := os.ReadFile(abs)
			if err != nil {
				return nil, fmt.Errorf("Delete File %s: %w", rel, err)
			}
			ops = append(ops, plannedFileOp{
				relPath:    rel,
				targetRel:  rel,
				absOrig:    abs,
				absTarget:  abs,
				deleteFile: true,
				oldContent: string(oldBytes),
			})

		case strings.HasPrefix(line, "*** Update File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
			targetRel := rel
			i++
			if i < len(lines) && strings.HasPrefix(lines[i], "*** Move to: ") {
				targetRel = strings.TrimSpace(strings.TrimPrefix(lines[i], "*** Move to: "))
				i++
			}
			var hunks []patchHunk
			var cur patchHunk
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				l := lines[i]
				if strings.HasPrefix(l, "@@") {
					if len(cur.lines) > 0 {
						hunks = append(hunks, cur)
						cur = patchHunk{}
					}
					i++
					continue
				}
				if l == "" && i == len(lines)-1 {
					i++
					break
				}
				if l == "" {
					// Treat bare empty line inside hunk as context empty line
					cur.lines = append(cur.lines, " ")
				} else if l[0] == ' ' || l[0] == '+' || l[0] == '-' {
					cur.lines = append(cur.lines, l)
				} else {
					return nil, fmt.Errorf("Update File %s: unexpected line prefix in %q", rel, l)
				}
				i++
			}
			if len(cur.lines) > 0 {
				hunks = append(hunks, cur)
			}

			absOrig := resolvePath(workDir, rel)
			absTarget := resolvePath(workDir, targetRel)
			oldBytes, err := os.ReadFile(absOrig)
			if err != nil {
				return nil, fmt.Errorf("Update File %s: %w", rel, err)
			}
			oldStr := strings.ReplaceAll(string(oldBytes), "\r\n", "\n")
			newStr, err := applyHunks(oldStr, hunks)
			if err != nil {
				return nil, fmt.Errorf("Update File %s: %w", rel, err)
			}
			ops = append(ops, plannedFileOp{
				relPath:    rel,
				targetRel:  targetRel,
				absOrig:    absOrig,
				absTarget:  absTarget,
				oldContent: oldStr,
				newContent: newStr,
			})

		default:
			return nil, fmt.Errorf("unrecognized patch header: %q", line)
		}
	}
	return ops, nil
}

func applyHunks(orig string, hunks []patchHunk) (string, error) {
	if len(hunks) == 0 {
		return orig, nil
	}
	trailingNL := strings.HasSuffix(orig, "\n")
	srcLines := strings.Split(strings.TrimSuffix(orig, "\n"), "\n")
	if orig == "" {
		srcLines = nil
	}

	searchStart := 0
	for hIdx, h := range hunks {
		var oldSeq []string
		var newSeq []string
		for _, hl := range h.lines {
			tag := hl[0]
			body := ""
			if len(hl) > 1 {
				body = hl[1:]
			}
			switch tag {
			case ' ':
				oldSeq = append(oldSeq, body)
				newSeq = append(newSeq, body)
			case '-':
				oldSeq = append(oldSeq, body)
			case '+':
				newSeq = append(newSeq, body)
			}
		}

		pos := findSubslice(srcLines, oldSeq, searchStart, false)
		if pos < 0 {
			pos = findSubslice(srcLines, oldSeq, searchStart, true)
		}
		if pos < 0 && searchStart > 0 {
			pos = findSubslice(srcLines, oldSeq, 0, true)
		}
		if pos < 0 {
			return "", fmt.Errorf("hunk #%d context did not match file contents", hIdx+1)
		}

		var updated []string
		updated = append(updated, srcLines[:pos]...)
		updated = append(updated, newSeq...)
		updated = append(updated, srcLines[pos+len(oldSeq):]...)
		srcLines = updated
		searchStart = pos + len(newSeq)
	}

	res := strings.Join(srcLines, "\n")
	if trailingNL || len(srcLines) > 0 {
		res += "\n"
	}
	return res, nil
}

func findSubslice(haystack, needle []string, start int, trimSpace bool) int {
	if len(needle) == 0 {
		return start
	}
	if len(needle) > len(haystack) {
		return -1
	}
	for i := start; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			a, b := haystack[i+j], needle[j]
			if trimSpace {
				a = strings.TrimSpace(a)
				b = strings.TrimSpace(b)
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}
