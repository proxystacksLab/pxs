package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/proxystacksLab/pxs/internal/tool"
)

const (
	lspOperationTimeout = 15 * time.Second
	maxLSPMessageSize   = 64 << 20
	maxLSPServerStderr  = 8 << 10
)

// LSPServerSpec describes how to launch one language server over stdio.
type LSPServerSpec struct {
	Command string
	Args    []string
}

// LSPManager owns warm, initialized language-server subprocesses. It is safe
// for concurrent use; OverrideServer may be keyed by language ("go") or by
// the exact cache key ("go:/abs/root") for tests and custom installations.
type LSPManager struct {
	OverrideServer map[string]LSPServerSpec

	mu      sync.Mutex
	clients map[string]*lspServerEntry
}

type lspServerEntry struct {
	ready  chan struct{}
	client *lspClient
	err    error
}

func NewLSPManager() *LSPManager {
	return &LSPManager{clients: make(map[string]*lspServerEntry)}
}

type lspLanguageInfo struct {
	id         string
	display    string
	extensions map[string]string // extension -> LSP languageId
	markers    []string
	servers    []LSPServerSpec
}

var lspLanguages = []*lspLanguageInfo{
	{
		id:      "go",
		display: "Go",
		extensions: map[string]string{
			".go": "go",
		},
		markers: []string{"go.mod"},
		servers: []LSPServerSpec{{Command: "gopls", Args: []string{"serve"}}},
	},
	{
		id:      "typescript",
		display: "TypeScript/JavaScript",
		extensions: map[string]string{
			".ts":  "typescript",
			".tsx": "typescriptreact",
			".js":  "javascript",
			".jsx": "javascriptreact",
		},
		markers: []string{"tsconfig.json", "package.json"},
		servers: []LSPServerSpec{{Command: "typescript-language-server", Args: []string{"--stdio"}}},
	},
	{
		id:      "python",
		display: "Python",
		extensions: map[string]string{
			".py": "python",
		},
		markers: []string{"pyproject.toml", "setup.py"},
		servers: []LSPServerSpec{
			{Command: "pyright-langserver", Args: []string{"--stdio"}},
			{Command: "pylsp"},
		},
	},
	{
		id:      "rust",
		display: "Rust",
		extensions: map[string]string{
			".rs": "rust",
		},
		markers: []string{"Cargo.toml"},
		servers: []LSPServerSpec{{Command: "rust-analyzer"}},
	},
	{
		id:      "cpp",
		display: "C/C++",
		extensions: map[string]string{
			".c":   "c",
			".cc":  "cpp",
			".cpp": "cpp",
			".h":   "cpp",
			".hpp": "cpp",
		},
		markers: []string{"compile_commands.json", "compile_flags.txt", ".clangd"},
		servers: []LSPServerSpec{{Command: "clangd"}},
	},
}

type lspServerNotFoundError struct {
	language string
	commands []string
}

func (e *lspServerNotFoundError) Error() string {
	if len(e.commands) == 1 {
		return fmt.Sprintf("Language server for %s is not installed: %s was not found on PATH. Install %s or configure LSPManager.OverrideServer.", e.language, e.commands[0], e.commands[0])
	}
	return fmt.Sprintf("Language server for %s is not installed: none of %s was found on PATH. Install one of these servers or configure LSPManager.OverrideServer.", e.language, strings.Join(e.commands, ", "))
}

func detectLSPLanguage(path string) (*lspLanguageInfo, string, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	for _, info := range lspLanguages {
		if languageID, ok := info.extensions[ext]; ok {
			return info, languageID, true
		}
	}
	return nil, "", false
}

func normalizeLSPRoot(root string) string {
	if strings.TrimSpace(root) == "" {
		if wd, err := os.Getwd(); err == nil {
			root = wd
		} else {
			root = "."
		}
	}
	if abs, err := filepath.Abs(root); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(root)
}

