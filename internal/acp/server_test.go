package acp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/acp"
	"github.com/proxystacksLab/pxs/internal/config"
)

type acpHarness struct {
	t          *testing.T
	inW        *io.PipeWriter
	serveDone  chan error
	cancel     context.CancelFunc
	writeMu    sync.Mutex
	closeOnce  sync.Once
	responses  chan map[string]any
	requestLog chan map[string]any
	updates    chan map[string]any
}

func newACPHarness(t *testing.T, cfg *config.Config, onClientRequest func(map[string]any) (any, bool)) *acpHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	server := acp.NewServer(cfg, inR, outW)
	ctx, cancel := context.WithCancel(context.Background())
	h := &acpHarness{
		t:          t,
		inW:        inW,
		serveDone:  make(chan error, 1),
		cancel:     cancel,
		responses:  make(chan map[string]any, 64),
		requestLog: make(chan map[string]any, 32),
		updates:    make(chan map[string]any, 128),
	}

	go func() {
		h.serveDone <- server.Serve(ctx)
		_ = outW.Close()
	}()

	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var obj map[string]any
			if json.Unmarshal(sc.Bytes(), &obj) != nil {
				continue
			}
			if method, _ := obj["method"].(string); method != "" {
				if method == "session/update" {
					h.updates <- obj
					continue
				}
				h.requestLog <- obj
				result, handled := onClientRequest(obj)
				if !handled {
					result = map[string]any{}
				}
				h.writeFrame(map[string]any{
					"jsonrpc": "2.0",
					"id":      obj["id"],
					"result":  result,
				})
				continue
			}
			if _, hasID := obj["id"]; hasID {
				h.responses <- obj
			}
		}
	}()

	t.Cleanup(func() { h.close() })
	return h
}

func (h *acpHarness) writeFrame(frame map[string]any) {
	raw, err := json.Marshal(frame)
	if err != nil {
		h.t.Errorf("marshal ACP test frame: %v", err)
		return
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, _ = io.WriteString(h.inW, string(raw)+"\n")
}

func (h *acpHarness) request(id int, method string, params any) {
	frame := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		frame["params"] = params
	}
	h.writeFrame(frame)
}

func (h *acpHarness) readResponse(id int) map[string]any {
	h.t.Helper()
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	for {
		select {
		case obj, ok := <-h.responses:
			if !ok {
				h.t.Fatalf("ACP response channel closed while waiting for id %d", id)
			}
			if fmt.Sprint(obj["id"]) == fmt.Sprint(id) {
				return obj
			}
			h.t.Fatalf("received unexpected ACP response while waiting for id %d: %+v", id, obj)
		case <-timer.C:
			h.t.Fatalf("timed out waiting for ACP response id %d", id)
		}
	}
}

func (h *acpHarness) drainUpdates() []map[string]any {
	var out []map[string]any
	for {
		select {
		case obj := <-h.updates:
			out = append(out, obj)
		default:
			return out
		}
	}
}

func sessionUpdateObject(obj map[string]any) map[string]any {
	params, _ := obj["params"].(map[string]any)
	update, _ := params["update"].(map[string]any)
	return update
}

func (h *acpHarness) waitForSessionUpdate(kind string, match func(map[string]any) bool) map[string]any {
	h.t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for {
		select {
		case obj := <-h.updates:
			update := sessionUpdateObject(obj)
			if update["sessionUpdate"] != kind {
				continue
			}
			if match == nil || match(update) {
				return update
			}
		case <-timer.C:
			h.t.Fatalf("timed out waiting for session update %q", kind)
		}
	}
}

func findSessionUpdate(updates []map[string]any, kind string, match func(map[string]any) bool) map[string]any {
	for _, obj := range updates {
		update := sessionUpdateObject(obj)
		if update["sessionUpdate"] != kind {
			continue
		}
		if match == nil || match(update) {
			return update
		}
	}
	return nil
}

func (h *acpHarness) close() {
	h.closeOnce.Do(func() {
		_ = h.inW.Close()
		select {
		case <-h.serveDone:
		case <-time.After(3 * time.Second):
			h.cancel()
			<-h.serveDone
		}
		h.cancel()
	})
}

