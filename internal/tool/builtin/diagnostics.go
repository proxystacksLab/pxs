package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/tool"
)

type DiagnosticsTool struct{}

type diagnosticJob struct {
	label string
	dir   string
	bin   string
	args  []string
}

func (DiagnosticsTool) Name() string { return "Diagnostics" }
func (DiagnosticsTool) Description() string {
	return "Run fast compiler, type-checker, or linter diagnostics for the detected project language. Read-only; warnings and errors are reported as text."
}
func (DiagnosticsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Optional file or directory to diagnose (relative to workspace or absolute)"}
		}
	}`)
}
func (DiagnosticsTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (DiagnosticsTool) IsMutating(json.RawMessage) bool                      { return false }
func (DiagnosticsTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (DiagnosticsTool) Summarize(input json.RawMessage) string {
	var a struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(input, &a)
	if a.Path == "" {
		return "Diagnostics(workspace)"
	}
	return fmt.Sprintf("Diagnostics(%s)", a.Path)
}

func (DiagnosticsTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(input, &a); err != nil {
		return tool.Result{Output: "Error: invalid diagnostics input", IsError: true}
	}

	baseDir := callCtx.WorkDir
	if baseDir == "" {
		baseDir = "."
	}
	target := baseDir
	if strings.TrimSpace(a.Path) != "" {
		target = resolvePath(baseDir, a.Path)
	}
	info, err := os.Stat(target)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error accessing diagnostics path %s: %v", target, err), IsError: true}
	}

	startDir := target
	var explicitFile string
	if !info.IsDir() {
		explicitFile = target
		startDir = filepath.Dir(target)
	}

	jobs, notes := buildDiagnosticJobs(startDir, explicitFile)
	if len(jobs) == 0 && len(notes) == 0 {
		return tool.Result{Output: "No diagnostics issues found."}
	}

	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	sections := make([]string, 0, len(jobs)+len(notes))
	sections = append(sections, notes...)
	for _, job := range jobs {
		output := runDiagnosticJob(runCtx, job)
		if strings.TrimSpace(output) == "" {
			continue
		}
		sections = append(sections, "## "+job.label+"\n"+strings.TrimSpace(output))
	}
	if len(sections) == 0 {
		return tool.Result{Output: "No diagnostics issues found."}
	}
	return tool.Result{Output: strings.Join(sections, "\n\n")}
}

func buildDiagnosticJobs(startDir, explicitFile string) ([]diagnosticJob, []string) {
	var jobs []diagnosticJob
	var notes []string
	seen := make(map[string]bool)
	addJob := func(label, dir, bin string, args ...string) {
		key := label + "\x00" + dir
		if seen[key] {
			return
		}
		seen[key] = true
		jobs = append(jobs, diagnosticJob{label: label, dir: dir, bin: bin, args: args})
	}
	addNote := func(note string) {
		for _, existing := range notes {
			if existing == note {
				return
			}
		}
		notes = append(notes, note)
	}

	explicitExt := strings.ToLower(filepath.Ext(explicitFile))
	if dir, ok := findMarkerDir(startDir, "go.mod"); ok && (explicitFile == "" || explicitExt == ".go") {
		if bin, err := exec.LookPath("go"); err == nil {
			addJob("Go (go vet ./...)", dir, bin, "vet", "./...")
		} else {
			addNote("[skipped Go diagnostics: go executable not found]")
		}
	}
	if dir, ok := findMarkerDir(startDir, "tsconfig.json"); ok && (explicitFile == "" || explicitExt == ".ts" || explicitExt == ".tsx" || explicitExt == ".js" || explicitExt == ".jsx") {
		if bin, err := exec.LookPath("tsc"); err == nil {
			addJob("TypeScript (tsc --noEmit --pretty false)", dir, bin, "--noEmit", "--pretty", "false")
		} else {
			addNote("[skipped TypeScript diagnostics: tsc executable not found]")
		}
	}
	if dir, ok := findMarkerDir(startDir, "Cargo.toml"); ok && (explicitFile == "" || explicitExt == ".rs") {
		if bin, err := exec.LookPath("cargo"); err == nil {
			addJob("Rust (cargo check --message-format=short -q)", dir, bin, "check", "--message-format=short", "-q")
		} else {
			addNote("[skipped Rust diagnostics: cargo executable not found]")
		}
	}

	pythonFiles := []string(nil)
	if explicitExt == ".py" {
		pythonFiles = append(pythonFiles, explicitFile)
	} else if explicitFile == "" {
		pythonFiles = findPythonFiles(startDir, 200)
	}
	if len(pythonFiles) > 0 {
		if bin, err := exec.LookPath("ruff"); err == nil {
			args := []string{"check"}
			if explicitFile != "" {
				args = append(args, explicitFile)
			}
			addJob("Python (ruff check)", startDir, bin, args...)
		} else if bin, err := exec.LookPath("python3"); err == nil {
			args := []string{"-m", "py_compile"}
			for _, file := range pythonFiles {
				display := file
				if rel, relErr := filepath.Rel(startDir, file); relErr == nil && !strings.HasPrefix(rel, "..") {
					display = rel
				}
				args = append(args, display)
			}
			addJob("Python (python3 -m py_compile)", startDir, bin, args...)
		} else {
			addNote("[skipped Python diagnostics: neither ruff nor python3 executable found]")
		}
	}
	return jobs, notes
}

func findMarkerDir(startDir, marker string) (string, bool) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		dir = filepath.Clean(startDir)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func findPythonFiles(root string, cap int) []string {
	var files []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".hg", ".svn", "node_modules", "vendor", "venv", ".venv", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		if len(files) >= cap {
			return filepath.SkipAll
		}
		if strings.EqualFold(filepath.Ext(d.Name()), ".py") {
			files = append(files, path)
		}
		return nil
	})
	return files
}

func runDiagnosticJob(ctx context.Context, job diagnosticJob) string {
	cmd := exec.Command(job.bin, job.args...)
	cmd.Dir = job.dir
	cmd.Env = shellEnv()
	configureProcGroup(cmd)

	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("[failed to start: %v]", err)
	}
	doneCh := make(chan error, 1)
	go func() { doneCh <- cmd.Wait() }()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-doneCh:
	case <-ctx.Done():
		timedOut = true
		killProcGroup(cmd)
		waitErr = <-doneCh
	}

	out := combined.String()
	const maxBytes = 64 * 1024
	if len(out) > maxBytes {
		half := maxBytes / 2
		out = out[:half] + fmt.Sprintf("\n\n... [%d bytes middle output elided] ...\n\n", len(out)-maxBytes) + out[len(out)-half:]
	}
	out = strings.TrimSpace(out)
	if timedOut {
		if out != "" {
			out += "\n"
		}
		out += "[diagnostics timed out after 25s; process group killed]"
		return out
	}
	if waitErr != nil && out == "" {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return fmt.Sprintf("[diagnostic command exited with code %d and no output]", exitErr.ExitCode())
		}
		return "[diagnostic command failed: " + waitErr.Error() + "]"
	}
	return out
}
