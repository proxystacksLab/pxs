package builtin_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/config"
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
	if !st.IsConcurrencySafe(nil) || st.IsMutating(nil) {
		t.Fatal("SkillTool must be concurrency-safe and non-mutating")
	}
	if got := st.Summarize(json.RawMessage(`{"skill":"/pdf"}`)); got != "Skill(pdf)" {
		t.Fatalf("Summarize() = %q, want Skill(pdf)", got)
	}

	// Case-insensitive + leading slash + $ARGUMENTS replacement + allowed-tools injection
	res := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"skill":"/PDF","args":"report-q4.pdf"}`))
	if res.IsError {
		t.Fatalf("SkillTool failed: %s", res.Output)
	}
	if !strings.HasPrefix(res.Output, `<skill name="pdf" base_dir="`) || !strings.HasSuffix(res.Output, "</skill>") {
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

	// Verify allowed-tools was added to permission.Policy and permits `git commit` without asking
	if chk := policy.CheckShell("git commit -m test"); chk.Decision != permission.DecisionAllow {
		t.Fatalf("expected Bash(git:*) rule from skill frontmatter to allow git commit, got %+v", chk)
	}

	// Bracketed allowed_tools + args appended when $ARGUMENTS placeholder is absent
	res2 := st.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"skill":"deploy-check","args":"v1.2.0"}`))
	if res2.IsError {
		t.Fatalf("SkillTool deploy-check failed: %s", res2.Output)
	}
	if !strings.Contains(res2.Output, "Run pre-release checks cleanly.\n\nArguments: v1.2.0") {
		t.Fatalf("expected trailing Arguments section, got: %s", res2.Output)
	}
	if chk := policy.CheckFileWrite(filepath.Join(workDir, "docs", "release.md")); chk.Decision != permission.DecisionAllow {
		t.Fatalf("expected Edit(docs/**) from allowed_tools to allow docs write, got %+v", chk)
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
