package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/proxystacksLab/pxs/internal/compact"
	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/pkg/shell"
	"github.com/proxystacksLab/pxs/internal/tool"
)

func TestSessionEngineEndToEndToolLoopUndoAndCompaction(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()

	// Seed workspace file + AGENTS.md
	appPath := filepath.Join(workDir, "app.go")
	_ = os.WriteFile(appPath, []byte("package app\n\nconst Greeting = \"hello\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("Always keep code idiomatic Go.\n"), 0o644)

	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			_, _ = w.Write([]byte(`{"balance_usd": 42.00}`))
			return
		}
		if r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		step := reqNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			// Turn 1: Assistant calls Read("app.go")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":200,\"cache_read_input_tokens\":600}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_read\",\"name\":\"Read\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\\\"app.go\\\"}\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":25}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

		case 2:
			// Turn 2: Assistant calls Edit("app.go")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":120,\"cache_read_input_tokens\":800}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_edit\",\"name\":\"Edit\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\\\"app.go\\\",\\\"old_string\\\":\\\"const Greeting = \\\\\\\"hello\\\\\\\"\\\",\\\"new_string\\\":\\\"const Greeting = \\\\\\\"proxystacks\\\\\\\"\\\"}\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":35}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

		default:
			// Turn 3: Assistant concludes
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m3\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":80,\"cache_read_input_tokens\":950}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Updated Greeting constant to proxystacks.\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":18}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
	}))
	defer srv.Close()

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-pxs-e2e"
	cfg.PermissionMode = config.PermAutoEdit

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "E2E Test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(se.Compat.Instructions, "idiomatic Go") {
		t.Fatalf("expected AGENTS.md to be loaded into Compat.Instructions, got %q", se.Compat.Instructions)
	}

	var finalText strings.Builder
	err = se.RunTurn(context.Background(), "Change Greeting to proxystacks", func(ev ir.EngineEvent) {
		if ev.Type == ir.EventTextDelta {
			finalText.WriteString(ev.Delta)
		}
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	updatedBytes, _ := os.ReadFile(appPath)
	if !strings.Contains(string(updatedBytes), `"proxystacks"`) {
		t.Fatalf("expected app.go to be updated on disk, got: %s", string(updatedBytes))
	}

	usage, cost := se.Totals()
	if usage.CacheReadInputTokens != 2350 || cost.TotalSavedUSD() <= 0 {
		t.Fatalf("unexpected cumulative usage/cost: %+v / %+v", usage, cost)
	}

	// Stage 1 Compactor Result Budget test (>30KB tool output offloaded to blob)
	bigPayload := strings.Repeat("line of verbose build log\n", 2000) // ~52KB
	msgs := []ir.Message{{
		ID:      "big",
		Role:    ir.RoleUser,
		Content: []ir.ContentBlock{ir.ToolResult("tu_1", bigPayload, false)},
	}}
	budgeted := se.Compactor.ApplyResultBudget(msgs)
	if len(budgeted[0].Content[0].ResultText()) >= compact.MaxSingleToolResultBytes {
		t.Fatal("expected >30KB tool output to be offloaded and trimmed by ApplyResultBudget")
	}
}

func TestThinkingBudgetUserPromptSubmitVetoAndForkContextReuse(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	// Install a UserPromptSubmit hook that vetoes prompts containing "FORBIDDEN"
	_ = os.MkdirAll(filepath.Join(workDir, ".pxs"), 0o755)
	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{
		"hooks": {
			"UserPromptSubmit": [{
				"hooks": [{"type": "command", "command": "grep -q FORBIDDEN && echo 'policy vetoed prompt' >&2 && exit 2 || exit 0"}]
			}]
		}
	}`), 0o644)

	var lastReqBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		lastReqBody = string(raw)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_ok\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":50}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Fork answer\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "Fork & Hook Test"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()

	// 1. UserPromptSubmit veto
	if err := se.RunTurn(context.Background(), "This is FORBIDDEN input", nil, nil); err == nil || !strings.Contains(err.Error(), "policy vetoed prompt") {
		t.Fatalf("expected UserPromptSubmit hook veto error, got %v", err)
	}

	// 2. Normal turn passes and sends Anthropic thinking budget
	if err := se.RunTurn(context.Background(), "Remember secret code PXS-777", nil, nil); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if !strings.Contains(lastReqBody, `"thinking":{"type":"enabled","budget_tokens":4096}`) {
		t.Fatalf("expected Anthropic thinking budget on main slot request, got:\n%s", lastReqBody)
	}

	// 3. Fork subagent inherits parent conversation history (including PXS-777) while keeping valid alternation
	lastReqBody = ""
	agentTool, ok := se.Registry.Lookup("Agent")
	if !ok {
		t.Fatal("Agent tool not registered")
	}
	argJSON, _ := json.Marshal(map[string]any{
		"subagent_type": "Fork",
		"description":   "Recall token",
		"prompt":        "What secret code was mentioned earlier?",
	})
	res := agentTool.Execute(context.Background(), tool.CallContext{
		SessionID: se.SessionID(),
		WorkDir:   workDir,
		Tracker:   se.Tracker,
	}, argJSON)
	if res.IsError || res.Output != "Fork answer" {
		t.Fatalf("Fork AgentTool failed: %+v", res)
	}
	if !strings.Contains(lastReqBody, "PXS-777") || !strings.Contains(lastReqBody, "[Fork Subtask]") {
		t.Fatalf("expected Fork subagent payload to include parent history and [Fork Subtask], got:\n%s", lastReqBody)
	}
}

func TestCustomAgentsSessionStartMemoryAndCLIOverrides(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	_ = os.MkdirAll(filepath.Join(workDir, ".pxs", "agents"), 0o755)
	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "agents", "reviewer.md"),
		[]byte("---\nname: code-reviewer\ndescription: Reviews diffs\ntools: Read\nmodel: haiku\n---\nYou are a strict reviewer.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{
		"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "echo SESSION-CTX-ABC"}]}]}
	}`), 0o644)

	var mu sync.Mutex
	var mainBodies, fastBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			mainBodies = append(mainBodies, string(raw))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Main answer\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			fastBodies = append(fastBodies, string(raw))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"f\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"delta\":{\"content\":\"Reviewer verdict: LGTM\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"f\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.AppendSystemPrompt = "APPEND-RULE-XYZ"
	cfg.DisallowedTools = []string{"WebFetch"}

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "Capabilities"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()

	if err := se.RunTurn(context.Background(), "hello", nil, nil); err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if err := se.RunTurn(context.Background(), "again", nil, nil); err != nil {
		t.Fatalf("second RunTurn failed: %v", err)
	}
	mu.Lock()
	lastMain := mainBodies[len(mainBodies)-1]
	mu.Unlock()
	if strings.Count(lastMain, "SESSION-CTX-ABC") != 1 {
		t.Fatalf("expected SessionStart context injected exactly once (first turn only), got %d", strings.Count(lastMain, "SESSION-CTX-ABC"))
	}
	for _, want := range []string{"APPEND-RULE-XYZ", `"name":"MultiEdit"`, `"name":"NotebookEdit"`, `"name":"BashOutput"`, `"name":"KillShell"`, `"name":"ExitPlanMode"`, "code-reviewer"} {
		if !strings.Contains(lastMain, want) {
			t.Fatalf("expected %q in main request body", want)
		}
	}
	if strings.Contains(lastMain, `"name":"WebFetch"`) {
		t.Fatal("--disallowedTools WebFetch should hide the tool from the model")
	}
	if _, ok := se.Registry.Lookup("WebFetch"); ok {
		t.Fatal("disallowed tool must not resolve")
	}

	agentTool, ok := se.Registry.Lookup("Agent")
	if !ok {
		t.Fatal("Agent tool not registered")
	}
	res := agentTool.Execute(context.Background(), tool.CallContext{SessionID: se.SessionID(), WorkDir: workDir, Tracker: se.Tracker},
		json.RawMessage(`{"subagent_type":"code-reviewer","prompt":"Review the latest diff"}`))
	if res.IsError || res.Output != "Reviewer verdict: LGTM" {
		t.Fatalf("custom agent failed: %+v", res)
	}
	mu.Lock()
	fastBody := fastBodies[len(fastBodies)-1]
	mu.Unlock()
	for _, want := range []string{"Specialized Subagent: code-reviewer", "You are a strict reviewer.", `"model":"deepseek-v4.1-flash"`, `"name":"Read"`} {
		if !strings.Contains(fastBody, want) {
			t.Fatalf("expected %q in custom agent request", want)
		}
	}
	if strings.Contains(fastBody, `"name":"Bash"`) {
		t.Fatal("custom agent restricted to Read must not receive Bash")
	}

	path, err := se.AddMemory("Always run make lint before committing")
	if err != nil || path != filepath.Join(workDir, "AGENTS.md") {
		t.Fatalf("AddMemory failed: path=%q err=%v", path, err)
	}
	if !strings.Contains(se.Compat.Instructions, "Always run make lint before committing") {
		t.Fatal("expected memory note to be reloaded into project instructions")
	}
	found := false
	for _, f := range se.MemoryFiles() {
		if f == path {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s in MemoryFiles(): %v", path, se.MemoryFiles())
	}
}

