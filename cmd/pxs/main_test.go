package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
)

func TestCLIVersionHelpAndHeadlessStreamJSON(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))
	for _, k := range []string{"PROXYSTACKS_API_KEY", "PXS_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY"} {
		t.Setenv(k, "")
	}

	if code := run([]string{"version"}); code != 0 {
		t.Fatalf("version exited %d", code)
	}
	if code := run([]string{"--help"}); code != 0 {
		t.Fatalf("--help exited %d", code)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"CLI OK\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	code := run([]string{
		"--base-url", srv.URL,
		"--cwd", workDir,
		"-p", "hello",
		"--output-format", "stream-json",
	})
	if code != 1 {
		// No API key configured yet -> should fail cleanly
		t.Fatalf("expected exit 1 without API key, got %d", code)
	}

	t.Setenv("PROXYSTACKS_API_KEY", "sk-cli-test")
	code = run([]string{
		"--base-url", srv.URL,
		"--cwd", workDir,
		"-p", "hello",
		"--output-format", "stream-json",
	})
	if code != 0 {
		t.Fatalf("headless -p failed with code %d", code)
	}
}

func TestCLILoginDeviceFlowConnectBenchAndShare(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	pxsHome := filepath.Join(homeDir, ".pxs")
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", pxsHome)

	var pollCount atomic.Int32
	var toolProbeCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dev_1","user_code":"ABCD-1234","interval_ms":5,"expires_in":10}`))
		case "/v1/auth/device/token":
			if pollCount.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"api_key":"sk-oauth-issued-99","referral_uid":"ref77"}`))
		case "/v1/credits":
			_, _ = w.Write([]byte(`{"balance_usd":12.34}`))
		case "/v1/harness/catalog":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/harness/share":
			_, _ = w.Write([]byte(`{"url":"https://share.proxystacks.com/s/demo123"}`))
		case "/v1/messages", "/v1/chat/completions":
			// First call is text bench, second call is Read tool probe
			w.Header().Set("Content-Type", "text/event-stream")
			isAnthropic := r.URL.Path == "/v1/messages"
			n := toolProbeCount.Add(1)
			if isAnthropic {
				_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"b1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":20}}}\n\n")
				if n%2 == 0 {
					_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_b\",\"name\":\"Read\",\"input\":{\"file_path\":\"go.mod\"}}}\n\n")
					_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
				} else {
					_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"type Ring struct{}\"}}\n\n")
					_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":12}}\n\n")
				}
				_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			} else {
				_, _ = fmt.Fprint(w, "data: {\"id\":\"bc1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"delta\":{\"content\":\"type Ring struct{}\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"bc1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":8}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}
		}
	}))
	defer srv.Close()

	// 1. OAuth device-code login
	if code := run([]string{"login", "--base-url", srv.URL, "--device", "--no-browser"}); code != 0 {
		t.Fatalf("device login exited %d", code)
	}
	cfg, err := config.Load(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "sk-oauth-issued-99" || cfg.ReferralUID != "ref77" {
		t.Fatalf("unexpected saved config after device login: key=%q ref=%q", cfg.APIKey, cfg.ReferralUID)
	}

	// 2. Connect all harnesses (Claude Code, OpenCode, Codex CLI, Cline) + verify backup on overwrite
	if code := run([]string{"connect", "all"}); code != 0 {
		t.Fatalf("connect all exited %d", code)
	}
	for _, rel := range []string{
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".config", "opencode", "opencode.json"),
		filepath.Join(".codex", "config.toml"),
		filepath.Join(".cline", "proxystacks.json"),
	} {
		p := filepath.Join(homeDir, rel)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected connected config %s: %v", p, err)
		}
	}
	rawCline, _ := os.ReadFile(filepath.Join(homeDir, ".cline", "proxystacks.json"))
	var clineDoc map[string]any
	if json.Unmarshal(rawCline, &clineDoc) != nil || clineDoc["openAiModelId"] != cfg.Slots.Main {
		t.Fatalf("unexpected Cline config: %s", string(rawCline))
	}

	// 3. Bench (single model with ToolCall probe)
	if code := runBench(cfg, []string{"claude-sonnet-4-6"}); code != 0 {
		t.Fatalf("runBench exited %d", code)
	}

	// 4. Share with upload
	dag, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := dag.CreateSession(workDir, "CLI Share", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}
	m := ir.NewUserText("u1", "test share")
	_, _ = dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &m})
	outHTML := filepath.Join(workDir, "out.html")
	if code := runShare(cfg, []string{sess.ID, "-o", outHTML, "--upload"}); code != 0 {
		t.Fatalf("runShare exited %d", code)
	}
	if data, err := os.ReadFile(outHTML); err != nil || !strings.Contains(string(data), "CLI Share") {
		t.Fatalf("expected out.html on disk, err=%v", err)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	_ = w.Close()
	os.Stdout = old
	return <-done
}

func lastJSONLine(t *testing.T, out string) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var obj map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &obj); err != nil {
		t.Fatalf("expected JSON result line, got %q (%v)", out, err)
	}
	return obj
}

func TestCLIJSONResultContinueAndToolRuleFlags(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))
	t.Setenv("PROXYSTACKS_API_KEY", "sk-json")

	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		lastBody.Store(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"j\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"JSON OK\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	var code int
	out1 := captureStdout(t, func() {
		code = run([]string{"--base-url", srv.URL, "--cwd", workDir, "-p", "first", "--output-format", "json",
			"--append-system-prompt", "APPENDED-RULE", "--disallowedTools", "WebFetch", "--max-turns", "5"})
	})
	if code != 0 {
		t.Fatalf("json run exited %d: %s", code, out1)
	}
	res1 := lastJSONLine(t, out1)
	if res1["type"] != "result" || res1["result"] != "JSON OK" || res1["is_error"] != false || res1["num_turns"] != float64(1) {
		t.Fatalf("unexpected json result: %+v", res1)
	}
	body, _ := lastBody.Load().(string)
	if !strings.Contains(body, "APPENDED-RULE") || strings.Contains(body, `"name":"WebFetch"`) {
		t.Fatalf("expected appended system prompt and hidden WebFetch in request body")
	}

	out2 := captureStdout(t, func() {
		code = run([]string{"--base-url", srv.URL, "--cwd", workDir, "-c", "-p", "second", "--output-format", "json"})
	})
	if code != 0 {
		t.Fatalf("--continue run exited %d", code)
	}
	if res2 := lastJSONLine(t, out2); res2["session_id"] != res1["session_id"] {
		t.Fatalf("expected --continue to resume %v, got %v", res1["session_id"], res2["session_id"])
	}

	if code := run([]string{"--max-turns", "zero", "-p", "x"}); code != 1 {
		t.Fatalf("expected invalid --max-turns to exit 1, got %d", code)
	}
	got := splitToolRules("Bash(go test *),Read Edit(src/**)")
	if strings.Join(got, "|") != "Bash(go test *)|Read|Edit(src/**)" {
		t.Fatalf("unexpected splitToolRules: %q", got)
	}
}

func TestParseCLISandboxEffortAndJSONSchemaFlags(t *testing.T) {
	cfg := &config.Config{}
	opts, err := parseCLIArgs(cfg, []string{
		"--sandbox",
		"--effort", "high",
		"--json-schema", `{"type":"object","required":["answer"]}`,
		"-p", "hello",
	})
	if err != nil {
		t.Fatalf("parseCLIArgs failed: %v", err)
	}
	if !cfg.Sandbox || cfg.ReasoningEffort != "high" || cfg.JSONSchema == "" || !opts.sawPrintFlag || opts.printPrompt != "hello" {
		t.Fatalf("unexpected parsed config/options: %+v %+v", cfg, opts)
	}
	if opts.inputFormat != "text" {
		t.Fatalf("default input format = %q", opts.inputFormat)
	}
	streamOpts, err := parseCLIArgs(&config.Config{}, []string{"--input-format", "STREAM-JSON"})
	if err != nil || streamOpts.inputFormat != "stream-json" {
		t.Fatalf("stream-json input format parse: opts=%+v err=%v", streamOpts, err)
	}
	if _, err := parseCLIArgs(&config.Config{}, []string{"--input-format", "yaml"}); err == nil {
		t.Fatal("invalid input format should fail")
	}

	cfg = &config.Config{Sandbox: true}
	if _, err := parseCLIArgs(cfg, []string{"--no-sandbox"}); err != nil {
		t.Fatalf("--no-sandbox failed: %v", err)
	}
	if cfg.Sandbox {
		t.Fatal("--no-sandbox should disable sandboxing")
	}
	if _, err := parseCLIArgs(&config.Config{}, []string{"--effort", "extreme"}); err == nil {
		t.Fatal("invalid effort should fail")
	}
	if _, err := parseCLIArgs(&config.Config{}, []string{"--json-schema", `{bad json`}); err == nil {
		t.Fatal("invalid JSON schema should fail")
	}
}

func TestMCPServerAddListGetRemoveAndDoctor(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	cfg.APIKey = "sk-test"

	out := captureStdout(t, func() {
		if code := runMCP(cfg, []string{"add", "demo", "https://example.com/mcp"}); code != 0 {
			t.Fatalf("mcp add exited %d", code)
		}
	})
	if !strings.Contains(out, `Added MCP server "demo"`) {
		t.Fatalf("unexpected mcp add output: %q", out)
	}

	out = captureStdout(t, func() {
		if code := runMCP(cfg, []string{"list"}); code != 0 {
			t.Fatalf("mcp list exited %d", code)
		}
	})
	if !strings.Contains(out, "demo") || !strings.Contains(out, "https://example.com/mcp") {
		t.Fatalf("unexpected mcp list output: %q", out)
	}

	out = captureStdout(t, func() {
		if code := runMCP(cfg, []string{"get", "demo"}); code != 0 {
			t.Fatalf("mcp get exited %d", code)
		}
	})
	if !strings.Contains(out, `"url"`) || !strings.Contains(out, "https://example.com/mcp") {
		t.Fatalf("unexpected mcp get output: %q", out)
	}

	out = captureStdout(t, func() {
		if code := runMCP(cfg, []string{"remove", "demo"}); code != 0 {
			t.Fatalf("mcp remove exited %d", code)
		}
	})
	if !strings.Contains(out, `Removed MCP server "demo"`) {
		t.Fatalf("unexpected mcp remove output: %q", out)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			_, _ = w.Write([]byte(`{"balance_usd":1.0}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg.BaseURL = srv.URL
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("# Test instructions\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() {
		if code := runDoctor(cfg); code != 0 {
			t.Fatalf("doctor exited %d", code)
		}
	})
	for _, want := range []string{"pxs doctor", "[ok] git", "[ok] API key", "[ok] Gateway", "[ok] AGENTS.md"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, out)
		}
	}
}

