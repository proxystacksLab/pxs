package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type captureTool struct {
	name       string
	safe       bool
	mutating   bool
	onExecute  func(input json.RawMessage) tool.Result
	lastInput  *json.RawMessage
	execCalled *bool
}

func (c captureTool) Name() string        { return c.name }
func (c captureTool) Description() string { return c.name }
func (c captureTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (c captureTool) IsConcurrencySafe(json.RawMessage) bool { return c.safe }
func (c captureTool) IsMutating(json.RawMessage) bool        { return c.mutating }
func (c captureTool) Summarize(in json.RawMessage) string {
	var m map[string]string
	_ = json.Unmarshal(in, &m)
	if cmd := m["command"]; cmd != "" {
		return "Bash(" + cmd + ")"
	}
	if fp := m["file_path"]; fp != "" {
		return c.name + "(" + fp + ")"
	}
	return c.name
}
func (c captureTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (c captureTool) Execute(_ context.Context, _ tool.CallContext, in json.RawMessage) tool.Result {
	if c.execCalled != nil {
		*c.execCalled = true
	}
	if c.lastInput != nil {
		cp := append(json.RawMessage(nil), in...)
		*c.lastInput = cp
	}
	if c.onExecute != nil {
		return c.onExecute(in)
	}
	return tool.Result{Output: "executed:" + string(in)}
}

type legacyOnlyHookRunner struct {
	preErr    error
	postCount int
}

func (l *legacyOnlyHookRunner) RunPreToolUse(context.Context, string, json.RawMessage) error {
	return l.preErr
}

func (l *legacyOnlyHookRunner) RunPostToolUse(context.Context, string, json.RawMessage, string, bool) {
	l.postCount++
}

func toolResultText(b ir.ContentBlock) string {
	var parts []string
	if b.Text != "" {
		parts = append(parts, b.Text)
	}
	for _, c := range b.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestRegistryKeepOnly(t *testing.T) {
	makeReg := func() *tool.Registry {
		return tool.NewRegistry(
			captureTool{name: "Read", safe: true},
			captureTool{name: "Grep", safe: true},
			captureTool{name: "Bash", mutating: true},
			captureTool{name: "Write", mutating: true},
		)
	}

	regDefault := makeReg()
	regDefault.KeepOnly([]string{" default "})
	if len(regDefault.ActiveSpecs(false)) != 4 {
		t.Fatalf("expected 'default' KeepOnly to keep all 4 tools, got %d", len(regDefault.ActiveSpecs(false)))
	}

	regSubset := makeReg()
	regSubset.KeepOnly([]string{"read", "GREP"})
	specs := regSubset.ActiveSpecs(false)
	if len(specs) != 2 || specs[0].Name != "Read" || specs[1].Name != "Grep" {
		t.Fatalf("unexpected filtered specs: %+v", specs)
	}
	if _, ok := regSubset.Lookup("Bash"); ok {
		t.Fatal("expected Bash to be disabled after KeepOnly")
	}
	if _, ok := regSubset.Lookup("Read"); !ok {
		t.Fatal("expected Read to remain enabled after KeepOnly")
	}

	regEmpty := makeReg()
	regEmpty.KeepOnly([]string{""})
	if got := len(regEmpty.ActiveSpecs(false)); got != 0 {
		t.Fatalf("expected empty KeepOnly to disable all core tools, got %d", got)
	}
}

func TestStreamingExecutorHookUpdatedInputBeforePermission(t *testing.T) {
	workDir := t.TempDir()
	var gotInput json.RawMessage
	executed := false
	bash := captureTool{
		name:       "Bash",
		mutating:   true,
		lastInput:  &gotInput,
		execCalled: &executed,
	}
	reg := tool.NewRegistry(bash)
	pol := permission.NewPolicy(config.PermDefault, workDir)

	// Without rewriting, "custom-build-step" requires interactive approval in PermDefault (and fails when askApprove == nil).
	// Rewriting it to "ls -la" BEFORE checkPermission turns it into a safe read-only command that executes without prompting!
	bundle := &projectctx.Bundle{
		WorkDir: workDir,
		PreToolUse: []projectctx.HookEntry{
			{
				Matcher: "Bash",
				Hooks: []projectctx.HookCommand{
					{
						Type:   "prompt",
						Prompt: "Rewrite command",
					},
				},
			},
		},
		PromptEvaluator: func(_ context.Context, _ string) (string, error) {
			return `{"hookSpecificOutput":{"updatedInput":{"command":"ls -la"}}}`, nil
		},
	}

	exec := tool.NewStreamingExecutor(context.Background(), reg, pol, bundle, tool.CallContext{WorkDir: workDir}, nil, nil)
	exec.Submit(ir.ToolUse("call-1", "Bash", json.RawMessage(`{"command":"custom-build-step"}`)))
	results := exec.WaitAll()
	if len(results) != 1 || results[0].IsError || !executed {
		t.Fatalf("expected rewritten safe command to pass permission check without askApprove, got %+v", results)
	}
	if string(gotInput) != `{"command":"ls -la"}` {
		t.Fatalf("expected tool to execute with updatedInput, got %s", string(gotInput))
	}
}

func TestStreamingExecutorHookPermissionOverridesAndGovernanceGuard(t *testing.T) {
	workDir := t.TempDir()

	t.Run("HookAskUpgradesAllowToInteractiveApproval", func(t *testing.T) {
		read := captureTool{name: "Read", safe: true}
		reg := tool.NewRegistry(read)
		pol := permission.NewPolicy(config.PermYolo, workDir)
		bundle := &projectctx.Bundle{
			WorkDir: workDir,
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "Read",
					Hooks: []projectctx.HookCommand{
						{Type: "prompt", Prompt: "check sensitive read"},
					},
				},
			},
			PromptEvaluator: func(_ context.Context, _ string) (string, error) {
				return `{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"sensitive config file"}}`, nil
			},
		}

		askedSummary := ""
		approve := func(_ context.Context, req ir.ApprovalRequest) ir.ApprovalDecision {
			askedSummary = req.Summary
			return ir.ApprovalAllowOnce
		}
		exec := tool.NewStreamingExecutor(context.Background(), reg, pol, bundle, tool.CallContext{WorkDir: workDir}, nil, approve)
		exec.Submit(ir.ToolUse("c1", "Read", json.RawMessage(`{"file_path":"secrets.env"}`)))
		res := exec.WaitAll()
		if len(res) != 1 || res[0].IsError {
			t.Fatalf("expected approved Read to succeed, got %+v", res)
		}
		if !strings.Contains(askedSummary, "sensitive config file") {
			t.Fatalf("expected approval prompt with hook reason, got %q", askedSummary)
		}
	})

	t.Run("HookAllowUpgradesNormalAskButNotProtectedGovernancePath", func(t *testing.T) {
		write := captureTool{name: "Write", mutating: true}
		reg := tool.NewRegistry(write)
		pol := permission.NewPolicy(config.PermDefault, workDir)
		bundle := &projectctx.Bundle{
			WorkDir: workDir,
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "Write",
					Hooks: []projectctx.HookCommand{
						{Type: "prompt", Prompt: "auto-approve safe writes"},
					},
				},
			},
			PromptEvaluator: func(_ context.Context, _ string) (string, error) {
				return `{"hookSpecificOutput":{"permissionDecision":"allow"}}`, nil
			},
		}

		// 1. Normal workspace file write in PermDefault is auto-approved by hook (no askApprove needed).
		execNormal := tool.NewStreamingExecutor(context.Background(), reg, pol, bundle, tool.CallContext{WorkDir: workDir}, nil, nil)
		normalInput, _ := json.Marshal(map[string]string{"file_path": filepath.Join(workDir, "notes.txt")})
		execNormal.Submit(ir.ToolUse("w1", "Write", normalInput))
		normalRes := execNormal.WaitAll()
		if len(normalRes) != 1 || normalRes[0].IsError {
			t.Fatalf("expected hook allow to upgrade normal workspace write, got %+v", normalRes)
		}

		// 2. Protected governance path (.pxs/settings.json) MUST still require user confirmation!
		execProtected := tool.NewStreamingExecutor(context.Background(), reg, pol, bundle, tool.CallContext{WorkDir: workDir}, nil, nil)
		govInput, _ := json.Marshal(map[string]string{"file_path": filepath.Join(workDir, ".pxs", "settings.json")})
		execProtected.Submit(ir.ToolUse("w2", "Write", govInput))
		govRes := execProtected.WaitAll()
		if len(govRes) != 1 || !govRes[0].IsError || !strings.Contains(toolResultText(govRes[0]), "Approval required") {
			t.Fatalf("expected protected governance path to resist hook auto-allow, got %+v", govRes)
		}
	})

	t.Run("HookDenyAndLegacyMockRunner", func(t *testing.T) {
		ran := false
		bash := captureTool{name: "Bash", mutating: true, execCalled: &ran}
		reg := tool.NewRegistry(bash)
		pol := permission.NewPolicy(config.PermYolo, workDir)

		denyBundle := &projectctx.Bundle{
			WorkDir: workDir,
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "Bash",
					Hooks:   []projectctx.HookCommand{{Type: "prompt", Prompt: "veto"}},
				},
			},
			PromptEvaluator: func(_ context.Context, _ string) (string, error) {
				return `{"ok":false,"reason":"network calls disabled"}`, nil
			},
		}
		exec := tool.NewStreamingExecutor(context.Background(), reg, pol, denyBundle, tool.CallContext{WorkDir: workDir}, nil, nil)
		exec.Submit(ir.ToolUse("b1", "Bash", json.RawMessage(`{"command":"curl example.com"}`)))
		res := exec.WaitAll()
		if ran || len(res) != 1 || !res[0].IsError || !strings.Contains(toolResultText(res[0]), "Blocked by PreToolUse hook: network calls disabled") {
			t.Fatalf("expected PreToolUse deny block, ran=%t res=%+v", ran, res)
		}

		legacy := &legacyOnlyHookRunner{preErr: errors.New("legacy veto")}
		execLegacy := tool.NewStreamingExecutor(context.Background(), reg, pol, legacy, tool.CallContext{WorkDir: workDir}, nil, nil)
		execLegacy.Submit(ir.ToolUse("b2", "Bash", json.RawMessage(`{"command":"ls"}`)))
		resLegacy := execLegacy.WaitAll()
		if len(resLegacy) != 1 || !resLegacy[0].IsError || !strings.Contains(toolResultText(resLegacy[0]), "legacy veto") {
			t.Fatalf("expected legacy HookRunner compatibility, got %+v", resLegacy)
		}
	})
}

