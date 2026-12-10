package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

type emptySchemaDummyTool struct{}

func (emptySchemaDummyTool) Name() string                                         { return "DummyNoSchema" }
func (emptySchemaDummyTool) Description() string                                  { return "Tool with empty input schema" }
func (emptySchemaDummyTool) InputSchema() json.RawMessage                         { return nil }
func (emptySchemaDummyTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (emptySchemaDummyTool) IsMutating(json.RawMessage) bool                      { return false }
func (emptySchemaDummyTool) Summarize(json.RawMessage) string                     { return "DummyNoSchema" }
func (emptySchemaDummyTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (emptySchemaDummyTool) Execute(context.Context, tool.CallContext, json.RawMessage) tool.Result {
	return tool.Result{Output: "dummy-ok"}
}

func TestMCPStdioServerLifecycleListAndCall(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))
	workDir := t.TempDir()

	helloPath := filepath.Join(workDir, "hello.txt")
	if err := os.WriteFile(helloPath, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Minimal 1x1 PNG signature + payload bytes so ReadTool emits an ir.BlockImage
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01, 0x02, 0x03}
	imgPath := filepath.Join(workDir, "pixel.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	policy := permission.NewPolicy(config.PermAutoEdit, workDir)
	tools := []tool.Tool{
		builtin.ReadTool{},
		builtin.EditTool{},
		builtin.WriteTool{},
		emptySchemaDummyTool{},
	}

	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := mcp.NewStdioServer(workDir, tools, policy, clientToSrvR, srvToClientW)
	doneCh := make(chan error, 1)
	go func() {
		defer srvToClientW.Close()
		doneCh <- srv.Serve(ctx)
	}()

	sc := bufio.NewScanner(srvToClientR)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(clientToSrvW, line+"\n"); err != nil {
			t.Fatalf("write request: %v", err)
		}
	}
	recv := func() map[string]any {
		t.Helper()
		if !sc.Scan() {
			t.Fatalf("unexpected EOF reading response (err=%v)", sc.Err())
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal response %q: %v", sc.Text(), err)
		}
		return m
	}

	// 1. initialize
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	initResp := recv()
	resMap, _ := initResp["result"].(map[string]any)
	if got := resMap["protocolVersion"]; got != "2025-06-18" {
		t.Fatalf("protocolVersion = %v, want 2025-06-18", got)
	}
	srvInfo, _ := resMap["serverInfo"].(map[string]any)
	if srvInfo["name"] != "pxs" || srvInfo["version"] != config.Version {
		t.Fatalf("unexpected serverInfo: %+v", srvInfo)
	}
	caps, _ := resMap["capabilities"].(map[string]any)
	toolsCap, _ := caps["tools"].(map[string]any)
	if toolsCap["listChanged"] != false {
		t.Fatalf("expected capabilities.tools.listChanged=false, got %+v", caps)
	}

	// 2. notifications/initialized (no id -> must NOT emit response) followed by ping (id=2 -> {})
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	pingResp := recv()
	if idNum, _ := pingResp["id"].(float64); idNum != 2 {
		t.Fatalf("expected ping response id=2 (notifications must produce no frame), got %+v", pingResp)
	}
	pingResult, ok := pingResp["result"].(map[string]any)
	if !ok || len(pingResult) != 0 {
		t.Fatalf("expected empty object result for ping, got %+v", pingResp)
	}

	// 3. tools/list including fallback inputSchema {"type":"object"}
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	listResp := recv()
	listResult, _ := listResp["result"].(map[string]any)
	toolItems, _ := listResult["tools"].([]any)
	if len(toolItems) != 4 {
		t.Fatalf("expected 4 tools, got %d (%+v)", len(toolItems), toolItems)
	}
	lastTool, _ := toolItems[3].(map[string]any)
	lastSchema, _ := lastTool["inputSchema"].(map[string]any)
	if lastTool["name"] != "DummyNoSchema" || lastSchema["type"] != "object" {
		t.Fatalf("expected fallback inputSchema {\"type\":\"object\"}, got %+v", lastTool)
	}

	// 4. tools/call Read text file, then Edit (verifying shared FileStateTracker)
	send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"Read","arguments":{"file_path":"hello.txt"}}}`)
	readResp := recv()
	readResult, _ := readResp["result"].(map[string]any)
	if readResult["isError"] != false {
		t.Fatalf("unexpected Read error: %+v", readResp)
	}
	readContent, _ := readResult["content"].([]any)
	firstBlock, _ := readContent[0].(map[string]any)
	if txt, _ := firstBlock["text"].(string); !strings.Contains(txt, "hello world") {
		t.Fatalf("expected Read text content with 'hello world', got %+v", readContent)
	}

	send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"Edit","arguments":{"file_path":"hello.txt","old_string":"hello world","new_string":"hello mcp"}}}`)
	editResp := recv()
	editResult, _ := editResp["result"].(map[string]any)
	if editResult["isError"] != false {
		t.Fatalf("Edit failed (shared FileStateTracker should allow Edit after Read): %+v", editResp)
	}
	updatedBytes, err := os.ReadFile(helloPath)
	if err != nil || string(updatedBytes) != "hello mcp\n" {
		t.Fatalf("updated file content = %q (err=%v), want 'hello mcp\\n'", string(updatedBytes), err)
	}

	// 5. tools/call Read PNG image -> verifies MCP image content block conversion
	send(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"Read","arguments":{"file_path":"pixel.png"}}}`)
	imgResp := recv()
	imgResult, _ := imgResp["result"].(map[string]any)
	imgContent, _ := imgResult["content"].([]any)
	foundImg := false
	wantB64 := base64.StdEncoding.EncodeToString(pngBytes)
	for _, rawItem := range imgContent {
		item, _ := rawItem.(map[string]any)
		if item["type"] == "image" {
			foundImg = true
			if item["mimeType"] != "image/png" || item["data"] != wantB64 {
				t.Fatalf("unexpected image block: %+v", item)
			}
		}
	}
	if !foundImg {
		t.Fatalf("expected image content block in Read(pixel.png), got %+v", imgContent)
	}

	// 6. tools/call unknown tool -> JSON-RPC -32602
	send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"NoSuchTool","arguments":{}}}`)
	unknownToolResp := recv()
	rpcErr, _ := unknownToolResp["error"].(map[string]any)
	if code, _ := rpcErr["code"].(float64); code != -32602 {
		t.Fatalf("expected -32602 for unknown tool, got %+v", unknownToolResp)
	}

	// 7. unknown JSON-RPC method -> -32601
	send(`{"jsonrpc":"2.0","id":8,"method":"unknown/method"}`)
	unknownMethodResp := recv()
	methodErr, _ := unknownMethodResp["error"].(map[string]any)
	if code, _ := methodErr["code"].(float64); code != -32601 {
		t.Fatalf("expected -32601 for unknown method, got %+v", unknownMethodResp)
	}

	_ = clientToSrvW.Close()
	if err := <-doneCh; err != nil {
		t.Fatalf("Serve returned unexpected error on EOF: %v", err)
	}
}