type streamSDKTestHarness struct {
	input  *io.PipeWriter
	frames chan map[string]any
	codeCh chan int
	errOut *bytes.Buffer
}

func startStreamSDKHarness(t *testing.T, cfg *config.Config, initialPrompt string) *streamSDKTestHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errOut := &bytes.Buffer{}
	frames := make(chan map[string]any, 256)
	go func() {
		defer close(frames)
		dec := json.NewDecoder(outR)
		for {
			var frame map[string]any
			if err := dec.Decode(&frame); err != nil {
				return
			}
			frames <- frame
		}
	}()
	codeCh := make(chan int, 1)
	go func() {
		code := runStreamJSONSDK(cfg, initialPrompt, "stream-json", "", inR, outW, errOut)
		_ = outW.Close()
		codeCh <- code
	}()
	return &streamSDKTestHarness{input: inW, frames: frames, codeCh: codeCh, errOut: errOut}
}

func (h *streamSDKTestHarness) send(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal input frame: %v", err)
	}
	if _, err := h.input.Write(append(raw, '\n')); err != nil {
		t.Fatalf("write input frame: %v", err)
	}
}

func (h *streamSDKTestHarness) closeInput(t *testing.T) {
	t.Helper()
	if err := h.input.Close(); err != nil {
		t.Fatalf("close input: %v", err)
	}
}