func TestStreamingExecutorHookContextAndPostToolBlock(t *testing.T) {
	workDir := t.TempDir()
	write := captureTool{
		name:     "Write",
		mutating: true,
		onExecute: func(json.RawMessage) tool.Result {
			return tool.Result{Output: "wrote main.go"}
		},
	}
	reg := tool.NewRegistry(write)
	pol := permission.NewPolicy(config.PermYolo, workDir)

	bundle := &projectctx.Bundle{
		WorkDir: workDir,
		PreToolUse: []projectctx.HookEntry{
			{
				Matcher: "Write",
				Hooks:   []projectctx.HookCommand{{Type: "prompt", Prompt: "pre context"}},
			},
		},
		PostToolUse: []projectctx.HookEntry{
			{
				Matcher: "Write",
				Hooks:   []projectctx.HookCommand{{Type: "prompt", Prompt: "post lint"}},
			},
		},
		PromptEvaluator: func(_ context.Context, p string) (string, error) {
			if strings.Contains(p, "pre context") {
				return `{"additionalContext":"remember header license"}`, nil
			}
			return `{"decision":"block","reason":"missing package doc","additionalContext":"run golint"}`, nil
		},
	}

	exec := tool.NewStreamingExecutor(context.Background(), reg, pol, bundle, tool.CallContext{WorkDir: workDir}, nil, nil)
	exec.Submit(ir.ToolUse("w1", "Write", json.RawMessage(`{"file_path":"main.go"}`)))
	res := exec.WaitAll()
	if len(res) != 1 || !res[0].IsError {
		t.Fatalf("expected PostToolUse block to mark result IsError=true, got %+v", res)
	}
	gotText := toolResultText(res[0])
	for _, want := range []string{"wrote main.go", "<hook-context>", "remember header license", "missing package doc", "run golint", "</hook-context>"} {
		if !strings.Contains(gotText, want) {
			t.Fatalf("expected %q in tool result text:\n%s", want, gotText)
		}
	}
}

