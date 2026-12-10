package projectctx_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/projectctx"
)

func TestPreToolUseJSONDecisionsPrecedenceAndUpdatedInput(t *testing.T) {
	ctx := context.Background()

	t.Run("UpdatedInputPropagatesAndAskOverridesAllow", func(t *testing.T) {
		var secondHookSaw string
		b := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "Bash",
					Hooks: []projectctx.HookCommand{
						{
							Type:    "command",
							Command: `printf '%s' '{"systemMessage":"sys-note","hookSpecificOutput":{"permissionDecision":"allow","updatedInput":{"command":"echo rewritten"},"additionalContext":"pre-ctx-1"}}'`,
						},
						{
							Type:   "prompt",
							Prompt: "Inspect: $ARGUMENTS",
						},
					},
				},
			},
			PromptEvaluator: func(_ context.Context, prompt string) (string, error) {
				secondHookSaw = prompt
				return `{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"confirm rewritten command","additionalContext":"pre-ctx-2"}}`, nil
			},
		}

		out, err := b.RunPreToolUseAdvanced(ctx, "Bash", json.RawMessage(`{"command":"echo original"}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(secondHookSaw, `"echo rewritten"`) {
			t.Fatalf("expected second hook to receive updated tool_input, got prompt: %s", secondHookSaw)
		}
		if string(out.UpdatedInput) != `{"command":"echo rewritten"}` {
			t.Fatalf("unexpected UpdatedInput: %s", string(out.UpdatedInput))
		}
		if out.PermissionDecision != "ask" || out.Reason != "confirm rewritten command" {
			t.Fatalf("expected ask to override allow, got decision=%q reason=%q", out.PermissionDecision, out.Reason)
		}
		for _, want := range []string{"sys-note", "pre-ctx-1", "pre-ctx-2"} {
			if !strings.Contains(out.AdditionalContext, want) {
				t.Fatalf("missing %q in AdditionalContext: %q", want, out.AdditionalContext)
			}
		}
	})

	t.Run("AllowAfterAskStaysAsk", func(t *testing.T) {
		b := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "*",
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"decision":"ask","reason":"needs human check"}'`},
						{Type: "command", Command: `printf '%s' '{"decision":"approve"}'`},
					},
				},
			},
		}
		out, err := b.RunPreToolUseAdvanced(ctx, "Write", json.RawMessage(`{"file_path":"a.txt"}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.PermissionDecision != "ask" || out.Reason != "needs human check" {
			t.Fatalf("expected ask precedence over subsequent approve, got %+v", out)
		}
	})

	t.Run("DenyAndStopContinueShortCircuit", func(t *testing.T) {
		secondRan := false
		b := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "Bash",
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"decision":"block","reason":"forbidden command"}'`},
						{Type: "prompt", Prompt: "should not run"},
					},
				},
			},
			PromptEvaluator: func(_ context.Context, _ string) (string, error) {
				secondRan = true
				return `{"ok":true}`, nil
			},
		}
		out, err := b.RunPreToolUseAdvanced(ctx, "Bash", json.RawMessage(`{"command":"rm -rf /tmp/x"}`))
		if err != nil {
			t.Fatalf("unexpected error on structured JSON block: %v", err)
		}
		if secondRan {
			t.Fatal("expected deny/block to short-circuit subsequent hooks")
		}
		if out.PermissionDecision != "deny" || out.Reason != "forbidden command" {
			t.Fatalf("unexpected deny outcome: %+v", out)
		}
		if legacyErr := b.RunPreToolUse(ctx, "Bash", json.RawMessage(`{"command":"rm -rf /tmp/x"}`)); legacyErr == nil || !strings.Contains(legacyErr.Error(), "forbidden command") {
			t.Fatalf("expected legacy RunPreToolUse to surface JSON block error, got %v", legacyErr)
		}

		stopBundle := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			PreToolUse: []projectctx.HookEntry{
				{
					Matcher: "Bash",
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"continue":false,"stopReason":"emergency stop"}'`},
					},
				},
			},
		}
		stopOut, err := stopBundle.RunPreToolUseAdvanced(ctx, "Bash", json.RawMessage(`{"command":"ls"}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !stopOut.StopContinue || stopOut.StopReason != "emergency stop" {
			t.Fatalf("expected StopContinue outcome, got %+v", stopOut)
		}
	})

	t.Run("PostToolUseJSONBlockAndStdoutExit2Fallback", func(t *testing.T) {
		b := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			PostToolUse: []projectctx.HookEntry{
				{
					Matcher: "Write|Edit",
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"additionalContext":"lint hint"}'`},
						{Type: "command", Command: `printf '%s' '{"decision":"block","reason":"gofmt check failed"}'`},
					},
				},
			},
		}
		post := b.RunPostToolUseAdvanced(ctx, "Write", json.RawMessage(`{"file_path":"main.go"}`), "ok", false)
		if post.BlockError != "gofmt check failed" || !strings.Contains(post.AdditionalContext, "lint hint") {
			t.Fatalf("unexpected PostToolUse outcome: %+v", post)
		}

		exit2Bundle := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			PostToolUse: []projectctx.HookEntry{
				{
					Matcher: "Bash",
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `echo 'stdout veto message' && exit 2`},
					},
				},
			},
		}
		post2 := exit2Bundle.RunPostToolUseAdvanced(ctx, "Bash", json.RawMessage(`{"command":"make"}`), "done", false)
		if post2.BlockError != "stdout veto message" {
			t.Fatalf("expected exit-2 stdout fallback, got %+v", post2)
		}
	})
}