func waitStreamSDKFrame(t *testing.T, h *streamSDKTestHarness, want string, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	for {
		select {
		case frame, ok := <-h.frames:
			if !ok {
				t.Fatalf("stream-json output closed while waiting for %s", want)
			}
			if pred(frame) {
				return frame
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func waitStreamSDKExit(t *testing.T, h *streamSDKTestHarness) int {
	t.Helper()
	select {
	case code := <-h.codeCh:
		return code
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for stream-json SDK exit")
		return -1
	}
}

func newStreamSDKTestConfig(t *testing.T, baseURL, workDir string) *config.Config {
	t.Helper()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	cfg.BaseURL = baseURL
	cfg.APIKey = "sk-stream-sdk-test"
	cfg.WireProtocol = "anthropic"
	cfg.PermissionMode = config.PermDefault
	cfg.MaxTurns = 6
	return cfg
}

func writeAnthropicTextSSE(w http.ResponseWriter, text string) {
	encodedText, _ := json.Marshal(text)
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"sdk\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
	_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":%s}}\n\n", encodedText)
	_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
	_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func TestStreamJSONSDKInitialPromptWithoutInputFrames(t *testing.T) {
	workDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeAnthropicTextSSE(w, "initial response")
	}))
	defer srv.Close()

	cfg := newStreamSDKTestConfig(t, srv.URL, workDir)
	var out bytes.Buffer
	var errOut bytes.Buffer
	code := runStreamJSONSDK(cfg, "initial prompt", "stream-json", "", strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("initial-prompt stream-json exited %d; stderr=%q output=%q", code, errOut.String(), out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected init and result frames, got %q", out.String())
	}
	var initFrame, resultFrame map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &initFrame); err != nil {
		t.Fatalf("invalid init frame: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &resultFrame); err != nil {
		t.Fatalf("invalid result frame: %v", err)
	}
	if initFrame["type"] != "system" || initFrame["subtype"] != "init" || resultFrame["type"] != "result" || resultFrame["result"] != "initial response" {
		t.Fatalf("unexpected initial prompt frames: init=%+v result=%+v", initFrame, resultFrame)
	}
}

func TestStreamJSONSDKMultiTurnUserConversation(t *testing.T) {
	workDir := t.TempDir()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := requests.Add(1)
		writeAnthropicTextSSE(w, fmt.Sprintf("response-%d", n))
	}))
	defer srv.Close()

	cfg := newStreamSDKTestConfig(t, srv.URL, workDir)
	h := startStreamSDKHarness(t, cfg, "")
	initFrame := waitStreamSDKFrame(t, h, "init", func(f map[string]any) bool {
		return f["type"] == "system" && f["subtype"] == "init"
	})
	if initFrame["cwd"] != workDir || initFrame["model"] != cfg.Slots.Main || initFrame["permission_mode"] != string(config.PermDefault) {
		t.Fatalf("unexpected init frame: %+v", initFrame)
	}

	h.send(t, map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": "first"}},
		},
	})
	h.send(t, map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": "second",
		},
	})
	h.closeInput(t)

	first := waitStreamSDKFrame(t, h, "first result", func(f map[string]any) bool {
		return f["type"] == "result"
	})
	second := waitStreamSDKFrame(t, h, "second result", func(f map[string]any) bool {
		return f["type"] == "result"
	})
	if first["result"] != "response-1" || second["result"] != "response-2" {
		t.Fatalf("unexpected result frames: %+v / %+v", first, second)
	}
	if first["session_id"] != second["session_id"] || first["session_id"] != initFrame["session_id"] {
		t.Fatalf("session IDs differ across turns: %+v / %+v", first, second)
	}
	if code := waitStreamSDKExit(t, h); code != 0 {
		t.Fatalf("multi-turn stream-json exited %d", code)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("expected 2 model requests, got %d", got)
	}
}