func emitACPTextResponse(w http.ResponseWriter, text string) {
	fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
	fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	textJSON, _ := json.Marshal(text)
	fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", textJSON)
	fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
	fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func emitACPToolUseResponse(w http.ResponseWriter, toolID, toolName, input string) {
	fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
	fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q}}\n\n", toolID, toolName)
	inputJSON, _ := json.Marshal(input)
	fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", inputJSON)
	fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":4}}\n\n")
	fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func newACPTestConfig(t *testing.T, gatewayURL string) (*config.Config, string) {
	t.Helper()
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	cfg.BaseURL = gatewayURL
	cfg.APIKey = "sk-acp"
	return cfg, workDir
}

func TestACPServerInitializeSessionAndPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ACP OK\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-acp"

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	server := acp.NewServer(cfg, inR, outW)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(ctx)
		_ = outW.Close()
	}()

	sc := bufio.NewScanner(outR)
	readResp := func() map[string]any {
		for sc.Scan() {
			var obj map[string]any
			if json.Unmarshal(sc.Bytes(), &obj) == nil {
				if _, isResp := obj["id"]; isResp {
					return obj
				}
			}
		}
		t.Fatalf("unexpected EOF reading ACP output (err=%v)", sc.Err())
		return nil
	}

	// 1. initialize
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`+"\n")
	initResp := readResp()
	resMap, _ := initResp["result"].(map[string]any)
	if resMap == nil || resMap["protocolVersion"] != float64(1) {
		t.Fatalf("unexpected initialize response: %+v", initResp)
	}

	// 2. session/new
	_, _ = fmt.Fprintf(inW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":%q}}`+"\n", workDir)
	newResp := readResp()
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatalf("expected sessionId, got %+v", newResp)
	}

	// 3. session/prompt
	_, _ = fmt.Fprintf(inW, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":%q,"prompt":"hello"}}`+"\n", sid)
	promptResp := readResp()
	if promptResp["error"] != nil {
		t.Fatalf("session/prompt returned error: %+v", promptResp)
	}
	if promptResp["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("unexpected stopReason: %+v", promptResp)
	}

	// 4. unknown method -> -32601
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":4,"method":"unknown/op"}`+"\n")
	errResp := readResp()
	errObj, _ := errResp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32601) || !strings.Contains(errObj["message"].(string), "not found") {
		t.Fatalf("expected -32601 method not found, got %+v", errResp)
	}

	_ = inW.Close()
	<-serveDone
}