func TestPersistentCheckpointsClipboardImageBoundaryAndBackgroundSubagent(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	targetFile := filepath.Join(workDir, "note.txt")
	_ = os.WriteFile(targetFile, []byte("v0\n"), 0o644)

	// Sensitive file in DataDir MUST NOT be readable via @mention, whereas DataDir/clipboard/*.png MUST attach BlockImage.
	_ = os.WriteFile(filepath.Join(dataDir, "credentials.json"), []byte(`{"api_key":"TOP-SECRET-KEY-999"}`), 0o600)
	clipDir := filepath.Join(dataDir, "clipboard")
	_ = os.MkdirAll(clipDir, 0o755)
	pngPath := filepath.Join(clipDir, "paste-1.png")
	minimalPNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x04}
	_ = os.WriteFile(pngPath, minimalPNG, 0o600)

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":20}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "Checkpoint & Boundary"})
	if err != nil {
		t.Fatal(err)
	}
	sid := se.SessionID()

	se.SetSandbox(true)
	if !se.Cfg.Sandbox {
		t.Fatal("expected SetSandbox(true) to enable sandbox")
	}
	se.SetSandbox(false)

	se.RecordLocalCommand("echo local-hi", "local-hi", 0)

	prompt1 := fmt.Sprintf("Inspect @%s and @%s", pngPath, filepath.Join(dataDir, "credentials.json"))
	if err := se.RunTurn(context.Background(), prompt1, nil, nil); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}

	mu.Lock()
	turn1Body := bodies[len(bodies)-1]
	mu.Unlock()
	if strings.Contains(turn1Body, "TOP-SECRET-KEY-999") {
		t.Fatal("security breach: @mention leaked credentials.json from DataDir!")
	}
	if !strings.Contains(turn1Body, `"type":"image"`) || !strings.Contains(turn1Body, `"media_type":"image/png"`) {
		t.Fatalf("expected clipboard PNG to attach as image block, got:\n%s", turn1Body)
	}
	if !strings.Contains(turn1Body, `local-command cmd=\"echo local-hi\"`) {
		t.Fatalf("expected RecordLocalCommand output in turn context, got:\n%s", turn1Body)
	}

	// Mutate workspace file before turn 2, then run turn 2 so checkpoint #1 captures v1 while checkpoint #0 captured v0.
	_ = os.WriteFile(targetFile, []byte("v1\n"), 0o644)
	if err := se.RunTurn(context.Background(), "second turn", nil, nil); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	_ = os.WriteFile(targetFile, []byte("v2\n"), 0o644)

	stats := se.ContextBreakdown()
	if stats.SystemTokens <= 0 || stats.ToolsTokens <= 0 || stats.MessageTokens <= 0 || stats.UsedTokens <= 0 {
		t.Fatalf("unexpected ContextBreakdown: %+v", stats)
	}

	// Background subagent + resume test
	agentTool, _ := se.Registry.Lookup("Agent")
	bgRes := agentTool.Execute(context.Background(), tool.CallContext{
		SessionID: sid,
		WorkDir:   workDir,
		Tracker:   se.Tracker,
	}, json.RawMessage(`{"subagent_type":"Explore","prompt":"Find files","run_in_background":true}`))
	if bgRes.IsError {
		t.Fatalf("background agent launch failed: %+v", bgRes)
	}
	var bgMeta struct {
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal([]byte(bgRes.Output), &bgMeta); err != nil || bgMeta.AgentID == "" {
		t.Fatalf("expected agent_id JSON from background agent, got %q", bgRes.Output)
	}
	_ = se.Close()

	// Re-open engine via ResumeSessionID and verify checkpoints survived restart and can rewind to checkpoint #0 (v0)!
	resumedEngine, err := engine.NewSessionEngine(cfg, engine.Options{ResumeSessionID: sid})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	defer resumedEngine.Close()

	cps := resumedEngine.ListCheckpoints()
	if len(cps) != 2 {
		t.Fatalf("expected 2 persisted checkpoints after resume, got %d (%+v)", len(cps), cps)
	}
	msg, err := resumedEngine.RewindToCheckpoint(context.Background(), 0)
	if err != nil || !strings.Contains(msg, "checkpoint 0") {
		t.Fatalf("RewindToCheckpoint(0) failed: msg=%q err=%v", msg, err)
	}
	restored, _ := os.ReadFile(targetFile)
	if string(restored) != "v0\n" {
		t.Fatalf("expected workspace file restored to v0, got %q", string(restored))
	}
}