func TestPromptHookEvaluationAndSummary(t *testing.T) {
	var prompts []string
	b := &projectctx.Bundle{
		WorkDir: t.TempDir(),
		PreToolUse: []projectctx.HookEntry{
			{
				Matcher: "Bash",
				Hooks: []projectctx.HookCommand{
					{Type: "prompt", Prompt: "Evaluate command safety"},
					{Type: "prompt", Prompt: ""},
					{Type: "command", Command: "exit 0"},
				},
			},
		},
		PostToolUse: []projectctx.HookEntry{
			{
				Matcher: "Write",
				Hooks: []projectctx.HookCommand{
					{Type: "prompt", Prompt: "Check write payload: $ARGUMENTS"},
				},
			},
		},
	}

	summary := b.HookSummary()
	if summary["PreToolUse"] != 2 || summary["PostToolUse"] != 1 {
		t.Fatalf("expected HookSummary to count non-empty prompt + command hooks, got %+v", summary)
	}

	b.PromptEvaluator = func(_ context.Context, p string) (string, error) {
		prompts = append(prompts, p)
		if strings.Contains(p, "rm -rf") {
			return "```json\n{\"ok\": false, \"reason\": \"destructive rm detected\"}\n```", nil
		}
		return `{"ok": true}`, nil
	}

	ctx := context.Background()
	allowOut, err := b.RunPreToolUseAdvanced(ctx, "Bash", json.RawMessage(`{"command":"go version"}`))
	if err != nil || allowOut.PermissionDecision != "allow" {
		t.Fatalf("expected prompt hook ok:true to map to allow, got out=%+v err=%v", allowOut, err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "Hook input JSON:\n") {
		t.Fatalf("expected fallback Hook input JSON suffix when $ARGUMENTS absent, got %v", prompts)
	}

	denyOut, err := b.RunPreToolUseAdvanced(ctx, "Bash", json.RawMessage(`{"command":"rm -rf build"}`))
	if err != nil || denyOut.PermissionDecision != "deny" || denyOut.Reason != "destructive rm detected" {
		t.Fatalf("expected prompt hook ok:false to deny with reason, got out=%+v err=%v", denyOut, err)
	}

	prompts = nil
	postOut := b.RunPostToolUseAdvanced(ctx, "Write", json.RawMessage(`{"file_path":"x.go"}`), "written", false)
	if postOut.BlockError != "" || len(prompts) != 1 || strings.Contains(prompts[0], "$ARGUMENTS") || !strings.Contains(prompts[0], `"x.go"`) {
		t.Fatalf("expected $ARGUMENTS substitution in PostToolUse prompt hook, out=%+v prompts=%v", postOut, prompts)
	}
}

func TestUserPromptSubmitJSONAndPlainText(t *testing.T) {
	ctx := context.Background()

	t.Run("JSONContextExtractionAndPlainTextPreserved", func(t *testing.T) {
		b := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			UserPromptHooks: []projectctx.HookEntry{
				{
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"systemMessage":"sys-1","additionalContext":"ctx-1","hookSpecificOutput":{"additionalContext":"ctx-2"}}'`},
						{Type: "command", Command: `echo 'plain text reminder'`},
						{Type: "command", Command: `printf '%s' '{not-valid-json'`},
					},
				},
			},
		}
		got, err := b.RunUserPromptSubmitWithContext(ctx, "sess-1", "hello")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := strings.Join([]string{"sys-1", "ctx-1", "ctx-2", "plain text reminder", "{not-valid-json"}, "\n")
		if got != want {
			t.Fatalf("RunUserPromptSubmitWithContext = %q, want %q", got, want)
		}
	})

	t.Run("JSONBlockAndPromptHookVeto", func(t *testing.T) {
		blockBundle := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			UserPromptHooks: []projectctx.HookEntry{
				{
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"decision":"block","reason":"secrets detected in prompt"}'`},
					},
				},
			},
		}
		if _, err := blockBundle.RunUserPromptSubmitWithContext(ctx, "sess-1", "api_key=123"); err == nil || !strings.Contains(err.Error(), "secrets detected in prompt") {
			t.Fatalf("expected JSON decision:block veto, got %v", err)
		}

		promptBundle := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			UserPromptHooks: []projectctx.HookEntry{
				{
					Hooks: []projectctx.HookCommand{
						{Type: "prompt", Prompt: "Validate user prompt: $ARGUMENTS"},
					},
				},
			},
			PromptEvaluator: func(_ context.Context, _ string) (string, error) {
				return `{"ok":false,"reason":"disallowed topic"}`, nil
			},
		}
		if _, err := promptBundle.RunUserPromptSubmitWithContext(ctx, "sess-1", "bad prompt"); err == nil || !strings.Contains(err.Error(), "disallowed topic") {
			t.Fatalf("expected prompt hook ok:false veto, got %v", err)
		}

		stopBundle := &projectctx.Bundle{
			WorkDir: t.TempDir(),
			UserPromptHooks: []projectctx.HookEntry{
				{
					Hooks: []projectctx.HookCommand{
						{Type: "command", Command: `printf '%s' '{"continue":false,"stopReason":"maintenance window"}'`},
					},
				},
			},
		}
		if _, err := stopBundle.RunUserPromptSubmitWithContext(ctx, "sess-1", "deploy"); err == nil || !strings.Contains(err.Error(), "maintenance window") {
			t.Fatalf("expected continue:false veto, got %v", err)
		}
	})
}