func TestACPBidirectionalAskUserAndPermissionDecisions(t *testing.T) {
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch reqNum.Add(1) {
		case 1:
			emitACPToolUseResponse(w, "tu_ask", "AskUserQuestion", `{"question":"Which color?","options":["blue","red"]}`)
		case 2:
			emitACPToolUseResponse(w, "tu_write_one", "Write", `{"file_path":"one.txt","content":"first"}`)
		case 3:
			emitACPToolUseResponse(w, "tu_write_two", "Write", `{"file_path":"two.txt","content":"second"}`)
		default:
			emitACPTextResponse(w, "done")
		}
	}))
	defer srv.Close()

	cfg, workDir := newACPTestConfig(t, srv.URL)
	var sawAsk, sawFirstPermission, sawBypassPermission atomic.Bool
	onClientRequest := func(obj map[string]any) (any, bool) {
		method, _ := obj["method"].(string)
		params, _ := obj["params"].(map[string]any)
		switch method {
		case "session/ask_user":
			sawAsk.Store(true)
			if params["question"] != "Which color?" {
				t.Errorf("unexpected ask_user question: %+v", params)
			}
			opts, _ := params["options"].([]any)
			if len(opts) != 2 || opts[0] != "blue" {
				t.Errorf("unexpected ask_user options: %+v", params["options"])
			}
			return map[string]any{"answer": "blue"}, true
		case "session/request_permission":
			if params["toolName"] != "Write" {
				t.Errorf("unexpected permission toolName: %+v", params)
			}
			if params["summary"] == "" || params["diff"] == "" {
				t.Errorf("expected permission summary and diff, got %+v", params)
			}
			switch params["toolCallId"] {
			case "tu_write_one":
				sawFirstPermission.Store(true)
				return map[string]any{"decision": "allow_once"}, true
			case "tu_write_two":
				sawBypassPermission.Store(true)
				return map[string]any{"decision": "bypass"}, true
			default:
				t.Errorf("unexpected permission toolCallId: %+v", params)
				return map[string]any{"decision": "deny"}, true
			}
		default:
			t.Errorf("unexpected server->client method %q", method)
			return nil, false
		}
	}
	h := newACPHarness(t, cfg, onClientRequest)

	h.request(1, "initialize", nil)
	if resp := h.readResponse(1); resp["error"] != nil {
		t.Fatalf("initialize error: %+v", resp)
	}
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatalf("expected sessionId: %+v", newResp)
	}

	h.request(3, "session/prompt", map[string]any{"sessionId": sid, "prompt": "exercise ACP callbacks"})
	promptResp := h.readResponse(3)
	if promptResp["error"] != nil {
		t.Fatalf("prompt error: %+v", promptResp)
	}
	if !sawAsk.Load() || !sawFirstPermission.Load() || !sawBypassPermission.Load() {
		t.Fatalf("missing callbacks: ask=%v first=%v bypass=%v", sawAsk.Load(), sawFirstPermission.Load(), sawBypassPermission.Load())
	}
	for _, name := range []string{"one.txt", "two.txt"} {
		if _, err := os.Stat(filepath.Join(workDir, name)); err != nil {
			t.Fatalf("expected approved file %s to exist: %v", name, err)
		}
	}

	// The bypass decision switches this session to yolo mode; querying set_mode with
	// no mode/effort mutations reports the current effective mode.
	h.request(4, "session/set_mode", map[string]any{"sessionId": sid})
	modeResp := h.readResponse(4)
	modeResult, _ := modeResp["result"].(map[string]any)
	if modeResult["mode"] != "yolo" {
		t.Fatalf("expected bypass response to switch session to yolo, got %+v", modeResp)
	}
}

func TestACPSessionListSetModeUndoAndLoad(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emitACPTextResponse(w, "simple answer")
	}))
	defer srv.Close()

	cfg, workDir := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "initialize", nil)
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatalf("expected sessionId: %+v", newResp)
	}

	h.request(3, "session/prompt", map[string]any{"sessionId": sid, "prompt": "make history"})
	if resp := h.readResponse(3); resp["error"] != nil {
		t.Fatalf("prompt error: %+v", resp)
	}

	h.request(4, "session/list", nil)
	listResp := h.readResponse(4)
	sessions, _ := listResp["result"].(map[string]any)["sessions"].([]any)
	found := false
	for _, item := range sessions {
		info, _ := item.(map[string]any)
		if info["sessionId"] == sid && info["cwd"] == workDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected session/list to include %s in %+v", sid, listResp)
	}

	h.request(5, "session/set_mode", map[string]any{"sessionId": sid, "mode": "bypass", "effort": "high"})
	modeResp := h.readResponse(5)
	modeResult, _ := modeResp["result"].(map[string]any)
	if modeResult["mode"] != "yolo" || modeResult["effort"] != "high" {
		t.Fatalf("unexpected set_mode result: %+v", modeResp)
	}

	h.request(6, "session/undo", map[string]any{"sessionId": sid})
	undoResp := h.readResponse(6)
	if undoResp["error"] != nil {
		t.Fatalf("session/undo error: %+v", undoResp)
	}
	if msg, _ := undoResp["result"].(map[string]any)["message"].(string); !strings.Contains(msg, "Rewound") {
		t.Fatalf("unexpected undo result: %+v", undoResp)
	}

	h.close()

	// A fresh ACP server process (same data dir) must be able to load the persisted session.
	h2 := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })
	h2.request(10, "initialize", nil)
	_ = h2.readResponse(10)
	h2.request(11, "session/load", map[string]any{"sessionId": sid, "cwd": workDir})
	loadResp := h2.readResponse(11)
	if loadResp["error"] != nil {
		t.Fatalf("session/load error: %+v", loadResp)
	}
	loadResult, _ := loadResp["result"].(map[string]any)
	if loadResult["sessionId"] != sid || loadResult["cwd"] != workDir {
		t.Fatalf("unexpected session/load result: %+v", loadResp)
	}
}

func TestACPSessionMethodValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, _ := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "session/load", map[string]any{})
	resp := h.readResponse(1)
	errObj, _ := resp["error"].(map[string]any)
	if errObj["code"] != float64(-32602) {
		t.Fatalf("expected invalid-params for missing sessionId, got %+v", resp)
	}

	h.request(2, "session/undo", map[string]any{"sessionId": "missing"})
	resp = h.readResponse(2)
	errObj, _ = resp["error"].(map[string]any)
	if errObj["code"] != float64(-32004) {
		t.Fatalf("expected unknown-session error for undo, got %+v", resp)
	}
}

func TestACPInitializeCapabilitiesAndAuthenticate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, _ := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "initialize", map[string]any{
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": true, "writeTextFile": true},
			"terminal": true,
		},
	})
	resp := h.readResponse(1)
	if resp["error"] != nil {
		t.Fatalf("initialize error: %+v", resp)
	}
	result, _ := resp["result"].(map[string]any)
	if result["protocolVersion"] != float64(1) {
		t.Fatalf("unexpected protocolVersion: %+v", result)
	}
	caps, _ := result["agentCapabilities"].(map[string]any)
	if caps["loadSession"] != true {
		t.Fatalf("expected loadSession capability: %+v", caps)
	}
	promptCaps, _ := caps["promptCapabilities"].(map[string]any)
	if promptCaps["image"] != false || promptCaps["embeddedContext"] != true {
		t.Fatalf("unexpected prompt capabilities: %+v", promptCaps)
	}
	mcpCaps, _ := caps["mcpCapabilities"].(map[string]any)
	if mcpCaps["http"] != true || mcpCaps["sse"] != true {
		t.Fatalf("unexpected MCP capabilities: %+v", mcpCaps)
	}
	authMethods, _ := result["authMethods"].([]any)
	if len(authMethods) != 1 {
		t.Fatalf("expected one auth method: %+v", result["authMethods"])
	}
	method, _ := authMethods[0].(map[string]any)
	if method["id"] != "proxystacks-api-key" || !strings.Contains(method["description"].(string), "pxs login") {
		t.Fatalf("unexpected auth method: %+v", method)
	}

	h.request(2, "authenticate", map[string]any{"methodId": "proxystacks-api-key"})
	authResp := h.readResponse(2)
	if authResp["error"] != nil {
		t.Fatalf("authenticate with configured key returned error: %+v", authResp)
	}
}

func TestACPAuthenticateRequiresConfiguredAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, _ := newACPTestConfig(t, srv.URL)
	cfg.APIKey = ""
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "authenticate", map[string]any{"methodId": "proxystacks-api-key"})
	resp := h.readResponse(1)
	errObj, _ := resp["error"].(map[string]any)
	if errObj["code"] != float64(-32000) || !strings.Contains(errObj["message"].(string), "pxs login") {
		t.Fatalf("expected login guidance error, got %+v", resp)
	}
}

func TestACPSessionModelsAndSetModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, workDir := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "initialize", nil)
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	result, _ := newResp["result"].(map[string]any)
	sid, _ := result["sessionId"].(string)
	models, _ := result["models"].(map[string]any)
	if sid == "" || models == nil {
		t.Fatalf("session/new missing sessionId or models: %+v", newResp)
	}
	if models["currentModelId"] != cfg.Slots.Main {
		t.Fatalf("unexpected currentModelId: %+v", models)
	}
	available, _ := models["availableModels"].([]any)
	if len(available) == 0 {
		t.Fatalf("expected availableModels in session/new: %+v", models)
	}
	first, _ := available[0].(map[string]any)
	if first["modelId"] == "" || first["name"] == "" {
		t.Fatalf("model entries must include modelId and name: %+v", first)
	}

	h.request(3, "session/set_model", map[string]any{"sessionId": sid, "modelId": "gpt-5.3-codex"})
	setResp := h.readResponse(3)
	if setResp["error"] != nil {
		t.Fatalf("session/set_model error: %+v", setResp)
	}
	if got := setResp["result"].(map[string]any); len(got) != 0 {
		t.Fatalf("session/set_model must return an empty object, got %+v", got)
	}

	h.request(4, "session/load", map[string]any{"sessionId": sid, "cwd": workDir})
	loadResp := h.readResponse(4)
	loadedModels, _ := loadResp["result"].(map[string]any)["models"].(map[string]any)
	if loadedModels["currentModelId"] != "gpt-5.3-codex" {
		t.Fatalf("session/load did not report updated model: %+v", loadResp)
	}
}