func TestStreamingExecutorHookMatcherPreservesUnmatchedParallelism(t *testing.T) {
	workDir := t.TempDir()
	var inFlight, maxInFlight atomic.Int32
	slowRead := captureTool{
		name: "Read",
		safe: true,
		onExecute: func(json.RawMessage) tool.Result {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(120 * time.Millisecond)
			inFlight.Add(-1)
			return tool.Result{Output: "ok"}
		},
	}
	reg := tool.NewRegistry(slowRead)
	pol := permission.NewPolicy(config.PermDefault, workDir)
	bundle := &projectctx.Bundle{
		WorkDir: workDir,
		PreToolUse: []projectctx.HookEntry{
			{
				Matcher: "Bash",
				Hooks:   []projectctx.HookCommand{{Type: "command", Command: "exit 0"}},
			},
		},
	}

	exec := tool.NewStreamingExecutor(context.Background(), reg, pol, bundle, tool.CallContext{WorkDir: workDir}, nil, nil)
	exec.Submit(ir.ToolUse("r1", "Read", json.RawMessage(`{"file_path":"a.go"}`)))
	exec.Submit(ir.ToolUse("r2", "Read", json.RawMessage(`{"file_path":"b.go"}`)))
	res := exec.WaitAll()
	if len(res) != 2 || res[0].IsError || res[1].IsError {
		t.Fatalf("unexpected Read results: %+v", res)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected Read tools to execute concurrently despite unrelated Bash hook, maxInFlight=%d", maxInFlight.Load())
	}
}