func findAnyMarkerDir(startDir string, markers ...string) (string, bool) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		dir = filepath.Clean(startDir)
	}
	for {
		for _, marker := range markers {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func (m *LSPManager) clientForFile(ctx context.Context, absPath, workspaceDir string) (*lspClient, string, *lspLanguageInfo, string, error) {
	info, languageID, ok := detectLSPLanguage(absPath)
	if !ok {
		return nil, "", nil, "", fmt.Errorf("no language server mapping for file extension %q", filepath.Ext(absPath))
	}
	workspaceRoot := normalizeLSPRoot(workspaceDir)
	rootDir := workspaceRoot
	startDir := filepath.Dir(absPath)
	if len(info.markers) > 0 {
		if markerRoot, found := findAnyMarkerDir(startDir, info.markers...); found {
			rootDir = markerRoot
		}
	}
	client, err := m.clientForLanguage(ctx, info, rootDir)
	return client, rootDir, info, languageID, err
}

func (m *LSPManager) clientForLanguage(ctx context.Context, info *lspLanguageInfo, rootDir string) (*lspClient, error) {
	if m == nil {
		return nil, errors.New("LSP manager is nil")
	}
	if info == nil {
		return nil, errors.New("language is unknown")
	}
	rootDir = normalizeLSPRoot(rootDir)
	key := info.id + ":" + rootDir

	spec, err := m.resolveServerSpec(info, key)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.clients == nil {
		m.clients = make(map[string]*lspServerEntry)
	}
	if entry, ok := m.clients[key]; ok {
		m.mu.Unlock()
		select {
		case <-entry.ready:
			if entry.err != nil {
				return nil, entry.err
			}
			if entry.client == nil {
				return nil, errors.New("language server initialization failed")
			}
			select {
			case <-entry.client.done:
				return nil, errors.New("language server process has exited")
			default:
			}
			return entry.client, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	entry := &lspServerEntry{ready: make(chan struct{})}
	m.clients[key] = entry
	m.mu.Unlock()

	client, startErr := startLSPClient(spec, rootDir)
	if startErr == nil {
		startErr = client.initialize(ctx, rootDir)
	}
	if startErr != nil && client != nil {
		client.close()
	}

	m.mu.Lock()
	registered := m.clients[key] == entry
	entry.client = client
	entry.err = startErr
	if startErr != nil && registered {
		delete(m.clients, key)
	}
	if startErr == nil && !registered {
		entry.err = errors.New("LSP manager was closed while the language server was starting")
	}
	m.mu.Unlock()
	close(entry.ready)

	if startErr == nil && !registered && client != nil {
		client.close()
	}
	if startErr != nil {
		return nil, startErr
	}
	if !registered {
		return nil, entry.err
	}
	return client, nil
}

func (m *LSPManager) resolveServerSpec(info *lspLanguageInfo, key string) (LSPServerSpec, error) {
	m.mu.Lock()
	overrides := make(map[string]LSPServerSpec, len(m.OverrideServer))
	for k, v := range m.OverrideServer {
		overrides[k] = v
	}
	m.mu.Unlock()

	if spec, ok := overrides[key]; ok {
		return spec, validateLSPServerSpec(info, spec)
	}
	if spec, ok := overrides[info.id]; ok {
		return spec, validateLSPServerSpec(info, spec)
	}

	commands := make([]string, 0, len(info.servers))
	for _, spec := range info.servers {
		commands = append(commands, spec.Command)
		if spec.Command != "" {
			if _, err := exec.LookPath(spec.Command); err == nil {
				return spec, nil
			}
		}
	}
	return LSPServerSpec{}, &lspServerNotFoundError{language: info.display, commands: commands}
}

func validateLSPServerSpec(info *lspLanguageInfo, spec LSPServerSpec) error {
	if strings.TrimSpace(spec.Command) == "" {
		return fmt.Errorf("language server override for %s has an empty command", info.display)
	}
	if _, err := exec.LookPath(spec.Command); err != nil {
		return &lspServerNotFoundError{language: info.display, commands: []string{spec.Command}}
	}
	return nil
}

// CloseAll shuts down every cached language server. Servers still in the
// process of starting are closed by their startup path once initialization ends.
func (m *LSPManager) CloseAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	entries := make([]*lspServerEntry, 0, len(m.clients))
	for _, entry := range m.clients {
		entries = append(entries, entry)
	}
	m.clients = make(map[string]*lspServerEntry)
	m.mu.Unlock()

	for _, entry := range entries {
		select {
		case <-entry.ready:
			if entry.client != nil {
				entry.client.close()
			}
		default:
			// The initializer checks whether its entry is still registered and
			// closes the process itself if CloseAll removed it during startup.
		}
	}
}

type synchronizedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.buf.Len() > maxLSPServerStderr {
		tail := append([]byte(nil), b.buf.Bytes()[b.buf.Len()-maxLSPServerStderr:]...)
		b.buf.Reset()
		_, _ = b.buf.Write(tail)
	}
	return n, err
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type lspDocumentState struct {
	version int
	text    string
}

type lspDiagnostic struct {
	Range    lspRange `json:"range"`
	Severity int      `json:"severity"`
	Source   string   `json:"source"`
	Message  string   `json:"message"`
}

type lspDiagnosticsState struct {
	version     *int
	diagnostics []lspDiagnostic
	seq         uint64
}

type lspServerCapabilities struct {
	DiagnosticProvider json.RawMessage `json:"diagnosticProvider"`
}

type lspClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *synchronizedBuffer
	done   chan struct{}

	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan lspPendingReply
	nextID    atomic.Int64

	docsMu sync.Mutex
	docs   map[string]lspDocumentState

	diagMu       sync.Mutex
	diagnostics  map[string]lspDiagnosticsState
	diagNotify   map[string]chan struct{}
	diagSeq      uint64
	capabilities lspServerCapabilities

	closing   atomic.Bool
	closeOnce sync.Once
}

type lspPendingReply struct {
	message lspWireMessage
	err     error
}

type lspWireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *lspRPCError    `json:"error,omitempty"`
}

type lspRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *lspRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("LSP error %d: %s", e.Code, e.Message)
}

