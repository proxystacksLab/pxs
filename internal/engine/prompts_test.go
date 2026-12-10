package engine_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestStaticSystemPromptCacheThresholdAndCoreDirectives(t *testing.T) {
	// Anthropic & OpenAI prefix caches require >= 1,024 tokens at Breakpoint #1.
	approxTokens := (len(engine.StaticSystemPrompt) + 3) / 4
	if approxTokens < 1024 {
		t.Fatalf("expected StaticSystemPrompt >= 1024 approx tokens for KV cache eligibility, got %d (%d bytes)", approxTokens, len(engine.StaticSystemPrompt))
	}

	required := []string{
		"You are pxs, an autonomous software engineering agent",
		"SearchExtraTools",
		"ExecuteExtraTool",
		"EnterPlanMode",
		"ExitPlanMode",
		"LSP",
		"Diagnostics",
		"Skill",
		"TodoWrite",
		"AskUserQuestion",
		"Prompt Injection Defense",
		"Reversibility & Blast Radius",
		"Git Commit Protocol",
		"--no-verify",
		"<conversation_summary>",
	}
	for _, needle := range required {
		if !strings.Contains(engine.StaticSystemPrompt, needle) {
			t.Errorf("StaticSystemPrompt missing required directive %q", needle)
		}
	}
	if strings.Contains(engine.StaticSystemPrompt, "CLAUDE.md") {
		t.Fatal("StaticSystemPrompt must use open AGENTS.md naming, not CLAUDE.md")
	}
}

func TestBuildProjectPromptWorktreeShellModelAndSkills(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))

	// Simulate a linked git worktree (.git is a file, not a directory).
	if err := os.WriteFile(filepath.Join(workDir, ".git"), []byte("gitdir: /repo/.git/worktrees/wt1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(workDir, ".pxs", "skills", "migrate")
	cmdDir := filepath.Join(workDir, ".pxs", "commands")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: db-migrate\ndescription: Run schema migrations\n---\nBody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cmdDir, "ship.md"), []byte("---\ndescription: Ship release checklist\n---\nShip $ARGUMENTS\n"), 0o644)

	bundle := projectctx.Load(workDir)
	for _, modelID := range []string{"claude-sonnet-4-6", "gpt-5.3-codex", "deepseek-v4", "deepseek-v4.1-flash", "qwen3-coder-plus", "gemini-2.5-pro"} {
		prof := provider.ResolveProfile(modelID, "", nil)
		if strings.TrimSpace(prof.PromptHint) == "" {
			t.Fatalf("expected non-empty PromptHint for model profile %q", modelID)
		}
		got := engine.BuildProjectPrompt(workDir, bundle, prof)
		for _, want := range []string{
			"- Workspace: " + workDir,
			"- Git Worktree: isolated linked worktree",
			"- Shell: ",
			"- Active Model: " + modelID,
			"Model Tooling Guidance:",
			"Available Skills (invoke by name via the Skill tool",
			"db-migrate",
			"Available Custom Commands",
			"ship: Ship release checklist",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("BuildProjectPrompt(%s) missing %q in:\n%s", modelID, want, got)
			}
		}
	}
}