func TestMCPStdioServerPermissionEnforcement(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))
	workDir := t.TempDir()
	outsideDir := t.TempDir()

	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	shells := builtin.NewShellManager()
	defer shells.CloseAll()

	// In PermDefault mode, Write inside workspace, Read outside workspace, mutating Bash,
	// and WebFetch all yield DecisionAsk (or DecisionDeny in Plan mode). StdioServer must
	// immediately return MCP isError=true with "Permission denied: ..." without blocking on TTY.
	policy := permission.NewPolicy(config.PermDefault, workDir)
	tools := []tool.Tool{
		builtin.ReadTool{},
		builtin.WriteTool{},
		builtin.EditTool{},
		builtin.MultiEditTool{},
		builtin.NotebookEditTool{},
		&builtin.BashTool{Shells: shells},
		builtin.WebFetchTool{},
	}

	var inBuf bytes.Buffer
	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"Write","arguments":{"file_path":"blocked.txt","content":"nope"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"NotebookEdit","arguments":{"notebook_path":"nb.ipynb","new_source":"x=1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"Read","arguments":{"file_path":` + mustJSONString(outsideSecret) + `}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"Bash","arguments":{"command":"rm -rf /"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"Bash","arguments":{"command":"python3 -c 'print(1)'"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"WebFetch","arguments":{"url":"https://example.com","prompt":"title"}}}`,
	}
	for _, r := range requests {
		inBuf.WriteString(r + "\n")
	}

	var outBuf bytes.Buffer
	srv := mcp.NewStdioServer(workDir, tools, policy, &inBuf, &outBuf)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != len(requests) {
		t.Fatalf("expected %d responses, got %d:\n%s", len(requests), len(lines), outBuf.String())
	}

	for i, line := range lines {
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("response %d unmarshal failed: %v (%s)", i+1, err, line)
		}
		if !resp.Result.IsError {
			t.Fatalf("request id=%d should have been denied (isError=true), got %s", resp.ID, line)
		}
		if len(resp.Result.Content) == 0 || !strings.HasPrefix(resp.Result.Content[0].Text, "Permission denied: ") {
			t.Fatalf("request id=%d expected 'Permission denied: ...', got %+v", resp.ID, resp.Result.Content)
		}
	}

	if _, err := os.Stat(filepath.Join(workDir, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("blocked.txt should not have been created when Write permission was denied")
	}
}