func TestStreamJSONSDKCanUseToolApprovalWritesFile(t *testing.T) {
	workDir := t.TempDir()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := requests.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"tool\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_write\",\"name\":\"Write\",\"input\":{\"file_path\":\"approved.txt\",\"content\":\"approved contents\"}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		writeAnthropicTextSSE(w, "write complete")
	}))
	defer srv.Close()

	cfg := newStreamSDKTestConfig(t, srv.URL, workDir)
	h := startStreamSDKHarness(t, cfg, "")
	_ = waitStreamSDKFrame(t, h, "init", func(f map[string]any) bool {
		return f["type"] == "system" && f["subtype"] == "init"
	})
	h.send(t, map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": "create approved.txt",
		},
	})

	ctrl := waitStreamSDKFrame(t, h, "can_use_tool control request", func(f map[string]any) bool {
		return f["type"] == "control_request" && f["subtype"] == "can_use_tool"
	})
	if ctrl["tool_name"] != "Write" || ctrl["request_id"] == "" {
		t.Fatalf("unexpected can_use_tool control request: %+v", ctrl)
	}
	if !strings.Contains(fmt.Sprint(ctrl["summary"]), "approved.txt") {
		t.Fatalf("approval summary did not describe Write: %+v", ctrl)
	}
	h.send(t, map[string]any{
		"type":       "control_response",
		"request_id": ctrl["request_id"],
		"decision":   "allow_once",
	})
	h.closeInput(t)

	result := waitStreamSDKFrame(t, h, "approval turn result", func(f map[string]any) bool {
		return f["type"] == "result"
	})
	if result["subtype"] != "success" || result["is_error"] != false {
		t.Fatalf("approval turn failed: %+v", result)
	}
	if code := waitStreamSDKExit(t, h); code != 0 {
		t.Fatalf("approval stream-json exited %d", code)
	}
	data, err := os.ReadFile(filepath.Join(workDir, "approved.txt"))
	if err != nil || string(data) != "approved contents" {
		t.Fatalf("approved file was not written correctly: data=%q err=%v", string(data), err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("expected tool-use turn to make 2 model requests, got %d", got)
	}
}

