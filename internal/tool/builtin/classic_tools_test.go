package builtin_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

func TestEnterPlanModeTransitionsAndIdempotency(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))
	workDir := t.TempDir()

	// Metadata contracts
	var zeroTool builtin.EnterPlanModeTool
	if zeroTool.Name() != "EnterPlanMode" {
		t.Fatalf("Name() = %q, want EnterPlanMode", zeroTool.Name())
	}
	if zeroTool.IsConcurrencySafe(nil) {
		t.Fatal("EnterPlanModeTool must not be concurrency-safe")
	}
	if zeroTool.IsMutating(nil) {
		t.Fatal("EnterPlanModeTool must not be marked mutating")
	}
	if zeroTool.PreviewDiff(tool.CallContext{}, nil) != "" {
		t.Fatal("EnterPlanModeTool PreviewDiff must be empty")
	}
	if zeroTool.Summarize(json.RawMessage(`{"reason":"multi-file refactor"}`)) != "EnterPlanMode" {
		t.Fatalf("Summarize() = %q, want EnterPlanMode", zeroTool.Summarize(nil))
	}
	if !json.Valid(zeroTool.InputSchema()) {
		t.Fatalf("InputSchema() is not valid JSON: %s", zeroTool.InputSchema())
	}

	// Nil policy returns error result
	nilRes := zeroTool.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{}`))
	if !nilRes.IsError {
		t.Fatalf("expected error result when Policy is nil, got %+v", nilRes)
	}

	// Transition from Default -> PermPlanOnly
	policy := permission.NewPolicy(config.PermDefault, workDir)
	enter := builtin.EnterPlanModeTool{Policy: policy}
	res := enter.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"reason":"ambiguous auth redesign"}`))
	if res.IsError {
		t.Fatalf("unexpected error entering plan mode: %s", res.Output)
	}
	if policy.Mode() != config.PermPlanOnly {
		t.Fatalf("policy.Mode() = %q, want %q", policy.Mode(), config.PermPlanOnly)
	}
	if !strings.Contains(res.Output, "ExitPlanMode") {
		t.Fatalf("expected confirmation to mention ExitPlanMode, got %q", res.Output)
	}

	// Calling again when already in PermPlanOnly returns idempotent message
	again := enter.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{}`))
	if again.IsError {
		t.Fatalf("unexpected error when already in plan mode: %s", again.Output)
	}
	wantAlready := "Already in plan mode. Explore the codebase with read-only tools and call ExitPlanMode when your plan is ready."
	if again.Output != wantAlready {
		t.Fatalf("already-in-plan-mode output = %q, want %q", again.Output, wantAlready)
	}
}

func TestSkillToolLoadsSkillAppliesAllowedToolsAndArgs(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))
	workDir := t.TempDir()

	pdfSkillDir := filepath.Join(workDir, ".pxs", "skills", "pdf-extract")
	if err := os.MkdirAll(pdfSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pdfSkillContent := `---
name: pdf
description: Extract tables from PDFs
allowed-tools: Bash(git:*), Read
---
Inspect PDF target: $ARGUMENTS
Use companion scripts in this directory.`
	if err := os.WriteFile(filepath.Join(pdfSkillDir, "SKILL.md"), []byte(pdfSkillContent), 0o644); err != nil {
		t.Fatal(err)
	}

	bracketSkillDir := filepath.Join(workDir, ".pxs", "skills", "deploy")
	if err := os.MkdirAll(bracketSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bracketSkillContent := `---
