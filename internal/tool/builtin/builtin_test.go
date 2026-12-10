package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

func TestReadWriteEditAndReadBeforeEditInvariant(t *testing.T) {
	workDir := t.TempDir()
	tracker := tool.NewFileStateTracker()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tracker}
	ctx := context.Background()

	read := builtin.ReadTool{}
	write := builtin.WriteTool{}
	edit := builtin.EditTool{}

	// 1. Write new file succeeds cleanly
	inWriteNew, _ := json.Marshal(map[string]any{
		"file_path": "notes.txt",
		"content":   "line1\nline2\nline3\nline4\n",
	})
	if res := write.Execute(ctx, cctx, inWriteNew); res.IsError {
		t.Fatalf("Write new file failed: %s", res.Output)
	}

	// 2. Write refuses blind overwrite of unread non-empty existing file (fresh tracker)
	freshCtx := tool.CallContext{WorkDir: workDir, Tracker: tool.NewFileStateTracker()}
	if res := write.Execute(ctx, freshCtx, inWriteNew); !res.IsError || !strings.Contains(res.Output, "Read") {
		t.Fatalf("expected Write Read-Before-Edit guard on unread file, got %+v", res)
	}

	// 3. Read offset & limit
	inReadSlice, _ := json.Marshal(map[string]any{
		"file_path": "notes.txt",
		"offset":    2,
		"limit":     2,
	})
	sliceRes := read.Execute(ctx, freshCtx, inReadSlice)
	if sliceRes.IsError || !strings.Contains(sliceRes.Output, "2\tline2") || strings.Contains(sliceRes.Output, "1\tline1") || strings.Contains(sliceRes.Output, "4\tline4") {
		t.Fatalf("unexpected offset/limit Read output:\n%s", sliceRes.Output)
	}

	// 4. Read now unlocks Edit on freshCtx
	inEdit, _ := json.Marshal(map[string]any{
		"file_path":  "notes.txt",
		"old_string": "line2",
		"new_string": "LINE_TWO",
	})
	if res := edit.Execute(ctx, freshCtx, inEdit); res.IsError || !strings.Contains(res.Diff, "+LINE_TWO") {
		t.Fatalf("Edit after Read failed: %+v", res)
	}

	// 5. Binary file skip
	binPath := filepath.Join(workDir, "blob.bin")
	_ = os.WriteFile(binPath, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}, 0o644)
	inBin, _ := json.Marshal(map[string]any{"file_path": "blob.bin"})
	binRes := read.Execute(ctx, freshCtx, inBin)
	if binRes.IsError || !strings.Contains(binRes.Output, "Binary file") {
		t.Fatalf("expected binary file skip message, got %+v", binRes)
	}
}