func TestPlanModeAddendumAndSubagentRolePromptsShareStaticPrefix(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	extraDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = "https://stub.proxystacks.local/v1"
	cfg.APIKey = "sk-stub"
	cfg.PermissionMode = config.PermPlanOnly
	cfg.AdditionalDirs = []string{extraDir}
	cfg.Slots.Main = "claude-sonnet-4-6"
	cfg.Slots.Plan = "claude-opus-4-6"
	cfg.Slots.Fast = "claude-haiku-4-5-20251001"

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "Prompt Audit"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()

	var mu sync.Mutex
	var captured []string

	stubRouter := provider.NewRouter(se.Cfg)
	stubRouter.HTTPClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/credits" || req.URL.Path == "/v1/harness/catalog" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		raw, _ := io.ReadAll(req.Body)
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()

		sse := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"m1","model":"claude-opus-4-6","usage":{"input_tokens":100}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")
		hdr := make(http.Header)
		hdr.Set("Content-Type", "text/event-stream")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})
	se.Router = stubRouter

	// 1. In PermPlanOnly, main turn receives PlanModeSystemAddendum and AdditionalDirs.
	if err := se.RunTurn(context.Background(), "Design the refactor", nil, nil); err != nil {
		t.Fatalf("RunTurn in plan mode failed: %v", err)
	}
	mu.Lock()
	planTurnBody := captured[len(captured)-1]
	mu.Unlock()
	var planParsed struct {
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
	}
	if err := json.Unmarshal([]byte(planTurnBody), &planParsed); err != nil || len(planParsed.System) < 2 {
		t.Fatalf("unmarshal Plan mode request JSON failed (blocks=%d): %v", len(planParsed.System), err)
	}
	for _, want := range []string{
		"Active Mode: Plan Mode (Read-Only)",
		"ExitPlanMode",
		"Additional Working Directories:",
		extraDir,
	} {
		if !strings.Contains(planParsed.System[1].Text, want) {
			t.Fatalf("expected %q in Plan mode system[1]:\n%s", want, planParsed.System[1].Text)
		}
	}

	// 2. Built-in Explore, Plan, and Fork subagents receive identical StaticSystemPrompt at system[0]
	//    and specialized subagent role instructions at system[1] (without parent ExitPlanMode addendum).
	agentTool, ok := se.Registry.Lookup("Agent")
	if !ok {
		t.Fatal("Agent tool missing")
	}
	for _, tc := range []struct {
		subType string
		marker  string
	}{
		{"Explore", "Specialized Subagent: Explore"},
		{"Plan", "Specialized Subagent: Plan"},
		{"Fork", "Specialized Subagent: Fork"},
	} {
		rawArgs, _ := json.Marshal(map[string]any{
			"subagent_type": tc.subType,
			"prompt":        "Inspect engine prompts",
		})
		res := agentTool.Execute(context.Background(), tool.CallContext{
			SessionID: se.SessionID(),
			WorkDir:   workDir,
			Tracker:   se.Tracker,
		}, rawArgs)
		if res.IsError {
			t.Fatalf("subagent %s failed: %s", tc.subType, res.Output)
		}

		mu.Lock()
		body := captured[len(captured)-1]
		mu.Unlock()

		var parsed struct {
			System []struct {
				Text string `json:"text"`
			} `json:"system"`
		}
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			t.Fatalf("unmarshal subagent %s request JSON: %v", tc.subType, err)
		}
		if len(parsed.System) < 2 {
			t.Fatalf("expected 2 Anthropic system blocks for %s, got %d", tc.subType, len(parsed.System))
		}
		if parsed.System[0].Text != engine.StaticSystemPrompt {
			t.Fatalf("subagent %s broke Breakpoint #1 StaticSystemPrompt invariance", tc.subType)
		}
		if !strings.Contains(parsed.System[1].Text, tc.marker) {
			t.Fatalf("subagent %s missing role block %q in:\n%s", tc.subType, tc.marker, parsed.System[1].Text)
		}
		if strings.Contains(parsed.System[1].Text, "Active Mode: Plan Mode (Read-Only)") {
			t.Fatalf("subagent %s should not inherit parent interactive ExitPlanMode directive", tc.subType)
		}
	}

	// 3. Leaving Plan mode removes PlanModeSystemAddendum cleanly.
	se.Policy.SetMode(config.PermAutoEdit)
	if err := se.RunTurn(context.Background(), "Implement it", nil, nil); err != nil {
		t.Fatalf("RunTurn in auto-edit mode failed: %v", err)
	}
	mu.Lock()
	editTurnBody := captured[len(captured)-1]
	mu.Unlock()
	if strings.Contains(editTurnBody, "Active Mode: Plan Mode (Read-Only)") {
		t.Fatal("Auto-edit turn should not include PlanModeSystemAddendum")
	}
}