func startLSPClient(spec LSPServerSpec, rootDir string) (*lspClient, error) {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = rootDir
	cmd.Env = shellEnv()
	configureProcGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &synchronizedBuffer{}
	cmd.Stderr = stderr

	client := &lspClient{
		cmd:         cmd,
		stdin:       stdin,
		stderr:      stderr,
		done:        make(chan struct{}),
		pending:     make(map[string]chan lspPendingReply),
		docs:        make(map[string]lspDocumentState),
		diagnostics: make(map[string]lspDiagnosticsState),
		diagNotify:  make(map[string]chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start language server %q: %w", spec.Command, err)
	}
	go client.readLoop(stdout)
	return client, nil
}

func (c *lspClient) initialize(ctx context.Context, rootDir string) error {
	rootURI := fileURLForPath(rootDir)
	params := map[string]any{
		"processId": os.Getpid(),
		"rootPath":  rootDir,
		"rootUri":   rootURI,
		"workspaceFolders": []map[string]string{
			{"uri": rootURI, "name": filepath.Base(rootDir)},
		},
		"clientInfo": map[string]string{"name": "pxs"},
		"capabilities": map[string]any{
			"workspace": map[string]any{
				"workspaceFolders": true,
				"configuration":    true,
				"symbol":           map[string]any{},
			},
			"textDocument": map[string]any{
				"definition":         map[string]any{"linkSupport": true},
				"implementation":     map[string]any{"linkSupport": true},
				"references":         map[string]any{},
				"rename":             map[string]any{},
				"diagnostic":         map[string]any{},
				"publishDiagnostics": map[string]any{"relatedInformation": true},
				"hover":              map[string]any{"contentFormat": []string{"markdown", "plaintext"}},
				"documentSymbol": map[string]any{
					"hierarchicalDocumentSymbolSupport": true,
				},
				"synchronization": map[string]any{
					"didSave": false,
					"change":  1, // full document sync
				},
			},
		},
	}
	var initResult struct {
		Capabilities lspServerCapabilities `json:"capabilities"`
	}
	if err := c.call(ctx, "initialize", params, &initResult); err != nil {
		if stderr := strings.TrimSpace(c.stderr.String()); stderr != "" {
			return fmt.Errorf("initialize failed: %w (server stderr: %s)", err, stderr)
		}
		return fmt.Errorf("initialize failed: %w", err)
	}
	c.capabilities = initResult.Capabilities
	if err := c.notify("initialized", map[string]any{}); err != nil {
		return fmt.Errorf("initialized notification failed: %w", err)
	}
	return nil
}

func (c *lspClient) call(ctx context.Context, method string, params any, out any) error {
	return c.callInternal(ctx, method, params, out, false)
}

func (c *lspClient) callInternal(ctx context.Context, method string, params any, out any, internal bool) error {
	if !internal && c.closing.Load() {
		return errors.New("language server is shutting down")
	}
	select {
	case <-c.done:
		return errors.New("language server process has exited")
	default:
	}

	id := c.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	replyCh := make(chan lspPendingReply, 1)
	c.pendingMu.Lock()
	c.pending[key] = replyCh
	c.pendingMu.Unlock()
	removePending := func() {
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
	}

	request := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	if err := c.writeJSON(request); err != nil {
		removePending()
		return err
	}

	select {
	case reply := <-replyCh:
		if reply.err != nil {
			return reply.err
		}
		if reply.message.Error != nil {
			return reply.message.Error
		}
		if out != nil && len(bytes.TrimSpace(reply.message.Result)) > 0 && string(bytes.TrimSpace(reply.message.Result)) != "null" {
			if err := json.Unmarshal(reply.message.Result, out); err != nil {
				return fmt.Errorf("decode %s response: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		removePending()
		_ = c.notify("$/cancelRequest", map[string]any{"id": id})
		return ctx.Err()
	case <-c.done:
		removePending()
		return errors.New("language server process exited")
	}
}

func (c *lspClient) notify(method string, params any) error {
	return c.notifyInternal(method, params, false)
}

func (c *lspClient) notifyInternal(method string, params any, internal bool) error {
	if !internal && c.closing.Load() {
		return errors.New("language server is shutting down")
	}
	notification := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{JSONRPC: "2.0", Method: method, Params: params}
	return c.writeJSON(notification)
}

func (c *lspClient) writeJSON(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdin == nil {
		return errors.New("language server stdin is closed")
	}
	return writeLSPFrame(c.stdin, v)
}

func (c *lspClient) readLoop(stdout io.Reader) {
	reader := bufio.NewReaderSize(stdout, 64*1024)
	var readErr error
	for {
		body, err := readLSPFrame(reader)
		if err != nil {
			readErr = err
			break
		}
		var msg lspWireMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		c.handleMessage(msg)
	}
	if readErr == nil {
		readErr = io.EOF
	}
	c.failPending(fmt.Errorf("language server connection closed: %w", readErr))
	waitErr := c.cmd.Wait()
	if waitErr != nil {
		c.failPending(fmt.Errorf("language server exited: %w", waitErr))
	}
	close(c.done)
}

func (c *lspClient) handleMessage(msg lspWireMessage) {
	if msg.Method == "" {
		if len(msg.ID) == 0 {
			return
		}
		key := strings.TrimSpace(string(msg.ID))
		c.pendingMu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- lspPendingReply{message: msg}
		}
		return
	}

	// A server-initiated request has both method and id. Answer promptly so
	// servers that use workspace/configuration or dynamic registration do not stall.
	if len(msg.ID) > 0 {
		c.respondToServerRequest(msg)
		return
	}
	if msg.Method == "textDocument/publishDiagnostics" {
		c.storePublishedDiagnostics(msg.Params)
	}
}

func (c *lspClient) storePublishedDiagnostics(raw json.RawMessage) {
	var params struct {
		URI         string          `json:"uri"`
		Version     *int            `json:"version"`
		Diagnostics []lspDiagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(raw, &params); err != nil || strings.TrimSpace(params.URI) == "" {
		return
	}
	c.diagMu.Lock()
	c.diagSeq++
	seq := c.diagSeq
	c.diagnostics[params.URI] = lspDiagnosticsState{
		version:     params.Version,
		diagnostics: append([]lspDiagnostic(nil), params.Diagnostics...),
		seq:         seq,
	}
	ch := c.diagNotify[params.URI]
	if ch == nil {
		ch = make(chan struct{})
	} else {
		close(ch)
	}
	c.diagNotify[params.URI] = make(chan struct{})
	c.diagMu.Unlock()
}

func (c *lspClient) diagnosticSequence() uint64 {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	return c.diagSeq
}

func (c *lspClient) waitForPublishedDiagnostics(ctx context.Context, uri string, afterSeq uint64, version int) (lspDiagnosticsState, bool) {
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		c.diagMu.Lock()
		state, ok := c.diagnostics[uri]
		fresh := ok && state.seq > afterSeq && (state.version == nil || version <= 0 || *state.version == version)
		ch := c.diagNotify[uri]
		if ch == nil {
			ch = make(chan struct{})
			c.diagNotify[uri] = ch
		}
		c.diagMu.Unlock()
		if fresh {
			return state, true
		}
		select {
		case <-ch:
			continue
		case <-timer.C:
			return state, false
		case <-ctx.Done():
			return state, false
		case <-c.done:
			return state, false
		}
	}
}

func (c *lspClient) supportsPullDiagnostics() bool {
	trimmed := bytes.TrimSpace(c.capabilities.DiagnosticProvider)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("false"))
}

func (c *lspClient) pullDiagnostics(ctx context.Context, uri string) ([]lspDiagnostic, error) {
	pullCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var report struct {
		Kind  string          `json:"kind"`
		Items []lspDiagnostic `json:"items"`
	}
	if err := c.call(pullCtx, "textDocument/diagnostic", map[string]any{
		"textDocument": map[string]string{"uri": uri},
	}, &report); err != nil {
		return nil, err
	}
	return report.Items, nil
}

func (c *lspClient) respondToServerRequest(msg lspWireMessage) {
	var result any
	var rpcErr *lspRPCError
	switch msg.Method {
	case "workspace/configuration":
		var params struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		result = make([]any, len(params.Items))
	case "workspace/workspaceFolders":
		// Most stdio servers receive workspace folders in initialize; this response
		// is only for the uncommon servers that ask the client later.
		result = []any{}
	case "client/registerCapability", "client/unregisterCapability", "window/workDoneProgress/create":
		result = nil
	default:
		rpcErr = &lspRPCError{Code: -32601, Message: "method not supported by pxs client"}
	}

	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
	}
	if rpcErr != nil {
		payload["error"] = rpcErr
	} else {
		payload["result"] = result
	}
	_ = c.writeJSON(payload)
}

func (c *lspClient) failPending(err error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[string]chan lspPendingReply)
	c.pendingMu.Unlock()
	for _, ch := range pending {
		ch <- lspPendingReply{err: err}
	}
}