func TestACPAvailableCommandsUpdate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, workDir := newACPTestConfig(t, srv.URL)
	if err := os.MkdirAll(filepath.Join(workDir, ".pxs", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "commands", "deploy.md"), []byte("---\ndescription: Deploy the project\n---\nDeploy $ARGUMENTS"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, ".pxs", "skills", "review"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "skills", "review", "SKILL.md"), []byte("---\nname: review\ndescription: Review code carefully\n---\nReview instructions"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })
	h.request(1, "initialize", nil)
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	if newResp["error"] != nil {
		t.Fatalf("session/new error: %+v", newResp)
	}

	update := h.waitForSessionUpdate("available_commands_update", nil)
	commands, _ := update["availableCommands"].([]any)
	names := make(map[string]bool, len(commands))
	for _, item := range commands {
		cmd, _ := item.(map[string]any)
		name, _ := cmd["name"].(string)
		names[name] = true
		if cmd["description"] == "" {
			t.Fatalf("command %q missing description: %+v", name, cmd)
		}
	}
	for _, want := range []string{"/help", "/deploy", "/skill:review"} {
		if !names[want] {
			t.Fatalf("available commands missing %s: %+v", want, names)
		}
	}
}

func TestACPPlanUpdateFromTodoWrite(t *testing.T) {
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch reqNum.Add(1) {
		case 1:
			emitACPToolUseResponse(w, "tu_todo", "TodoWrite", `{"todos":[{"content":"inspect repo","status":"in_progress"},{"content":"implement fix","status":"pending"}]}`)
		default:
			emitACPTextResponse(w, "plan complete")
		}
	}))
	defer srv.Close()

	cfg, workDir := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })
	h.request(1, "initialize", nil)
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	_ = h.waitForSessionUpdate("available_commands_update", nil)

	h.request(3, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt": []map[string]any{{
			"type": "text",
			"text": "make a plan",
		}},
	})
	promptResp := h.readResponse(3)
	if promptResp["error"] != nil {
		t.Fatalf("prompt error: %+v", promptResp)
	}

	update := h.waitForSessionUpdate("plan", nil)
	entries, _ := update["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("expected two plan entries: %+v", update)
	}
	first, _ := entries[0].(map[string]any)
	second, _ := entries[1].(map[string]any)
	if first["content"] != "inspect repo" || first["priority"] != "medium" || first["status"] != "in_progress" {
		t.Fatalf("unexpected first plan entry: %+v", first)
	}
	if second["status"] != "pending" {
		t.Fatalf("unexpected second plan entry: %+v", second)
	}
}

type fakeACPClientFS struct {
	mu     sync.Mutex
	files  map[string]string
	reads  int
	writes int
}

func (f *fakeACPClientFS) read(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	content, ok := f.files[path]
	return content, ok
}

func (f *fakeACPClientFS) write(path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.files[path] = content
}

func (f *fakeACPClientFS) snapshot(path string) (string, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files[path], f.reads, f.writes
}