func TestApplyPatchMultiFileAddUpdateDelete(t *testing.T) {
	workDir := t.TempDir()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tool.NewFileStateTracker()}
	_ = os.WriteFile(filepath.Join(workDir, "old.txt"), []byte("goodbye\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "keep.go"), []byte("package p\nconst X = 1\n"), 0o644)

	patch := `*** Begin Patch
*** Add File: sub/new.go
+package sub
+const Y = 2
*** Update File: keep.go
@@
 package p
-const X = 1
+const X = 99
*** Delete File: old.txt
*** End Patch`

	in, _ := json.Marshal(map[string]string{"patch": patch})
	res := builtin.ApplyPatchTool{}.Execute(context.Background(), cctx, in)
	if res.IsError {
		t.Fatalf("ApplyPatch failed: %s", res.Output)
	}
	if _, err := os.Stat(filepath.Join(workDir, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected old.txt to be deleted, stat err=%v", err)
	}
	keepBytes, _ := os.ReadFile(filepath.Join(workDir, "keep.go"))
	if !strings.Contains(string(keepBytes), "const X = 99") {
		t.Fatalf("unexpected keep.go content: %s", string(keepBytes))
	}
	newBytes, err := os.ReadFile(filepath.Join(workDir, "sub", "new.go"))
	if err != nil || !strings.Contains(string(newBytes), "const Y = 2") {
		t.Fatalf("unexpected sub/new.go content: %q err=%v", string(newBytes), err)
	}
}

func TestGlobAndGrep(t *testing.T) {
	workDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(workDir, "pkg"), 0o755)
	_ = os.WriteFile(filepath.Join(workDir, "pkg", "alpha.go"), []byte("package pkg\n// FindMeToken here\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "README.md"), []byte("FindMeToken in markdown\n"), 0o644)

	cctx := tool.CallContext{WorkDir: workDir}
	ctx := context.Background()

	globIn, _ := json.Marshal(map[string]any{"pattern": "**/*.go"})
	globRes := builtin.GlobTool{}.Execute(ctx, cctx, globIn)
	if globRes.IsError || !strings.Contains(globRes.Output, "alpha.go") || strings.Contains(globRes.Output, "README.md") {
		t.Fatalf("unexpected Glob output:\n%s", globRes.Output)
	}

	grepIn, _ := json.Marshal(map[string]any{
		"pattern":          "findmetoken",
		"glob":             "*.go",
		"case_insensitive": true,
	})
	grepRes := builtin.GrepTool{}.Execute(ctx, cctx, grepIn)
	if grepRes.IsError || !strings.Contains(grepRes.Output, "alpha.go:2:") || strings.Contains(grepRes.Output, "README.md") {
		t.Fatalf("unexpected Grep output:\n%s", grepRes.Output)
	}
}

func TestBashExecutionAndTimeoutKill(t *testing.T) {
	workDir := t.TempDir()
	cctx := tool.CallContext{WorkDir: workDir}
	bash := builtin.BashTool{}

	okIn, _ := json.Marshal(map[string]any{"command": "echo hi-pxs"})
	okRes := bash.Execute(context.Background(), cctx, okIn)
	if okRes.IsError || !strings.Contains(okRes.Output, "hi-pxs") {
		t.Fatalf("unexpected Bash success output: %+v", okRes)
	}

	// Verify IsConcurrencySafe / IsMutating delegation
	roIn, _ := json.Marshal(map[string]any{"command": "git status"})
	rwIn, _ := json.Marshal(map[string]any{"command": "rm -f tmp.txt"})
	if !bash.IsConcurrencySafe(roIn) || bash.IsMutating(roIn) {
		t.Fatal("expected read-only command to be concurrency-safe")
	}
	if bash.IsConcurrencySafe(rwIn) || !bash.IsMutating(rwIn) {
		t.Fatal("expected mutating command not to be concurrency-safe")
	}

	// Verify timeout kills process group quickly
	start := time.Now()
	timeoutCommand := "sleep 10"
	_, _, shellKind := builtin.ResolveShell()
	if shellKind == "cmd" {
		timeoutCommand = "ping -n 10 127.0.0.1"
	}
	toIn, _ := json.Marshal(map[string]any{
		"command":    timeoutCommand,
		"timeout_ms": 150,
	})
	toRes := bash.Execute(context.Background(), cctx, toIn)
	elapsed := time.Since(start)
	if !toRes.IsError || !strings.Contains(toRes.Output, "timed out") {
		t.Fatalf("expected timeout error from Bash, got %+v", toRes)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took too long to kill process group: %v", elapsed)
	}
}

type fakeClientTerminalFS struct {
	calls    int
	command  string
	cwd      string
	timeout  time.Duration
	output   string
	exitCode int
	runErr   error
}

func (f *fakeClientTerminalFS) ReadTextFile(context.Context, string) (string, error) {
	return "", errors.New("not implemented")
}

func (f *fakeClientTerminalFS) WriteTextFile(context.Context, string, string) error {
	return errors.New("not implemented")
}

func (f *fakeClientTerminalFS) RunCommand(_ context.Context, command, cwd string, timeout time.Duration) (string, int, error) {
	f.calls++
	f.command = command
	f.cwd = cwd
	f.timeout = timeout
	return f.output, f.exitCode, f.runErr
}

func TestBashUsesClientTerminalWhenPresent(t *testing.T) {
	workDir := t.TempDir()
	clientTerminal := &fakeClientTerminalFS{output: "client terminal output"}
	cctx := tool.CallContext{WorkDir: workDir, FS: clientTerminal}
	bash := builtin.BashTool{}

	in, _ := json.Marshal(map[string]any{"command": "echo delegated", "timeout_ms": 150})
	res := bash.Execute(context.Background(), cctx, in)
	if res.IsError || res.Output != "client terminal output" {
		t.Fatalf("unexpected delegated Bash result: %+v", res)
	}
	if clientTerminal.calls != 1 || clientTerminal.command != "echo delegated" || clientTerminal.cwd != workDir {
		t.Fatalf("ClientTerminal was not used as expected: %+v", clientTerminal)
	}
	if clientTerminal.timeout != 150*time.Millisecond {
		t.Fatalf("unexpected delegated timeout: %v", clientTerminal.timeout)
	}

	clientTerminal.output = "failed output"
	clientTerminal.exitCode = 7
	failing := bash.Execute(context.Background(), cctx, in)
	if !failing.IsError || !strings.Contains(failing.Output, "failed output") || !strings.Contains(failing.Output, "[exit code 7]") {
		t.Fatalf("non-zero ClientTerminal exit was not formatted like local Bash: %+v", failing)
	}
}

func TestTodoToolStateAndSummary(t *testing.T) {
	todo := builtin.NewTodoTool()
	in, _ := json.Marshal(map[string]any{
		"todos": []builtin.TodoItem{
			{Content: "Build MCP", Status: "completed"},
			{Content: "Run tests", Status: "in_progress"},
		},
	})
	if sum := todo.Summarize(in); sum != "TodoWrite(1/2 completed)" {
		t.Fatalf("unexpected Summarize: %q", sum)
	}
	res := todo.Execute(context.Background(), tool.CallContext{}, in)
	if res.IsError || !strings.Contains(res.Output, "[x] Build MCP") || !strings.Contains(res.Output, "[~] Run tests") {
		t.Fatalf("unexpected TodoWrite output: %+v", res)
	}
	items := todo.Items()
	if len(items) != 2 || items[1].Status != "in_progress" {
		t.Fatalf("unexpected stored todo items: %+v", items)
	}
}

func TestAskUserQuestionTool(t *testing.T) {
	ask := builtin.AskUserTool{}
	in, _ := json.Marshal(map[string]any{
		"question": "Which DB driver?",
		"options":  []string{"sqlite", "postgres"},
	})

	// 1. Headless fallback when AskUser callback is nil
	resNil := ask.Execute(context.Background(), tool.CallContext{}, in)
	if resNil.IsError || !strings.Contains(resNil.Output, "unavailable") {
		t.Fatalf("expected non-interactive fallback, got %+v", resNil)
	}

	// 2. Interactive callback returns user choice
	resOK := ask.Execute(context.Background(), tool.CallContext{
		AskUser: func(_ context.Context, q string, opts []string) (string, error) {
			if q != "Which DB driver?" || len(opts) != 2 {
				t.Fatalf("unexpected AskUser args: q=%q opts=%v", q, opts)
			}
			return "sqlite", nil
		},
	}, in)
	if resOK.IsError || resOK.Output != "User answer: sqlite" {
		t.Fatalf("unexpected AskUser output: %+v", resOK)
	}

	// 3. Aborted callback propagates error
	resErr := ask.Execute(context.Background(), tool.CallContext{
		AskUser: func(context.Context, string, []string) (string, error) {
			return "", errors.New("cancelled")
		},
	}, in)
	if !resErr.IsError {
		t.Fatalf("expected IsError=true when AskUser returns error, got %+v", resErr)
	}
}