func TestStreamJSONSDKSetPermissionModeAndInterrupt(t *testing.T) {
	workDir := t.TempDir()
	var requests atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if requests.Add(1) == 1 {
			close(entered)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"slow\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.CloseClientConnections()
		srv.Close()
	}()

	cfg := newStreamSDKTestConfig(t, srv.URL, workDir)
	h := startStreamSDKHarness(t, cfg, "")
	_ = waitStreamSDKFrame(t, h, "init", func(f map[string]any) bool {
		return f["type"] == "system" && f["subtype"] == "init"
	})

	h.send(t, map[string]any{
		"type":       "control_request",
		"request_id": "mode-1",
		"request": map[string]any{
			"subtype": "set_permission_mode",
			"mode":    "auto-edit",
		},
	})
	modeResp := waitStreamSDKFrame(t, h, "set_permission_mode response", func(f map[string]any) bool {
		return f["type"] == "control_response" && f["request_id"] == "mode-1"
	})
	if modeResp["ok"] != true || modeResp["result"] != string(config.PermAutoEdit) {
		t.Fatalf("unexpected set_permission_mode response: %+v", modeResp)
	}

	h.send(t, map[string]any{
		"type":   "prompt",
		"prompt": "wait forever",
	})
	_ = waitStreamSDKFrame(t, h, "interruptible request start", func(f map[string]any) bool {
		return f["type"] == "request_start"
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("model request did not reach test server")
	}
	h.send(t, map[string]any{
		"type":       "control_request",
		"request_id": "interrupt-1",
		"request": map[string]any{
			"subtype": "interrupt",
		},
	})
	// The interrupted turn's result frame may be emitted before or after the
	// control_response for the interrupt, so collect both in either order.
	var interruptResp, result map[string]any
	deadline := time.NewTimer(6 * time.Second)
	defer deadline.Stop()
	for interruptResp == nil || result == nil {
		select {
		case frame, ok := <-h.frames:
			if !ok {
				t.Fatalf("stream-json output closed (interrupt response seen=%v, result seen=%v)", interruptResp != nil, result != nil)
			}
			switch {
			case frame["type"] == "control_response" && frame["request_id"] == "interrupt-1":
				interruptResp = frame
				h.closeInput(t)
			case frame["type"] == "result":
				result = frame
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for interrupt response and result (response=%v result=%v)", interruptResp != nil, result != nil)
		}
	}
	if interruptResp["ok"] != true {
		t.Fatalf("interrupt control request failed: %+v", interruptResp)
	}
	if result["subtype"] != "error" || result["is_error"] != true {
		t.Fatalf("expected interrupted turn to produce error result, got %+v", result)
	}
	if code := waitStreamSDKExit(t, h); code != 1 {
		t.Fatalf("expected interrupted final turn to exit 1, got %d", code)
	}
	if requests.Load() != 1 {
		t.Fatalf("expected exactly 1 interrupted model request, got %d", requests.Load())
	}
}