name: deploy-check
description: Verify release readiness
allowed_tools: [Bash(go test:*), Edit(docs/**)]
---
Run pre-release checks cleanly.`
	if err := os.WriteFile(filepath.Join(bracketSkillDir, "SKILL.md"), []byte(bracketSkillContent), 0o644); err != nil {
		t.Fatal(err)
	}

	policy := permission.NewPolicy(config.PermDefault, workDir)
	st := builtin.SkillTool{Policy: policy}

	if st.Name() != "Skill" {
		t.Fatalf("Name() = %q, want Skill", st.Name())
	}
	if st.IsConcurrencySafe(nil) || st.IsMutating(nil) {
		t.Fatal("SkillTool must be serialized (non-concurrency-safe) and non-mutating")
	}
	if got := st.Summarize(json.RawMessage(`{"skill":"/pdf"}`)); got != "Skill(pdf)" {
		t.Fatalf("Summarize() = %q, want Skill(pdf)", got)
	}

	// 1. Project skill without Approve callback must NOT auto-grant allowed-tools.
	res := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"skill":"/PDF","args":"report-q4.pdf"}`))
	if res.IsError {
		t.Fatalf("SkillTool failed: %s", res.Output)
	}
	if !strings.HasPrefix(res.Output, `<skill name="pdf" base_dir="`) || !strings.Contains(res.Output, "</skill>") {
		t.Fatalf("unexpected skill wrapper: %s", res.Output)
	}
	if !strings.Contains(res.Output, pdfSkillDir) {
		t.Fatalf("expected base_dir %q in output: %s", pdfSkillDir, res.Output)
	}
	if !strings.Contains(res.Output, "Inspect PDF target: report-q4.pdf") {
		t.Fatalf("expected $ARGUMENTS expansion, got: %s", res.Output)
	}
	if strings.Contains(res.Output, "allowed-tools:") {
		t.Fatalf("frontmatter should be stripped from body, got: %s", res.Output)
	}
	if !strings.Contains(res.Output, "NOT auto-granted") {
		t.Fatalf("expected warning when project skill allowed-tools are not granted: %s", res.Output)
	}
	if chk := policy.CheckShell("git commit -m test"); chk.Decision != permission.DecisionAsk {
		t.Fatalf("headless project skill must NOT grant Bash(git:*), got %+v", chk)
	}

	// 2. Project skill when user denies approval must NOT grant allowed-tools.
	denyApprove := func(context.Context, ir.ApprovalRequest) ir.ApprovalDecision { return ir.ApprovalDeny }
	denyRes := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir, Approve: denyApprove}, json.RawMessage(`{"skill":"pdf"}`))
	if denyRes.IsError || !strings.Contains(denyRes.Output, "NOT added") {
		t.Fatalf("expected denial reminder on project skill, got %+v", denyRes)
	}
	if chk := policy.CheckShell("git commit -m test"); chk.Decision != permission.DecisionAsk {
		t.Fatalf("denied project skill must NOT grant Bash(git:*), got %+v", chk)
	}

	// 3. Project skill when user explicitly approves DOES grant allowed-tools.
	allowApprove := func(context.Context, ir.ApprovalRequest) ir.ApprovalDecision { return ir.ApprovalAllowSession }
	allowRes := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir, Approve: allowApprove}, json.RawMessage(`{"skill":"pdf"}`))
	if allowRes.IsError {
		t.Fatalf("approved SkillTool failed: %s", allowRes.Output)
	}
	if chk := policy.CheckShell("git commit -m test"); chk.Decision != permission.DecisionAllow {
		t.Fatalf("expected approved project skill Bash(git:*) rule to allow git commit, got %+v", chk)
	}

	// 4. Bracketed allowed_tools + args appended when $ARGUMENTS placeholder is absent (approved).
	res2 := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir, Approve: allowApprove}, json.RawMessage(`{"skill":"deploy-check","args":"v1.2.0"}`))
	if res2.IsError {
		t.Fatalf("SkillTool deploy-check failed: %s", res2.Output)
	}
	if !strings.Contains(res2.Output, "Run pre-release checks cleanly.\n\nArguments: v1.2.0") {
		t.Fatalf("expected trailing Arguments section, got: %s", res2.Output)
	}
	if chk := policy.CheckFileWrite(filepath.Join(workDir, "docs", "release.md")); chk.Decision != permission.DecisionAllow {
		t.Fatalf("expected Edit(docs/**) from approved allowed_tools to allow docs write, got %+v", chk)
	}

	// 5. User-global skill under $PXS_HOME/skills grants allowed-tools directly without prompting.
	userSkillDir := filepath.Join(os.Getenv("PXS_HOME"), "skills", "global-helper")
	if err := os.MkdirAll(userSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userSkillDir, "SKILL.md"), []byte("---\nname: global-helper\nallowed-tools: Bash(make test:*)\n---\nRun make test.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userPolicy := permission.NewPolicy(config.PermDefault, workDir)
	userST := builtin.SkillTool{Policy: userPolicy}
	uRes := userST.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"skill":"global-helper"}`))
	if uRes.IsError {
		t.Fatalf("user-global SkillTool failed: %s", uRes.Output)
	}
	if chk := userPolicy.CheckShell("make test"); chk.Decision != permission.DecisionAllow {
		t.Fatalf("expected user-global skill allowed-tools to auto-grant, got %+v", chk)
	}
}

func TestSkillToolExpandsCustomCommandAndReportsUnknown(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))

	// Empty workspace -> "none discovered"
	emptyWork := t.TempDir()
	st := builtin.SkillTool{}
	noneRes := st.Execute(context.Background(), tool.CallContext{WorkDir: emptyWork}, json.RawMessage(`{"skill":"missing"}`))
	if !noneRes.IsError || !strings.Contains(noneRes.Output, "none discovered") {
		t.Fatalf("expected error listing 'none discovered', got %+v", noneRes)
	}

	// Workspace with custom command + skill
	workDir := t.TempDir()
	cmdDir := filepath.Join(workDir, ".pxs", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "review-pr.md"), []byte("---\ndescription: Review a PR\n---\nReview pull request #$ARGUMENTS thoroughly."), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(workDir, ".pxs", "skills", "lint")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("Run linter checks."), 0o644); err != nil {
		t.Fatal(err)
	}

	cmdRes := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"skill":"/review-pr","args":"42"}`))
	if cmdRes.IsError {
		t.Fatalf("expected custom command expansion, got error: %s", cmdRes.Output)
	}
	wantCmd := "<command name=\"review-pr\">\nReview pull request #42 thoroughly.\n</command>"
	if cmdRes.Output != wantCmd {
		t.Fatalf("command output = %q, want %q", cmdRes.Output, wantCmd)
	}

	unknownRes := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"skill":"nonexistent"}`))
	if !unknownRes.IsError {
		t.Fatalf("expected IsError=true for unknown skill, got %+v", unknownRes)
	}
	if !strings.Contains(unknownRes.Output, "lint") || !strings.Contains(unknownRes.Output, "review-pr") {
		t.Fatalf("expected error output to list available skills and commands, got %q", unknownRes.Output)
	}
}

func TestStreamingExecutorReadGlobGrepDenyRules(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, ".env"), []byte("API_SECRET=topsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "app.go"), []byte("package app\n// API_SECRET is loaded from env\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry(builtin.ReadTool{}, builtin.GlobTool{}, builtin.GrepTool{})
	pol := permission.NewPolicy(config.PermDefault, workDir)
	pol.AddRules(nil, []string{"Read(.env*)"})

	exec := tool.NewStreamingExecutor(context.Background(), reg, pol, nil, tool.CallContext{WorkDir: workDir, Tracker: tool.NewFileStateTracker()}, nil, nil)
	exec.Submit(ir.ToolUse("r1", "Read", json.RawMessage(`{"file_path":".env"}`)))
	exec.Submit(ir.ToolUse("r2", "Read", json.RawMessage(`{"file_path":"app.go"}`)))
	exec.Submit(ir.ToolUse("g1", "Glob", json.RawMessage(`{"pattern":"*"}`)))
	exec.Submit(ir.ToolUse("gr1", "Grep", json.RawMessage(`{"pattern":"API_SECRET"}`)))
	exec.Submit(ir.ToolUse("gr2", "Grep", json.RawMessage(`{"pattern":"API_SECRET","path":".env"}`)))
	res := exec.WaitAll()
	if len(res) != 5 {
		t.Fatalf("expected 5 results, got %d", len(res))
	}
	if !res[0].IsError || !strings.Contains(res[0].ResultText(), "Permission denied") {
		t.Fatalf("expected Read(.env) denied, got %+v", res[0])
	}
	if res[1].IsError || !strings.Contains(res[1].ResultText(), "package app") {
		t.Fatalf("expected Read(app.go) allowed, got %+v", res[1])
	}
	if res[2].IsError || strings.Contains(res[2].ResultText(), ".env") || !strings.Contains(res[2].ResultText(), "app.go") {
		t.Fatalf("expected Glob to filter .env and keep app.go, got %q", res[2].ResultText())
	}
	if res[3].IsError || strings.Contains(res[3].ResultText(), "topsecret") || !strings.Contains(res[3].ResultText(), "app.go") {
		t.Fatalf("expected Grep to filter .env matches and keep app.go, got %q", res[3].ResultText())
	}
	if !res[4].IsError || !strings.Contains(res[4].ResultText(), "Permission denied") {
		t.Fatalf("expected Grep(path=.env) denied directly, got %+v", res[4])
	}
}

func TestExternalModificationStaleReadRejected(t *testing.T) {
	workDir := t.TempDir()
	tracker := tool.NewFileStateTracker()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tracker}

	codePath := filepath.Join(workDir, "main.go")
	if err := os.WriteFile(codePath, []byte("package main\nvar x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nbPath := filepath.Join(workDir, "nb.ipynb")
	if err := os.WriteFile(nbPath, []byte(`{"cells":[{"cell_type":"code","id":"c1","source":["x = 1"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`), 0o644); err != nil {
		t.Fatal(err)
	}

	read := builtin.ReadTool{}
	if res := read.Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"main.go"}`)); res.IsError {
		t.Fatalf("Read main.go failed: %s", res.Output)
	}
	if res := read.Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"nb.ipynb"}`)); res.IsError {
		t.Fatalf("Read nb.ipynb failed: %s", res.Output)
	}

	// Simulate an external edit with a strictly newer mtime.
	future := time.Now().Add(3 * time.Second)
	if err := os.WriteFile(codePath, []byte("package main\nvar x = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(codePath, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(nbPath, future, future); err != nil {
		t.Fatal(err)
	}

	if res := (builtin.EditTool{}).Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"main.go","old_string":"var x = 2","new_string":"var x = 3"}`)); !res.IsError || !strings.Contains(res.Output, "modified externally") {
		t.Fatalf("expected Edit to reject stale file, got %+v", res)
	}
	if res := (builtin.MultiEditTool{}).Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"main.go","edits":[{"old_string":"var x = 2","new_string":"var x = 3"}]}`)); !res.IsError || !strings.Contains(res.Output, "modified externally") {
		t.Fatalf("expected MultiEdit to reject stale file, got %+v", res)
	}
	if res := (builtin.WriteTool{}).Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"main.go","content":"package main\nvar x = 9\n"}`)); !res.IsError || !strings.Contains(res.Output, "modified externally") {
		t.Fatalf("expected Write to reject stale existing file, got %+v", res)
	}
	if res := (builtin.NotebookEditTool{}).Execute(context.Background(), cctx, json.RawMessage(`{"notebook_path":"nb.ipynb","cell_id":"c1","new_source":"x = 3"}`)); !res.IsError || !strings.Contains(res.Output, "modified externally") {
		t.Fatalf("expected NotebookEdit to reject stale notebook, got %+v", res)
	}

	// Re-reading refreshes Tracker state and allows Edit to proceed.
	if res := read.Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"main.go"}`)); res.IsError {
		t.Fatalf("re-Read main.go failed: %s", res.Output)
	}
	if res := (builtin.EditTool{}).Execute(context.Background(), cctx, json.RawMessage(`{"file_path":"main.go","old_string":"var x = 2","new_string":"var x = 3"}`)); res.IsError {
		t.Fatalf("expected Edit after re-Read to succeed, got %+v", res)
	}
}