func (c *lspClient) syncDocument(absPath, languageID string) error {
	_, err := c.syncDocumentVersion(absPath, languageID, false)
	return err
}

func (c *lspClient) syncDocumentForDiagnostics(absPath, languageID string) (int, error) {
	return c.syncDocumentVersion(absPath, languageID, true)
}

func (c *lspClient) syncDocumentVersion(absPath, languageID string, forceChange bool) (int, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return 0, err
	}
	if len(raw) > 10*1024*1024 {
		return 0, fmt.Errorf("file is too large for LSP synchronization (%d bytes > 10MB)", len(raw))
	}
	text := string(raw)
	uri := fileURLForPath(absPath)

	c.docsMu.Lock()
	defer c.docsMu.Unlock()
	if doc, ok := c.docs[uri]; ok {
		if doc.text == text && !forceChange {
			return doc.version, nil
		}
		next := doc.version + 1
		params := map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": next},
			"contentChanges": []map[string]string{
				{"text": text},
			},
		}
		if err := c.notify("textDocument/didChange", params); err != nil {
			return 0, err
		}
		c.docs[uri] = lspDocumentState{version: next, text: text}
		return next, nil
	}

	params := map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": languageID,
			"version":    1,
			"text":       text,
		},
	}
	if err := c.notify("textDocument/didOpen", params); err != nil {
		return 0, err
	}
	c.docs[uri] = lspDocumentState{version: 1, text: text}
	return 1, nil
}

func (c *lspClient) close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.closing.Store(true)
		select {
		case <-c.done:
		default:
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			_ = c.callInternal(shutdownCtx, "shutdown", nil, nil, true)
			cancel()
			_ = c.notifyInternal("exit", nil, true)
		}

		c.writeMu.Lock()
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		c.writeMu.Unlock()

		select {
		case <-c.done:
			return
		case <-time.After(1200 * time.Millisecond):
		}
		killProcGroup(c.cmd)
		select {
		case <-c.done:
		case <-time.After(1500 * time.Millisecond):
		}
	})
}

func readLSPFrame(reader *bufio.Reader) ([]byte, error) {
	contentLength := -1
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if contentLength < 0 {
				return nil, errors.New("LSP frame missing Content-Length header")
			}
			break
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(parts[0]), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid LSP Content-Length %q", strings.TrimSpace(parts[1]))
			}
			if n > maxLSPMessageSize {
				return nil, fmt.Errorf("LSP message too large (%d bytes)", n)
			}
			contentLength = n
		}
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	return body, nil
}

func writeLSPFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var frame bytes.Buffer
	fmt.Fprintf(&frame, "Content-Length: %d\r\n\r\n", len(body))
	frame.Write(body)
	_, err = w.Write(frame.Bytes())
	return err
}

func fileURLForPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func pathFromFileURL(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("unsupported URI scheme %q", u.Scheme)
	}
	p := u.Path
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), nil
}

func inferWorkspaceLSP(workspaceDir string) (*lspLanguageInfo, string, bool) {
	root := normalizeLSPRoot(workspaceDir)
	for _, info := range lspLanguages {
		for _, marker := range info.markers {
			if _, err := os.Stat(filepath.Join(root, marker)); err == nil {
				return info, root, true
			}
		}
	}

	seen := make(map[string]bool)
	visited := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".hg", ".svn", "node_modules", "vendor", ".venv", "venv", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		visited++
		if visited > 1000 {
			return filepath.SkipAll
		}
		if info, _, ok := detectLSPLanguage(d.Name()); ok {
			seen[info.id] = true
		}
		return nil
	})
	for _, info := range lspLanguages {
		if seen[info.id] {
			return info, root, true
		}
	}
	return nil, root, false
}

// LSPTool exposes precise editor-quality code intelligence through local
// language servers while keeping all transport and process management in-process.
type LSPTool struct {
	Manager *LSPManager
}

type lspToolArgs struct {
	Operation string `json:"operation"`
	FilePath  string `json:"file_path"`
	Line      int    `json:"line"`
	Character int    `json:"character"`
	Query     string `json:"query"`
	NewName   string `json:"new_name"`
}

