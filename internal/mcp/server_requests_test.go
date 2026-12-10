package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/tool"
)

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

func testFileURI(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	slash := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && len(slash) >= 2 && slash[1] == ':' && !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func TestStdioServerRequestsCapabilitiesAndLogging(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", t.TempDir())
	obsPath := filepath.Join(t.TempDir(), "observation.json")

	cfg := fmt.Sprintf(`{
		"mcpServers": {
			"reqsrv": {
				"command": %q,
				"args": ["-test.run=TestHelperMCPServerRequestsProcess"],
				"env": {
					"GO_WANT_MCP_REQUEST_HELPER": "1",
					"MCP_HELPER_OBSERVE": %q
				}
			}
		}
	}`, os.Args[0], obsPath)
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()

	var samplingSeen atomic.Bool
	var elicitationSeen atomic.Bool
	mgr.SamplingHandler = func(_ context.Context, req mcp.SamplingRequest) (mcp.SamplingResult, error) {
		if req.ServerName == "reqsrv" && req.SystemPrompt == "answer briefly" && len(req.Messages) == 1 && req.Messages[0].Content.Text == "say hi" {
			samplingSeen.Store(true)
		}
		return mcp.SamplingResult{
			Role: "assistant",
			Content: mcp.SamplingContent{
				Type: "text",
				Text: "sampling answer",
			},
			Model:      "fast-test-model",
			StopReason: "endTurn",
		}, nil
	}
	mgr.ElicitationHandler = func(_ context.Context, serverName, message string, schema json.RawMessage) (string, map[string]any, error) {
		if serverName == "reqsrv" && message == "need input" && strings.Contains(string(schema), "answer") {
			elicitationSeen.Store(true)
		}
		return "accept", map[string]any{"answer": float64(42)}, nil
	}

	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 1 {
		t.Fatalf("expected one MCP tool, got %d", n)
	}
	if _, ok := reg.Lookup("mcp__reqsrv__probe"); !ok {
		t.Fatal("expected probe tool to be registered")
	}

	waitForCondition(t, 3*time.Second, func() bool {
		_, err := os.Stat(obsPath)
		return err == nil
	}, "timed out waiting for stdio server request observation")
	raw, err := os.ReadFile(obsPath)
	if err != nil {
		t.Fatal(err)
	}
	var obs struct {
		RootsURI          string          `json:"roots_uri"`
		SamplingText      string          `json:"sampling_text"`
		SamplingModel     string          `json:"sampling_model"`
		ElicitationAction string          `json:"elicitation_action"`
		ElicitationAnswer float64         `json:"elicitation_answer"`
		Capabilities      map[string]bool `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &obs); err != nil {
		t.Fatal(err)
	}
	if obs.RootsURI != testFileURI(workDir) {
		t.Fatalf("unexpected roots/list URI %q, want %q", obs.RootsURI, testFileURI(workDir))
	}
	if obs.SamplingText != "sampling answer" || obs.SamplingModel != "fast-test-model" {
		t.Fatalf("unexpected sampling round-trip: %+v", obs)
	}
	if obs.ElicitationAction != "accept" || obs.ElicitationAnswer != 42 {
		t.Fatalf("unexpected elicitation round-trip: %+v", obs)
	}
	for _, capName := range []string{"roots", "sampling", "elicitation"} {
		if !obs.Capabilities[capName] {
			t.Fatalf("initialize capabilities missing %s: %+v", capName, obs.Capabilities)
		}
	}
	if !samplingSeen.Load() || !elicitationSeen.Load() {
		t.Fatalf("handlers did not observe expected requests sampling=%v elicitation=%v", samplingSeen.Load(), elicitationSeen.Load())
	}

	waitForCondition(t, time.Second, func() bool {
		for _, st := range mgr.Status() {
			if st.Name == "reqsrv" {
				for _, line := range st.LogLines {
					if strings.Contains(line, "hello log") && strings.Contains(line, "warning") {
						return true
					}
				}
			}
		}
		return false
	}, "timed out waiting for MCP log line in Status")
}

func TestStreamableHTTPProgressNotification(t *testing.T) {
	var sawProgressToken atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.Error(w, "no listener in this test", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
				Meta      struct {
					ProgressToken any `json:"progressToken"`
				} `json:"_meta"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18"}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"work","description":"Do work"}]}}`, req.ID)
		case "resources/list", "prompts/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		case "tools/call":
			if req.Params.Meta.ProgressToken != nil {
				sawProgressToken.Store(true)
			}
			token, _ := json.Marshal(req.Params.Meta.ProgressToken)
			notification := fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%s,"progress":1,"total":2,"message":"halfway"}}`, token)
			result := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"done"}]}}`, req.ID)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", notification, result)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	t.Setenv("PXS_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(fmt.Sprintf(`{"mcpServers":{"progress":{"url":%q}}}`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()

	type managerProgress struct {
		server string
		p      mcp.ProgressNotification
	}
	var managerMu sync.Mutex
	var managerEvents []managerProgress
	mgr.ProgressHandler = func(server string, p mcp.ProgressNotification) {
		managerMu.Lock()
		managerEvents = append(managerEvents, managerProgress{server: server, p: p})
		managerMu.Unlock()
	}

	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 1 {
		t.Fatalf("expected one MCP tool, got %d", n)
	}
	workTool, ok := reg.Lookup("mcp__progress__work")
	if !ok {
		t.Fatal("expected work tool")
	}
	var emitted []string
	res := workTool.Execute(context.Background(), tool.CallContext{
		EmitProgress: func(text string) { emitted = append(emitted, text) },
	}, json.RawMessage(`{}`))
	if res.IsError || res.Output != "done" {
		t.Fatalf("unexpected tool result: %+v", res)
	}
	if !sawProgressToken.Load() {
		t.Fatal("server did not receive _meta.progressToken on tools/call")
	}
	if len(emitted) != 1 || emitted[0] != "halfway" {
		t.Fatalf("unexpected EmitProgress events: %v", emitted)
	}
	managerMu.Lock()
	defer managerMu.Unlock()
	if len(managerEvents) != 1 || managerEvents[0].server != "progress" || managerEvents[0].p.Progress != 1 || managerEvents[0].p.Total != 2 {
		t.Fatalf("unexpected manager progress events: %+v", managerEvents)
	}
}

func TestStreamableHTTPServerRequestOnGETStream(t *testing.T) {
	type rootsResponse struct {
		URI string
	}
	responseCh := make(chan rootsResponse, 1)

	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"root-1\",\"method\":\"roots/list\",\"params\":{}}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result struct {
				Roots []struct {
					URI string `json:"uri"`
				} `json:"roots"`
			} `json:"result"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Method == "" && strings.TrimSpace(string(req.ID)) == `"root-1"` {
			if len(req.Result.Roots) == 1 {
				responseCh <- rootsResponse{URI: req.Result.Roots[0].URI}
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "stream-session")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18"}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`, req.ID)
		case "resources/list", "prompts/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		}
	})
	srv := httptest.NewServer(mux)
	defer func() {
		close(release)
		srv.CloseClientConnections()
		srv.Close()
	}()

	workDir := t.TempDir()
	t.Setenv("PXS_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(fmt.Sprintf(`{"mcpServers":{"stream":{"url":%q}}}`, srv.URL+"/mcp")), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := mcp.NewManager()
	defer mgr.Close()
	_ = mgr.ConnectAll(context.Background(), workDir, nil)

	select {
	case got := <-responseCh:
		if got.URI != testFileURI(workDir) {
			t.Fatalf("unexpected roots/list response URI %q, want %q", got.URI, testFileURI(workDir))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for roots/list response posted by client")
	}
}

func TestLegacySSEHandshakeAndToolsListChangedRefresh(t *testing.T) {
	sseOut := make(chan string, 32)
	var toolVersion atomic.Int32
	var correctEndpoint atomic.Bool
	toolVersion.Store(1)

	writeResult := func(id json.RawMessage, result string) {
		sseOut <- fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result)
	}
	writeError := func(id json.RawMessage) {
		sseOut <- fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, id)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: endpoint\ndata: /message?session=abc\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case payload, ok := <-sseOut:
				if !ok {
					return
				}
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("session") == "abc" {
			correctEndpoint.Store(true)
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			writeResult(req.ID, `{"protocolVersion":"2024-11-05"}`)
		case "notifications/initialized":
		case "tools/list":
			if toolVersion.Load() == 1 {
				writeResult(req.ID, `{"tools":[{"name":"alpha","description":"Alpha tool"}]}`)
			} else {
				writeResult(req.ID, `{"tools":[{"name":"beta","description":"Beta tool"}]}`)
			}
		case "resources/list", "prompts/list":
			writeError(req.ID)
		default:
			writeError(req.ID)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(sseOut)

	workDir := t.TempDir()
	t.Setenv("PXS_HOME", t.TempDir())
	cfg := fmt.Sprintf(`{"mcpServers":{"legacy":{"url":%q}}}`, srv.URL+"/sse")
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()
	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 1 {
		t.Fatalf("expected one legacy MCP tool, got %d", n)
	}
	if !correctEndpoint.Load() {
		t.Fatal("POSTs did not use the relative endpoint supplied by the SSE endpoint event")
	}
	if _, ok := reg.Lookup("mcp__legacy__alpha"); !ok {
		t.Fatal("expected initial alpha tool")
	}

	toolVersion.Store(2)
	sseOut <- `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{}}`
	waitForCondition(t, 3*time.Second, func() bool {
		_, beta := reg.Lookup("mcp__legacy__beta")
		_, alpha := reg.Lookup("mcp__legacy__alpha")
		return beta && !alpha
	}, "timed out waiting for tools/list_changed refresh to replace alpha with beta")
}

type serverRequestObservation struct {
	RootsURI          string          `json:"roots_uri"`
	SamplingText      string          `json:"sampling_text"`
	SamplingModel     string          `json:"sampling_model"`
	ElicitationAction string          `json:"elicitation_action"`
	ElicitationAnswer float64         `json:"elicitation_answer"`
	Capabilities      map[string]bool `json:"capabilities"`
}

func TestHelperMCPServerRequestsProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_REQUEST_HELPER") != "1" {
		return
	}
	obsPath := os.Getenv("MCP_HELPER_OBSERVE")
	obs := serverRequestObservation{Capabilities: make(map[string]bool)}
	var gotRoots, gotSampling, gotElicitation bool

	writeObs := func() {
		raw, _ := json.Marshal(obs)
		_ = os.WriteFile(obsPath, raw, 0o600)
	}
	writeEnvelope := func(env map[string]any) {
		_ = json.NewEncoder(os.Stdout).Encode(env)
	}
	writeResult := func(id json.RawMessage, result string) {
		var idv any
		_ = json.Unmarshal(id, &idv)
		var resultv any
		_ = json.Unmarshal([]byte(result), &resultv)
		writeEnvelope(map[string]any{"jsonrpc": "2.0", "id": idv, "result": resultv})
	}
	writeError := func(id json.RawMessage) {
		var idv any
		_ = json.Unmarshal(id, &idv)
		writeEnvelope(map[string]any{"jsonrpc": "2.0", "id": idv, "error": map[string]any{"code": -32601, "message": "method not found"}})
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 4096), 1024*1024)
	for sc.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			var params struct {
				Capabilities map[string]json.RawMessage `json:"capabilities"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			for name := range params.Capabilities {
				obs.Capabilities[name] = true
			}
			writeResult(msg.ID, `{"protocolVersion":"2025-06-18"}`)
			writeEnvelope(map[string]any{"jsonrpc": "2.0", "id": 100, "method": "roots/list"})
			writeEnvelope(map[string]any{
				"jsonrpc": "2.0", "id": 101, "method": "sampling/createMessage",
				"params": map[string]any{
					"systemPrompt": "answer briefly",
					"maxTokens":    32,
					"messages": []map[string]any{{
						"role":    "user",
						"content": map[string]any{"type": "text", "text": "say hi"},
					}},
				},
			})
			writeEnvelope(map[string]any{
				"jsonrpc": "2.0", "id": 102, "method": "elicitation/create",
				"params": map[string]any{
					"message":         "need input",
					"requestedSchema": json.RawMessage(`{"type":"object","properties":{"answer":{"type":"number"}},"required":["answer"]}`),
				},
			})
			writeEnvelope(map[string]any{
				"jsonrpc": "2.0", "method": "notifications/message",
				"params": map[string]any{"level": "warning", "logger": "helper", "data": "hello log"},
			})
		case "tools/list":
			writeResult(msg.ID, `{"tools":[{"name":"probe","description":"Probe server requests"}]}`)
		case "resources/list", "prompts/list":
			writeError(msg.ID)
		case "":
			switch strings.TrimSpace(string(msg.ID)) {
			case "100":
				var roots struct {
					Roots []struct {
						URI string `json:"uri"`
					} `json:"roots"`
				}
				if json.Unmarshal(msg.Result, &roots) == nil && len(roots.Roots) == 1 {
					obs.RootsURI = roots.Roots[0].URI
				}
				gotRoots = true
			case "101":
				var result struct {
					Content struct {
						Text string `json:"text"`
					} `json:"content"`
					Model string `json:"model"`
				}
				if json.Unmarshal(msg.Result, &result) == nil {
					obs.SamplingText = result.Content.Text
					obs.SamplingModel = result.Model
				}
				gotSampling = true
			case "102":
				var result struct {
					Action  string `json:"action"`
					Content struct {
						Answer float64 `json:"answer"`
					} `json:"content"`
				}
				if json.Unmarshal(msg.Result, &result) == nil {
					obs.ElicitationAction = result.Action
					obs.ElicitationAnswer = result.Content.Answer
				}
				gotElicitation = true
			}
			if gotRoots && gotSampling && gotElicitation {
				writeObs()
			}
		}
	}
	os.Exit(0)
}