type engineBodyCapture struct {
	mu   sync.Mutex
	body string
}

func (c *engineBodyCapture) set(body string) {
	c.mu.Lock()
	c.body = body
	c.mu.Unlock()
}

func (c *engineBodyCapture) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body
}

func newSimpleAnthropicServer(capture *engineBodyCapture) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		capture.set(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_simple\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
}

func hookWriteCommand(kind string) string {
	switch kind {
	case "powershell":
		return "[System.IO.File]::AppendAllText('hooks.log','session-end`n')"
	case "cmd":
		return "echo session-end>>hooks.log"
	default:
		return "printf 'session-end\\n' >> hooks.log"
	}
}

func TestSettingsApplicationOutputStyleAndSessionEnd(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	extraDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))
	t.Setenv("PXS_TEST_PREEXISTING_SETTINGS_ENV", "process-value")
	defer os.Unsetenv("PXS_TEST_SETTINGS_ENV_CORE")

	if err := os.MkdirAll(filepath.Join(workDir, ".pxs", "output-styles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "output-styles", "review.md"), []byte("---\nname: review\ndescription: Review style\n---\nPROJECT-STYLE-PROMPT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, shellKind := shell.Resolve()
	settings := `{
		"model":"settings-model",
		"outputStyle":"review",
		"env":{"PXS_TEST_SETTINGS_ENV_CORE":"settings-value","PXS_TEST_PREEXISTING_SETTINGS_ENV":"settings-should-not-win"},
		"permissions":{"defaultMode":"auto-edit","additionalDirectories":[` + strconv.Quote(extraDir) + `]},
		"hooks":{"SessionEnd":[{"matcher":"exit","hooks":[{"type":"command","command":` + strconv.Quote(hookWriteCommand(shellKind)) + `}]}]}
	}`
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	capture := &engineBodyCapture{}
	srv := newSimpleAnthropicServer(capture)
	defer srv.Close()

	newConfig := func() *config.Config {
		cfg, err := config.Default(workDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = dataDir
		cfg.BaseURL = srv.URL
		cfg.APIKey = "sk-test"
		return cfg
	}

	unstarted, err := engine.NewSessionEngine(newConfig(), engine.Options{Title: "unstarted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := unstarted.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "hooks.log")); !os.IsNotExist(err) {
		t.Fatalf("SessionEnd hook must not fire for an unstarted session, stat err=%v", err)
	}

	cliOverrideCfg := newConfig()
	cliOverrideCfg.Slots.Main = "cli-selected-model"
	cliOverrideCfg.PermissionMode = config.PermPlanOnly
	cliOverrideEngine, err := engine.NewSessionEngine(cliOverrideCfg, engine.Options{Title: "cli overrides"})
	if err != nil {
		t.Fatal(err)
	}
	if cliOverrideCfg.Slots.Main != "cli-selected-model" {
		t.Fatalf("settings model overrode an explicit main model: %q", cliOverrideCfg.Slots.Main)
	}
	if cliOverrideCfg.PermissionMode != config.PermPlanOnly {
		t.Fatalf("settings defaultMode overrode an explicit permission mode: %q", cliOverrideCfg.PermissionMode)
	}
	if err := cliOverrideEngine.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := newConfig()
	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "settings"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PermissionMode != config.PermAutoEdit {
		t.Fatalf("expected settings defaultMode auto-edit, got %q", cfg.PermissionMode)
	}
	if cfg.Slots.Main != "settings-model" {
		t.Fatalf("expected settings model to fill preset-default main slot, got %q", cfg.Slots.Main)
	}
	if cfg.OutputStyle != "review" || cfg.Env["PXS_TEST_SETTINGS_ENV_CORE"] != "settings-value" {
		t.Fatalf("settings scalar/env values not stored in config: output=%q env=%v", cfg.OutputStyle, cfg.Env)
	}
	if got := os.Getenv("PXS_TEST_SETTINGS_ENV_CORE"); got != "settings-value" {
		t.Fatalf("settings env was not applied to process env, got %q", got)
	}
	if got := os.Getenv("PXS_TEST_PREEXISTING_SETTINGS_ENV"); got != "process-value" {
		t.Fatalf("settings env overwrote an existing process env key: %q", got)
	}
	if len(cfg.AdditionalDirs) != 1 || cfg.AdditionalDirs[0] != extraDir {
		t.Fatalf("unexpected additional dirs: %v", cfg.AdditionalDirs)
	}

	if err := se.RunTurn(context.Background(), "hello", nil, nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	body := capture.get()
	if !strings.Contains(body, "PROJECT-STYLE-PROMPT") || !strings.Contains(body, "Output Style: review") {
		t.Fatalf("expected selected output style prompt in request body:\n%s", body)
	}
	if !strings.Contains(body, `"model":"settings-model"`) {
		t.Fatalf("expected request to use settings model, got:\n%s", body)
	}

	se.Cfg.OutputStyle = "missing-style"
	if err := se.RunTurn(context.Background(), "unknown style", nil, nil); err != nil {
		t.Fatalf("RunTurn with unknown output style: %v", err)
	}
	if body := capture.get(); strings.Contains(body, "Output Style:") {
		t.Fatalf("unknown output style should be ignored, got:\n%s", body)
	}

	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "output-styles", "runtime.md"), []byte("---\nname: runtime\ndescription: Runtime style\n---\nRUNTIME-STYLE-PROMPT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	se.Cfg.OutputStyle = "runtime"
	if err := se.RunTurn(context.Background(), "runtime style", nil, nil); err != nil {
		t.Fatalf("RunTurn with runtime output style: %v", err)
	}
	if body := capture.get(); !strings.Contains(body, "RUNTIME-STYLE-PROMPT") {
		t.Fatalf("output style was not re-read on a later turn, got:\n%s", body)
	}

	if err := se.Close(); err != nil {
		t.Fatal(err)
	}
	if err := se.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(workDir, "hooks.log"))
	if err != nil {
		t.Fatalf("expected SessionEnd hook output: %v", err)
	}
	if count := strings.Count(string(raw), "session-end"); count != 1 {
		t.Fatalf("expected SessionEnd hook to fire exactly once, got %d copies in %q", count, raw)
	}
}

func TestAddWorkDirAndSessionIDOverride(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	extraDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))

	capture := &engineBodyCapture{}
	srv := newSimpleAnthropicServer(capture)
	defer srv.Close()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.PermissionMode = config.PermAutoEdit

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "workdirs"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()
	if err := se.AddWorkDir(filepath.Join(workDir, "does-not-exist")); err == nil {
		t.Fatal("expected AddWorkDir to reject a missing directory")
	}
	if err := se.AddWorkDir(extraDir); err != nil {
		t.Fatalf("AddWorkDir: %v", err)
	}
	if len(cfg.AdditionalDirs) != 1 || cfg.AdditionalDirs[0] != extraDir {
		t.Fatalf("AddWorkDir did not update cfg.AdditionalDirs: %v", cfg.AdditionalDirs)
	}
	if res := se.Policy.CheckFileWrite(filepath.Join(extraDir, "new.txt")); res.Decision != permission.DecisionAllow {
		t.Fatalf("expected additional dir writes to be inside workspace in auto-edit, got %+v", res)
	}

	overrideCfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	overrideDataDir := t.TempDir()
	overrideCfg.DataDir = overrideDataDir
	overrideCfg.BaseURL = srv.URL
	overrideCfg.APIKey = "sk-test"
	overrideCfg.SessionIDOverride = "123e4567-e89b-42d3-a456-426614174000"
	overrideEngine, err := engine.NewSessionEngine(overrideCfg, engine.Options{Title: "override"})
	if err != nil {
		t.Fatalf("valid session override failed: %v", err)
	}
	if overrideEngine.SessionID() != overrideCfg.SessionIDOverride {
		t.Fatalf("expected override session ID %q, got %q", overrideCfg.SessionIDOverride, overrideEngine.SessionID())
	}
	_ = overrideEngine.Close()

	duplicateCfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	duplicateCfg.DataDir = overrideDataDir
	duplicateCfg.BaseURL = srv.URL
	duplicateCfg.APIKey = "sk-test"
	duplicateCfg.SessionIDOverride = overrideCfg.SessionIDOverride
	if _, err := engine.NewSessionEngine(duplicateCfg, engine.Options{}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate session override to fail, got %v", err)
	}

	badCfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	badCfg.DataDir = t.TempDir()
	badCfg.BaseURL = srv.URL
	badCfg.APIKey = "sk-test"
	badCfg.SessionIDOverride = "not-a-uuid"
	if _, err := engine.NewSessionEngine(badCfg, engine.Options{}); err == nil || !strings.Contains(err.Error(), "UUID") {
		t.Fatalf("expected malformed session override to fail, got %v", err)
	}
}