func (LSPTool) Name() string { return "LSP" }
func (LSPTool) Description() string {
	return "Query a warm local Language Server Protocol process for definitions, implementations, references, hover documentation, symbols, diagnostics, or rename previews. Read-only and precise; use file_path plus 1-based line/character for position-based operations. rename_preview lists edits but never applies them."
}
func (LSPTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"operation": {"type": "string", "enum": ["definition", "implementation", "references", "hover", "documentSymbol", "workspaceSymbol", "diagnostics", "rename_preview"], "description": "LSP operation to run"},
			"file_path": {"type": "string", "description": "Source file path (relative to workspace or absolute). Required except for workspaceSymbol, where it can optionally hint the workspace language."},
			"line": {"type": "integer", "description": "1-based line number (default 1)", "default": 1},
			"character": {"type": "integer", "description": "1-based character/column number (default 1)", "default": 1},
			"query": {"type": "string", "description": "Symbol query for workspaceSymbol"},
			"new_name": {"type": "string", "description": "Replacement symbol name required for rename_preview"}
		},
		"required": ["operation"]
	}`)
}
func (LSPTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (LSPTool) IsMutating(json.RawMessage) bool                      { return false }
func (LSPTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (LSPTool) Summarize(input json.RawMessage) string {
	var args lspToolArgs
	_ = json.Unmarshal(input, &args)
	if args.Operation == "workspaceSymbol" {
		return fmt.Sprintf("LSP(workspaceSymbol %q)", args.Query)
	}
	if args.FilePath != "" {
		return fmt.Sprintf("LSP(%s %s:%d:%d)", args.Operation, args.FilePath, maxInt(args.Line, 1), maxInt(args.Character, 1))
	}
	return fmt.Sprintf("LSP(%s)", args.Operation)
}

func (t LSPTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var args lspToolArgs
	if err := json.Unmarshal(input, &args); err != nil {
		return tool.Result{Output: "Error: invalid LSP input", IsError: true}
	}
	args.Operation = strings.TrimSpace(args.Operation)
	switch args.Operation {
	case "definition", "implementation", "references", "hover", "documentSymbol", "workspaceSymbol", "diagnostics", "rename_preview":
	default:
		return tool.Result{Output: fmt.Sprintf("Error: unsupported LSP operation %q", args.Operation), IsError: true}
	}
	if args.Line <= 0 {
		args.Line = 1
	}
	if args.Character <= 0 {
		args.Character = 1
	}
	if args.Operation != "workspaceSymbol" && strings.TrimSpace(args.FilePath) == "" {
		return tool.Result{Output: "Error: file_path is required for " + args.Operation, IsError: true}
	}
	if args.Operation == "workspaceSymbol" && strings.TrimSpace(args.Query) == "" {
		return tool.Result{Output: "Error: query is required for workspaceSymbol", IsError: true}
	}
	if args.Operation == "rename_preview" && strings.TrimSpace(args.NewName) == "" {
		return tool.Result{Output: "Error: new_name is required for rename_preview", IsError: true}
	}

	manager := t.Manager
	if manager == nil {
		manager = NewLSPManager()
	}
	workspaceRoot := normalizeLSPRoot(callCtx.WorkDir)
	opCtx, cancel := context.WithTimeout(ctx, lspOperationTimeout)
	defer cancel()

	if args.Operation == "workspaceSymbol" {
		return t.executeWorkspaceSymbol(opCtx, manager, workspaceRoot, args)
	}
	return t.executeDocumentOperation(opCtx, manager, callCtx, workspaceRoot, args)
}

func (t LSPTool) executeDocumentOperation(ctx context.Context, manager *LSPManager, callCtx tool.CallContext, workspaceRoot string, args lspToolArgs) tool.Result {
	absPath := resolvePath(workspaceRoot, args.FilePath)
	client, _, _, languageID, err := manager.clientForFile(ctx, absPath, workspaceRoot)
	if err != nil {
		return lspErrorResult(err)
	}
	if args.Operation == "diagnostics" {
		return executeLSPDiagnostics(ctx, client, absPath, languageID, workspaceRoot)
	}
	if err := client.syncDocument(absPath, languageID); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error synchronizing %s with language server: %v", args.FilePath, err), IsError: true}
	}

	uri := fileURLForPath(absPath)
	position := lspPosition{Line: args.Line - 1, Character: args.Character - 1}
	textDocument := map[string]string{"uri": uri}
	var method string
	var params any
	switch args.Operation {
	case "definition":
		method = "textDocument/definition"
		params = map[string]any{"textDocument": textDocument, "position": position}
	case "implementation":
		method = "textDocument/implementation"
		params = map[string]any{"textDocument": textDocument, "position": position}
	case "references":
		method = "textDocument/references"
		params = map[string]any{
			"textDocument": textDocument,
			"position":     position,
			"context":      map[string]bool{"includeDeclaration": true},
		}
	case "hover":
		method = "textDocument/hover"
		params = map[string]any{"textDocument": textDocument, "position": position}
	case "documentSymbol":
		method = "textDocument/documentSymbol"
		params = map[string]any{"textDocument": textDocument}
	case "rename_preview":
		method = "textDocument/rename"
		params = map[string]any{"textDocument": textDocument, "position": position, "newName": args.NewName}
	}

	var raw json.RawMessage
	if err := client.call(ctx, method, params, &raw); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error: LSP %s failed: %v", args.Operation, err), IsError: true}
	}

	switch args.Operation {
	case "definition", "implementation", "references":
		locations, err := decodeLSPLocations(raw)
		if err != nil {
			return tool.Result{Output: fmt.Sprintf("Error decoding LSP %s response: %v", args.Operation, err), IsError: true}
		}
		if len(locations) == 0 {
			switch args.Operation {
			case "implementation":
				return tool.Result{Output: "No implementations found."}
			default:
				return tool.Result{Output: "No " + args.Operation + " found."}
			}
		}
		title := "Definition"
		if args.Operation == "references" {
			title = "References"
		}
		if args.Operation == "implementation" {
			title = "Implementations"
		}
		return tool.Result{Output: formatLSPLocations(title, workspaceRoot, locations)}
	case "hover":
		return tool.Result{Output: formatLSPHover(raw, workspaceRoot, uri, position)}
	case "documentSymbol":
		symbols, err := decodeLSPSymbols(raw)
		if err != nil {
			return tool.Result{Output: fmt.Sprintf("Error decoding LSP documentSymbol response: %v", err), IsError: true}
		}
		return tool.Result{Output: formatLSPSymbols("Document symbols", workspaceRoot, symbols, uri)}
	case "rename_preview":
		edits, err := decodeLSPWorkspaceEdit(raw)
		if err != nil {
			return tool.Result{Output: fmt.Sprintf("Error decoding LSP rename response: %v", err), IsError: true}
		}
		return tool.Result{Output: formatLSPRenamePreview(workspaceRoot, args.NewName, edits)}
	}
	return tool.Result{Output: "Error: unreachable LSP operation", IsError: true}
}

func executeLSPDiagnostics(ctx context.Context, client *lspClient, absPath, languageID, workspaceRoot string) tool.Result {
	beforeSeq := client.diagnosticSequence()
	version, err := client.syncDocumentForDiagnostics(absPath, languageID)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error synchronizing %s with language server: %v", absPath, err), IsError: true}
	}
	uri := fileURLForPath(absPath)
	if client.supportsPullDiagnostics() {
		if diagnostics, err := client.pullDiagnostics(ctx, uri); err == nil {
			return tool.Result{Output: formatLSPDiagnostics(workspaceRoot, uri, diagnostics)}
		}
	}
	state, _ := client.waitForPublishedDiagnostics(ctx, uri, beforeSeq, version)
	return tool.Result{Output: formatLSPDiagnostics(workspaceRoot, uri, state.diagnostics)}
}

func formatLSPDiagnostics(workspaceRoot, uri string, diagnostics []lspDiagnostic) string {
	if len(diagnostics) == 0 {
		return "No diagnostics"
	}
	path, err := pathFromFileURL(uri)
	if err != nil {
		path = uri
	}
	display := displayPath(workspaceRoot, path)
	lines := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		severity := lspDiagnosticSeverityName(diagnostic.Severity)
		message := strings.Join(strings.Fields(diagnostic.Message), " ")
		if message == "" {
			message = "diagnostic"
		}
		source := ""
		if strings.TrimSpace(diagnostic.Source) != "" {
			source = " (" + strings.TrimSpace(diagnostic.Source) + ")"
		}
		lines = append(lines, fmt.Sprintf("%s:%d:%d %s %s%s",
			display,
			diagnostic.Range.Start.Line+1,
			diagnostic.Range.Start.Character+1,
			severity,
			message,
			source,
		))
	}
	return strings.Join(lines, "\n")
}

func lspDiagnosticSeverityName(severity int) string {
	switch severity {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "information"
	case 4:
		return "hint"
	default:
		return "diagnostic"
	}
}

type lspTextEdit struct {
	Range   lspRange `json:"range"`
	NewText string   `json:"newText"`
}

type lspWorkspaceTextEdit struct {
	URI  string
	Edit lspTextEdit
}

func decodeLSPWorkspaceEdit(raw json.RawMessage) ([]lspWorkspaceTextEdit, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var workspaceEdit struct {
		Changes         map[string][]lspTextEdit `json:"changes"`
		DocumentChanges []json.RawMessage        `json:"documentChanges"`
	}
	if err := json.Unmarshal(trimmed, &workspaceEdit); err != nil {
		return nil, err
	}
	edits := make([]lspWorkspaceTextEdit, 0)
	for uri, textEdits := range workspaceEdit.Changes {
		for _, edit := range textEdits {
			edits = append(edits, lspWorkspaceTextEdit{URI: uri, Edit: edit})
		}
	}
	for _, rawChange := range workspaceEdit.DocumentChanges {
		var documentEdit struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Edits []lspTextEdit `json:"edits"`
		}
		if err := json.Unmarshal(rawChange, &documentEdit); err != nil || documentEdit.TextDocument.URI == "" {
			continue
		}
		for _, edit := range documentEdit.Edits {
			edits = append(edits, lspWorkspaceTextEdit{URI: documentEdit.TextDocument.URI, Edit: edit})
		}
	}
	return edits, nil
}

func formatLSPRenamePreview(workspaceRoot, newName string, edits []lspWorkspaceTextEdit) string {
	if len(edits) == 0 {
		return "Rename preview: no edits."
	}
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].URI != edits[j].URI {
			return edits[i].URI < edits[j].URI
		}
		if edits[i].Edit.Range.Start.Line != edits[j].Edit.Range.Start.Line {
			return edits[i].Edit.Range.Start.Line < edits[j].Edit.Range.Start.Line
		}
		return edits[i].Edit.Range.Start.Character < edits[j].Edit.Range.Start.Character
	})

	grouped := make(map[string][]lspWorkspaceTextEdit)
	files := make([]string, 0)
	for _, edit := range edits {
		path, err := pathFromFileURL(edit.URI)
		if err != nil {
			path = edit.URI
		}
		display := displayPath(workspaceRoot, path)
		if _, ok := grouped[display]; !ok {
			files = append(files, display)
		}
		grouped[display] = append(grouped[display], edit)
	}
	sort.Strings(files)

	var sb strings.Builder
	editWord, fileWord := "edits", "files"
	if len(edits) == 1 {
		editWord = "edit"
	}
	if len(files) == 1 {
		fileWord = "file"
	}
	fmt.Fprintf(&sb, "Rename preview to %q (%d %s in %d %s):\n", newName, len(edits), editWord, len(files), fileWord)
	for _, display := range files {
		sb.WriteString(display)
		sb.WriteString(":\n")
		for _, edit := range grouped[display] {
			rng := edit.Edit.Range
			oldText := ""
			if path, err := pathFromFileURL(edit.URI); err == nil {
				oldText = sourceRangeText(path, rng)
			}
			fmt.Fprintf(&sb, "  %d:%d-%d:%d: ", rng.Start.Line+1, rng.Start.Character+1, rng.End.Line+1, rng.End.Character+1)
			if oldText != "" {
				fmt.Fprintf(&sb, "%q -> ", oldText)
			} else {
				sb.WriteString("-> ")
			}
			fmt.Fprintf(&sb, "%q\n", edit.Edit.NewText)
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func sourceRangeText(path string, rng lspRange) string {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 10*1024*1024 {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if rng.Start.Line < 0 || rng.Start.Line >= len(lines) || rng.End.Line < 0 || rng.End.Line >= len(lines) {
		return ""
	}
	if rng.Start.Line == rng.End.Line {
		runes := []rune(lines[rng.Start.Line])
		start := lspMinInt(rng.Start.Character, len(runes))
		end := lspMinInt(rng.End.Character, len(runes))
		if end < start {
			end = start
		}
		return string(runes[start:end])
	}
	selected := make([]string, 0, rng.End.Line-rng.Start.Line+1)
	for line := rng.Start.Line; line <= rng.End.Line; line++ {
		runes := []rune(lines[line])
		switch line {
		case rng.Start.Line:
			start := lspMinInt(rng.Start.Character, len(runes))
			selected = append(selected, string(runes[start:]))
		case rng.End.Line:
			end := lspMinInt(rng.End.Character, len(runes))
			selected = append(selected, string(runes[:end]))
		default:
			selected = append(selected, lines[line])
		}
	}
	return strings.Join(selected, "\n")
}

func lspMinInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (t LSPTool) executeWorkspaceSymbol(ctx context.Context, manager *LSPManager, workspaceRoot string, args lspToolArgs) tool.Result {
	var client *lspClient
	var err error
	if strings.TrimSpace(args.FilePath) != "" {
		absPath := resolvePath(workspaceRoot, args.FilePath)
		client, _, _, _, err = manager.clientForFile(ctx, absPath, workspaceRoot)
	} else {
		info, inferredRoot, ok := inferWorkspaceLSP(workspaceRoot)
		if !ok {
			return tool.Result{Output: "Error: file_path is required for workspaceSymbol because the workspace language could not be inferred", IsError: true}
		}
		client, err = manager.clientForLanguage(ctx, info, inferredRoot)
	}
	if err != nil {
		return lspErrorResult(err)
	}

	var raw json.RawMessage
	if err := client.call(ctx, "workspace/symbol", map[string]string{"query": args.Query}, &raw); err != nil {
		return tool.Result{Output: fmt.Sprintf("Error: LSP workspaceSymbol failed: %v", err), IsError: true}
	}
	symbols, err := decodeLSPSymbols(raw)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error decoding LSP workspaceSymbol response: %v", err), IsError: true}
	}
	return tool.Result{Output: formatLSPSymbols(fmt.Sprintf("Workspace symbols matching %q", args.Query), workspaceRoot, symbols, "")}
}

func lspErrorResult(err error) tool.Result {
	var missing *lspServerNotFoundError
	if errors.As(err, &missing) {
		return tool.Result{Output: missing.Error()}
	}
	return tool.Result{Output: "Error: " + err.Error(), IsError: true}
}

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type lspLocation struct {
	URI   string   `json:"uri"`
	Range lspRange `json:"range"`
}

func decodeLSPLocations(raw json.RawMessage) ([]lspLocation, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		locations := make([]lspLocation, 0, len(items))
		for _, item := range items {
			if loc, ok := decodeLSPLocationLike(item); ok {
				locations = append(locations, loc)
			}
		}
		return locations, nil
	}
	if loc, ok := decodeLSPLocationLike(trimmed); ok {
		return []lspLocation{loc}, nil
	}
	return nil, nil
}

func decodeLSPLocationLike(raw json.RawMessage) (lspLocation, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return lspLocation{}, false
	}
	uri := jsonString(obj["uri"])
	rangeRaw := obj["range"]
	if target := jsonString(obj["targetUri"]); target != "" {
		uri = target
		rangeRaw = obj["targetSelectionRange"]
		if len(rangeRaw) == 0 || string(bytes.TrimSpace(rangeRaw)) == "null" {
			rangeRaw = obj["targetRange"]
		}
	}
	if uri == "" || len(rangeRaw) == 0 {
		return lspLocation{}, false
	}
	var rng lspRange
	if err := json.Unmarshal(rangeRaw, &rng); err != nil {
		return lspLocation{}, false
	}
	return lspLocation{URI: uri, Range: rng}, true
}

func jsonString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func formatLSPLocations(title, workspaceRoot string, locations []lspLocation) string {
	const maxResults = 100
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (%d):\n", title, len(locations))
	cache := make(map[string][]string)
	for i, loc := range locations {
		if i >= maxResults {
			fmt.Fprintf(&sb, "... (%d more results)\n", len(locations)-maxResults)
			break
		}
		sb.WriteString(formatLSPLocationLine(workspaceRoot, loc, cache))
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n")
}

func formatLSPLocationLine(workspaceRoot string, loc lspLocation, cache map[string][]string) string {
	path, err := pathFromFileURL(loc.URI)
	if err != nil {
		path = loc.URI
	}
	display := displayPath(workspaceRoot, path)
	line := loc.Range.Start.Line + 1
	character := loc.Range.Start.Character + 1
	base := fmt.Sprintf("%s:%d:%d", display, line, character)
	if snippet := sourceLineSnippet(path, loc.Range.Start.Line, cache); snippet != "" {
		base += "  " + snippet
	}
	return base
}

func displayPath(workspaceRoot, path string) string {
	if filepath.IsAbs(path) {
		if rel, err := filepath.Rel(workspaceRoot, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
	}
	return path
}

func sourceLineSnippet(path string, zeroBasedLine int, cache map[string][]string) string {
	lines, ok := cache[path]
	if !ok {
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > 10*1024*1024 {
			cache[path] = nil
			return ""
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		lines = strings.Split(text, "\n")
		cache[path] = lines
	}
	if zeroBasedLine < 0 || zeroBasedLine >= len(lines) {
		return ""
	}
	snippet := strings.TrimSpace(lines[zeroBasedLine])
	runes := []rune(snippet)
	if len(runes) > 180 {
		snippet = string(runes[:177]) + "..."
	}
	return snippet
}

func formatLSPHover(raw json.RawMessage, workspaceRoot, uri string, fallback lspPosition) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "No hover information found."
	}
	var hover struct {
		Contents json.RawMessage `json:"contents"`
		Range    *lspRange       `json:"range"`
	}
	if err := json.Unmarshal(trimmed, &hover); err != nil {
		return "Error decoding LSP hover response: " + err.Error()
	}
	content := strings.TrimSpace(decodeLSPMarkup(hover.Contents))
	if content == "" {
		return "No hover information found."
	}
	pos := fallback
	if hover.Range != nil {
		pos = hover.Range.Start
	}
	loc := lspLocation{URI: uri, Range: lspRange{Start: pos, End: pos}}
	cache := make(map[string][]string)
	var sb strings.Builder
	sb.WriteString("Hover at ")
	sb.WriteString(formatLSPLocationLine(workspaceRoot, loc, cache))
	sb.WriteString(":\n\n")
	sb.WriteString(content)
	return sb.String()
}

func decodeLSPMarkup(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		return jsonString(trimmed)
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return ""
		}
		parts := make([]string, 0, len(items))
		for _, item := range items {
			if part := strings.TrimSpace(decodeLSPMarkup(item)); part != "" {
				parts = append(parts, part)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	var obj struct {
		Kind     string `json:"kind"`
		Value    string `json:"value"`
		Language string `json:"language"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return ""
	}
	return obj.Value
}