type pipeMCPTransport struct {
	w       io.WriteCloser
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[int64]chan pipeRPCRes
	nextID  atomic.Int64
	done    chan struct{}
}

type pipeRPCRes struct {
	raw json.RawMessage
	err error
}

func newPipeMCPTransport(r io.Reader, w io.WriteCloser) *pipeMCPTransport {
	tr := &pipeMCPTransport{
		w:       w,
		pending: make(map[int64]chan pipeRPCRes),
		done:    make(chan struct{}),
	}
	go func() {
		defer close(tr.done)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var env struct {
				ID     int64           `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(sc.Bytes(), &env) != nil {
				continue
			}
			tr.pendMu.Lock()
			ch, ok := tr.pending[env.ID]
			if ok {
				delete(tr.pending, env.ID)
			}
			tr.pendMu.Unlock()
			if !ok {
				continue
			}
			if env.Error != nil {
				ch <- pipeRPCRes{err: errors.New(env.Error.Message)}
			} else {
				ch <- pipeRPCRes{raw: env.Result}
			}
		}
	}()
	return tr
}

func (tr *pipeMCPTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := tr.nextID.Add(1)
	ch := make(chan pipeRPCRes, 1)
	tr.pendMu.Lock()
	tr.pending[id] = ch
	tr.pendMu.Unlock()

	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	tr.writeMu.Lock()
	_, err = tr.w.Write(append(raw, '\n'))
	tr.writeMu.Unlock()
	if err != nil {
		return nil, err
	}

	select {
	case res := <-ch:
		return res.raw, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (tr *pipeMCPTransport) Notify(_ context.Context, method string, params any) error {
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	tr.writeMu.Lock()
	defer tr.writeMu.Unlock()
	_, err = tr.w.Write(append(raw, '\n'))
	return err
}

func (tr *pipeMCPTransport) Close() error {
	return tr.w.Close()
}

func TestMCPStdioServerClientEndToEndOverPipes(t *testing.T) {
	t.Setenv("PXS_HOME", filepath.Join(t.TempDir(), "pxs-home"))
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "sample.go"), []byte("package sample\n\nconst Answer = 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	policy := permission.NewPolicy(config.PermPlanOnly, workDir)
	srv := mcp.NewStdioServer(workDir, []tool.Tool{
		builtin.ReadTool{},
		builtin.GlobTool{},
		builtin.GrepTool{},
	}, policy, c2sR, s2cW)

	srvDone := make(chan error, 1)
	go func() {
		defer s2cW.Close()
		srvDone <- srv.Serve(context.Background())
	}()

	tr := newPipeMCPTransport(s2cR, c2sW)
	client := mcp.NewClient("localpxs", tr)
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("mcp.Client.Connect against StdioServer failed: %v", err)
	}

	bridged := client.BridgedTools()
	if len(bridged) != 3 {
		t.Fatalf("expected 3 bridged tools, got %d", len(bridged))
	}

	var grepBridged tool.Tool
	for _, bt := range bridged {
		if bt.Name() == "mcp__localpxs__Grep" {
			grepBridged = bt
			break
		}
	}
	if grepBridged == nil {
		t.Fatalf("expected mcp__localpxs__Grep in bridged tools")
	}

	res := grepBridged.Execute(context.Background(), tool.CallContext{WorkDir: workDir}, json.RawMessage(`{"pattern":"Answer = 42"}`))
	if res.IsError || !strings.Contains(res.Output, "sample.go") {
		t.Fatalf("bridged Grep execution failed: %+v", res)
	}

	_ = client.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("StdioServer exited with error: %v", err)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