func TestACPClientFSReadWriteRoundTripThroughEdit(t *testing.T) {
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch reqNum.Add(1) {
		case 1:
			emitACPToolUseResponse(w, "tu_read", "Read", `{"file_path":"buffer.txt"}`)
		case 2:
			emitACPToolUseResponse(w, "tu_edit", "Edit", `{"file_path":"buffer.txt","old_string":"buffer","new_string":"client"}`)
		default:
			emitACPTextResponse(w, "done")
		}
	}))
	defer srv.Close()

	cfg, workDir := newACPTestConfig(t, srv.URL)
	absFile := filepath.Join(workDir, "buffer.txt")
	if err := os.WriteFile(absFile, []byte("hello disk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFS := &fakeACPClientFS{files: map[string]string{absFile: "hello buffer\n"}}

	onClientRequest := func(obj map[string]any) (any, bool) {
		method, _ := obj["method"].(string)
		params, _ := obj["params"].(map[string]any)
		switch method {
		case "fs/read_text_file":
			path, _ := params["path"].(string)
			content, ok := fakeFS.read(path)
			if !ok {
				t.Errorf("client read for unknown path %q", path)
				content = ""
			}
			return map[string]any{"content": content}, true
		case "fs/write_text_file":
			path, _ := params["path"].(string)
			content, _ := params["content"].(string)
			fakeFS.write(path, content)
			return map[string]any{}, true
		case "session/request_permission":
			toolCall, _ := params["toolCall"].(map[string]any)
			if toolCall["toolCallId"] != "tu_edit" || toolCall["kind"] != "edit" || toolCall["status"] != "pending" {
				t.Errorf("unexpected permission toolCall: %+v", toolCall)
			}
			options, _ := params["options"].([]any)
			if len(options) == 0 {
				t.Errorf("permission request missing options: %+v", params)
			}
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}, true
		default:
			t.Errorf("unexpected client method %q", method)
			return nil, false
		}
	}
	h := newACPHarness(t, cfg, onClientRequest)
	h.request(1, "initialize", map[string]any{
		"clientCapabilities": map[string]any{
			"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
		},
	})
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	_ = h.waitForSessionUpdate("available_commands_update", nil)

	h.request(3, "session/prompt", map[string]any{"sessionId": sid, "prompt": "edit through the client"})
	promptResp := h.readResponse(3)
	if promptResp["error"] != nil {
		t.Fatalf("prompt error: %+v", promptResp)
	}

	buffer, reads, writes := fakeFS.snapshot(absFile)
	if writes == 0 || reads == 0 {
		t.Fatalf("expected client fs reads and writes, got reads=%d writes=%d", reads, writes)
	}
	if buffer != "hello client\n" {
		t.Fatalf("client buffer was not edited as expected: %q", buffer)
	}
	disk, err := os.ReadFile(absFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != "hello disk\n" {
		t.Fatalf("edit bypassed the client and modified disk: %q", string(disk))
	}

	updates := h.drainUpdates()
	toolCall := findSessionUpdate(updates, "tool_call", func(update map[string]any) bool {
		return update["toolCallId"] == "tu_edit"
	})
	if toolCall == nil {
		t.Fatalf("missing tool_call for Edit in updates: %+v", updates)
	}
	if toolCall["title"] == "" || toolCall["kind"] != "edit" || toolCall["status"] != "pending" {
		t.Fatalf("tool_call missing spec fields: %+v", toolCall)
	}
	locations, _ := toolCall["locations"].([]any)
	if len(locations) == 0 {
		t.Fatalf("tool_call missing locations: %+v", toolCall)
	}
	loc, _ := locations[0].(map[string]any)
	if loc["path"] != absFile {
		t.Fatalf("unexpected tool location: %+v", loc)
	}
	completed := findSessionUpdate(updates, "tool_call_update", func(update map[string]any) bool {
		return update["toolCallId"] == "tu_edit" && update["status"] == "completed"
	})
	if completed == nil {
		t.Fatalf("missing completed tool_call_update for Edit: %+v", updates)
	}
}

func TestACPServerEOFDrainsInFlightReplies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, _ := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "initialize", nil)
	h.request(2, "authenticate", map[string]any{"methodId": "proxystacks-api-key"})
	_ = h.inW.Close()

	seen := make(map[string]map[string]any)
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for len(seen) < 2 {
		select {
		case obj := <-h.responses:
			seen[fmt.Sprint(obj["id"])] = obj
		case <-timer.C:
			t.Fatalf("timed out waiting for drained replies; got %+v", seen)
		}
	}
	for _, id := range []string{"1", "2"} {
		if seen[id] == nil || seen[id]["error"] != nil {
			t.Fatalf("missing or failed drained reply for id %s: %+v", id, seen)
		}
	}
}

func TestACPServerEOFCancelsPromptTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	cfg, workDir := newACPTestConfig(t, srv.URL)
	h := newACPHarness(t, cfg, func(map[string]any) (any, bool) { return nil, false })

	h.request(1, "initialize", nil)
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatalf("expected sessionId: %+v", newResp)
	}

	h.request(3, "session/prompt", map[string]any{"sessionId": sid, "prompt": "long running"})
	_ = h.inW.Close()
	promptResp := h.readResponse(3)
	if promptResp["error"] != nil {
		t.Fatalf("prompt returned error instead of cancellation: %+v", promptResp)
	}
	if got, _ := promptResp["result"].(map[string]any)["stopReason"].(string); got != "cancelled" {
		t.Fatalf("expected cancelled stopReason after EOF, got %+v", promptResp)
	}
}

func TestACPTerminalDelegationRoundTrip(t *testing.T) {
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" || r.URL.Path == "/v1/harness/catalog" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch reqNum.Add(1) {
		case 1:
			emitACPToolUseResponse(w, "tu_bash", "Bash", `{"command":"echo delegated","timeout_ms":2000}`)
		default:
			emitACPTextResponse(w, "done")
		}
	}))
	defer srv.Close()

	cfg, workDir := newACPTestConfig(t, srv.URL)
	var mu sync.Mutex
	terminalCalls := make([]string, 0, 8)
	createParams := make(map[string]any)
	onClientRequest := func(obj map[string]any) (any, bool) {
		method, _ := obj["method"].(string)
		params, _ := obj["params"].(map[string]any)
		switch method {
		case "session/request_permission":
			return map[string]any{"decision": "allow_once"}, true
		case "terminal/create":
			mu.Lock()
			terminalCalls = append(terminalCalls, method)
			for key, value := range params {
				createParams[key] = value
			}
			mu.Unlock()
			return map[string]any{"terminalId": "term-test"}, true
		case "terminal/wait_for_exit", "terminal/output", "terminal/release", "terminal/kill":
			mu.Lock()
			terminalCalls = append(terminalCalls, method)
			mu.Unlock()
			switch method {
			case "terminal/wait_for_exit":
				return map[string]any{"exitCode": 0, "signal": nil}, true
			case "terminal/output":
				return map[string]any{
					"output":     "delegated terminal output\n",
					"truncated":  false,
					"exitStatus": map[string]any{"exitCode": 0, "signal": nil},
				}, true
			default:
				return map[string]any{}, true
			}
		default:
			t.Errorf("unexpected client method %q", method)
			return nil, false
		}
	}
	h := newACPHarness(t, cfg, onClientRequest)
	h.request(1, "initialize", map[string]any{
		"clientCapabilities": map[string]any{"terminal": true},
	})
	_ = h.readResponse(1)
	h.request(2, "session/new", map[string]any{"cwd": workDir})
	newResp := h.readResponse(2)
	sid, _ := newResp["result"].(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatalf("expected sessionId: %+v", newResp)
	}

	h.request(3, "session/prompt", map[string]any{"sessionId": sid, "prompt": "run the command"})
	promptResp := h.readResponse(3)
	if promptResp["error"] != nil {
		t.Fatalf("prompt error: %+v", promptResp)
	}

	mu.Lock()
	calls := append([]string(nil), terminalCalls...)
	command, _ := createParams["command"].(string)
	_, hasArgs := createParams["args"]
	cwd, _ := createParams["cwd"].(string)
	limit, _ := createParams["outputByteLimit"].(float64)
	mu.Unlock()
	wantCalls := []string{"terminal/create", "terminal/wait_for_exit", "terminal/output", "terminal/release"}
	if strings.Join(calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("unexpected terminal call sequence: got %v want %v", calls, wantCalls)
	}
	if command != "echo delegated" || hasArgs {
		t.Fatalf("terminal/create did not receive the shell command without args: %+v", createParams)
	}
	if cwd != workDir || limit <= 0 {
		t.Fatalf("terminal/create missing cwd/outputByteLimit: %+v", createParams)
	}

	updates := h.drainUpdates()
	completed := findSessionUpdate(updates, "tool_call_update", func(update map[string]any) bool {
		return update["toolCallId"] == "tu_bash" && update["status"] == "completed"
	})
	if completed == nil {
		t.Fatalf("missing completed Bash tool update: %+v", updates)
	}
	rawContent, _ := json.Marshal(completed["content"])
	if !strings.Contains(string(rawContent), "delegated terminal output") {
		t.Fatalf("client terminal output missing from tool update content: %+v", completed["content"])
	}
}