type lspWireSymbol struct {
	Name           string          `json:"name"`
	Detail         string          `json:"detail"`
	Kind           int             `json:"kind"`
	Range          *lspRange       `json:"range"`
	SelectionRange *lspRange       `json:"selectionRange"`
	Location       *lspLocation    `json:"location"`
	Children       []lspWireSymbol `json:"children"`
	ContainerName  string          `json:"containerName"`
}

func decodeLSPSymbols(raw json.RawMessage) ([]lspWireSymbol, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var symbols []lspWireSymbol
	if err := json.Unmarshal(trimmed, &symbols); err != nil {
		return nil, err
	}
	return symbols, nil
}

func formatLSPSymbols(title, workspaceRoot string, symbols []lspWireSymbol, fallbackURI string) string {
	if len(symbols) == 0 {
		return title + ": none found."
	}
	const maxResults = 200
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s:\n", title)
	cache := make(map[string][]string)
	count := 0
	truncated := false
	var walk func(items []lspWireSymbol, depth int)
	walk = func(items []lspWireSymbol, depth int) {
		for _, sym := range items {
			if count >= maxResults {
				truncated = true
				return
			}
			count++
			loc, ok := symbolLocation(sym, fallbackURI)
			if ok {
				indent := strings.Repeat("  ", depth+1)
				kind := lspSymbolKindName(sym.Kind)
				sb.WriteString(indent)
				sb.WriteString(kind)
				sb.WriteByte(' ')
				sb.WriteString(sym.Name)
				sb.WriteString(" at ")
				sb.WriteString(formatLSPLocationLine(workspaceRoot, loc, cache))
				if detail := compactSymbolDetail(sym.Detail); detail != "" {
					sb.WriteString(" — ")
					sb.WriteString(detail)
				}
				sb.WriteByte('\n')
			}
			if len(sym.Children) > 0 {
				walk(sym.Children, depth+1)
			}
		}
	}
	walk(symbols, 0)
	if truncated {
		sb.WriteString("... (truncated after 200 symbols)\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

func symbolLocation(sym lspWireSymbol, fallbackURI string) (lspLocation, bool) {
	if sym.Location != nil {
		return *sym.Location, true
	}
	rng := sym.Range
	if sym.SelectionRange != nil {
		rng = sym.SelectionRange
	}
	if rng != nil && fallbackURI != "" {
		return lspLocation{URI: fallbackURI, Range: *rng}, true
	}
	return lspLocation{}, false
}

func compactSymbolDetail(detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	runes := []rune(detail)
	if len(runes) > 90 {
		return string(runes[:87]) + "..."
	}
	return detail
}

func lspSymbolKindName(kind int) string {
	names := map[int]string{
		1: "file", 2: "module", 3: "namespace", 4: "package", 5: "class",
		6: "method", 7: "property", 8: "field", 9: "constructor", 10: "enum",
		11: "interface", 12: "function", 13: "variable", 14: "constant", 15: "string",
		16: "number", 17: "boolean", 18: "array", 19: "object", 20: "key",
		21: "null", 22: "enumMember", 23: "struct", 24: "event", 25: "operator",
		26: "typeParameter",
	}
	if name, ok := names[kind]; ok {
		return name
	}
	return "symbol"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
