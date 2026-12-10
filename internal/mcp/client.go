package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/tool"
)

const (
	defaultProtocolVersion = "2025-06-18"
	maxScanTokenBytes      = 16 * 1024 * 1024
	maxToolListPages       = 10
	defaultConnectTimeout  = 5 * time.Second
)

// ServerConfig describes a single MCP server entry under "mcpServers".
type ServerConfig struct {
	Command  string            `json:"command,omitempty"`
	Type     string            `json:"type,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	OAuth    *OAuthConfig      `json:"oauth,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

// Transport abstracts MCP JSON-RPC 2.0 request/notification delivery.
type Transport interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

type rpcResult struct {
	raw json.RawMessage
	err error
}

// LoadConfigs discovers and merges "mcpServers" definitions from user global and
// workspace config files in ascending precedence:
//  1. ~/.pxs/mcp.json (or $PXS_HOME/mcp.json)
//  2. <workDir>/.mcp.json
//  3. <workDir>/.pxs/mcp.json
func LoadConfigs(workDir string) map[string]ServerConfig {
	return loadConfigsWithExtraPaths(workDir, nil)
}

func loadConfigsWithExtraPaths(workDir string, extraPaths []string) map[string]ServerConfig {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}

	var paths []string
	if ud, err := config.HomeDataDir(); err == nil && ud != "" {
		paths = append(paths, filepath.Join(ud, "mcp.json"))
	}
	if absWork != "" {
		paths = append(paths,
			filepath.Join(absWork, ".mcp.json"),
			filepath.Join(absWork, ".pxs", "mcp.json"),
		)
	}
	paths = append(paths, extraPaths...)

	merged := make(map[string]ServerConfig)
	for _, p := range paths {
		mergeServerConfigFile(merged, p)
	}
	return filterServerConfigs(merged)
}

func mergeServerConfigFile(merged map[string]ServerConfig, path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var doc struct {
		MCPServers map[string]ServerConfig `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.MCPServers) == 0 {
		return
	}
	for name, cfg := range doc.MCPServers {
		merged[name] = expandServerConfig(cfg)
	}
}

func filterServerConfigs(merged map[string]ServerConfig) map[string]ServerConfig {
	out := make(map[string]ServerConfig, len(merged))
	for name, cfg := range merged {
		if cfg.Disabled {
			continue
		}
		if strings.TrimSpace(cfg.Command) == "" && strings.TrimSpace(cfg.URL) == "" {
			continue
		}
		out[name] = cfg
	}
	return out
}

func serverConfigPath(scope, workDir string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "user":
		home, err := config.HomeDataDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "mcp.json"), nil
	case "project":
		if strings.TrimSpace(workDir) == "" {
			return "", errors.New("workDir is required for project MCP config")
		}
		absWork, err := filepath.Abs(workDir)
		if err != nil {
			absWork = workDir
		}
		pxsPath := filepath.Join(absWork, ".pxs", "mcp.json")
		if _, err := os.Stat(pxsPath); err == nil {
			return pxsPath, nil
		}
		return filepath.Join(absWork, ".mcp.json"), nil
	default:
		return "", fmt.Errorf("unknown MCP scope %q (available: user, project)", scope)
	}
}

func readServerConfigDocument(path string) (map[string]json.RawMessage, map[string]ServerConfig, error) {
	doc := make(map[string]json.RawMessage)
	servers := make(map[string]ServerConfig)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return doc, servers, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return doc, servers, nil
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if rawServers, ok := doc["mcpServers"]; ok && len(bytes.TrimSpace(rawServers)) > 0 && string(bytes.TrimSpace(rawServers)) != "null" {
		if err := json.Unmarshal(rawServers, &servers); err != nil {
			return nil, nil, fmt.Errorf("parse mcpServers in %s: %w", path, err)
		}
	}
	return doc, servers, nil
}

func writeServerConfigDocument(path string, doc map[string]json.RawMessage, servers map[string]ServerConfig) error {
	rawServers, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	doc["mcpServers"] = rawServers
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicWriteFile(path, out, 0o600)
}

func atomicWriteFile(target string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".mcp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, perm)
	return os.Rename(tmpName, target)
}

// SaveServerConfig upserts one server into the user or project MCP config file.
// It returns the path written so CLI callers can display the exact target.
func SaveServerConfig(scope, workDir, name string, cfg ServerConfig) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("MCP server name must be non-empty")
	}
	if strings.TrimSpace(cfg.Command) == "" && strings.TrimSpace(cfg.URL) == "" {
		return "", fmt.Errorf("MCP server %q must define command or url", name)
	}
	path, err := serverConfigPath(scope, workDir)
	if err != nil {
		return "", err
	}
	doc, servers, err := readServerConfigDocument(path)
	if err != nil {
		return "", err
	}
	servers[name] = cfg
	if err := writeServerConfigDocument(path, doc, servers); err != nil {
		return "", err
	}
	return path, nil
}

// RemoveServerConfig deletes one server from the target scope's MCP config file.
func RemoveServerConfig(scope, workDir, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("MCP server name must be non-empty")
	}
	path, err := serverConfigPath(scope, workDir)
	if err != nil {
		return "", err
	}
	doc, servers, err := readServerConfigDocument(path)
	if err != nil {
		return "", err
	}
	if _, ok := servers[name]; !ok {
		return "", fmt.Errorf("MCP server %q not found in %s", name, path)
	}
	delete(servers, name)
	if err := writeServerConfigDocument(path, doc, servers); err != nil {
		return "", err
	}
	return path, nil
}

func expandServerConfig(cfg ServerConfig) ServerConfig {
	out := ServerConfig{
		Command:  strings.TrimSpace(os.ExpandEnv(cfg.Command)),
		Type:     strings.TrimSpace(os.ExpandEnv(cfg.Type)),
		URL:      strings.TrimSpace(os.ExpandEnv(cfg.URL)),
		Disabled: cfg.Disabled,
	}
	if len(cfg.Args) > 0 {
		out.Args = make([]string, len(cfg.Args))
		for i, a := range cfg.Args {
			out.Args[i] = os.ExpandEnv(a)
		}
	}
	if len(cfg.Env) > 0 {
		out.Env = make(map[string]string, len(cfg.Env))
		for k, v := range cfg.Env {
			out.Env[k] = os.ExpandEnv(v)
		}
	}
	if len(cfg.Headers) > 0 {
		out.Headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			out.Headers[k] = os.ExpandEnv(v)
		}
	}
	if cfg.OAuth != nil {
		oauthCfg := *cfg.OAuth
		oauthCfg.Scopes = append([]string(nil), cfg.OAuth.Scopes...)
		out.OAuth = &oauthCfg
	}
	return out
}

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		rem := b.max - b.buf.Len()
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// StdioTransport communicates with an MCP subprocess using newline-delimited JSON-RPC 2.0.
type StdioTransport struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stderr    *boundedBuffer
	writeMu   sync.Mutex
	pendMu    sync.Mutex
	pending   map[int64]chan rpcResult
	nextID    atomic.Int64
	doneCh    chan struct{}
	reapDone  chan struct{}
	closeOnce sync.Once

	inboundCtx    context.Context
	inboundCancel context.CancelFunc
	handlerMu     sync.RWMutex
	handler       serverMessageHandler
}

// NewStdioTransport spawns an MCP server subprocess and begins reading JSON-RPC frames.
func NewStdioTransport(ctx context.Context, workDir string, cfg ServerConfig) (*StdioTransport, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("mcp stdio command is empty")
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = mergedEnv(cfg.Env)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp stdout pipe: %w", err)
	}
	stderr := &boundedBuffer{max: 4096}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp start %q: %w", cfg.Command, err)
	}

	inboundCtx, inboundCancel := context.WithCancel(context.Background())
	st := &StdioTransport{
		cmd:           cmd,
		stdin:         stdin,
		stderr:        stderr,
		pending:       make(map[int64]chan rpcResult),
		doneCh:        make(chan struct{}),
		reapDone:      make(chan struct{}),
		inboundCtx:    inboundCtx,
		inboundCancel: inboundCancel,
	}

	go st.readLoop(stdout)

	// Guard against immediate startup failure if ctx is already cancelled before first Call.
	if ctx.Err() != nil {
		_ = st.Close()
		return nil, ctx.Err()
	}
	return st, nil
}

func (st *StdioTransport) SetServerMessageHandler(handler serverMessageHandler) {
	st.handlerMu.Lock()
	st.handler = handler
	st.handlerMu.Unlock()
}

func (st *StdioTransport) serverMessageHandler() serverMessageHandler {
	st.handlerMu.RLock()
	defer st.handlerMu.RUnlock()
	return st.handler
}

func (st *StdioTransport) dispatchServerMessage(env rpcEnvelope) {
	handler := st.serverMessageHandler()
	if handler == nil {
		return
	}
	if env.ID == nil && env.Method != "notifications/tools/list_changed" && env.Method != "notifications/resources/list_changed" && env.Method != "notifications/prompts/list_changed" {
		_, _ = handler(st.inboundCtx, env)
		return
	}
	go func() {
		result, rpcErr := handler(st.inboundCtx, env)
		if env.ID == nil {
			return
		}
		resp := rpcEnvelope{JSONRPC: "2.0", ID: env.ID}
		if rpcErr != nil {
			resp.Error = rpcErr
		} else {
			if len(result) == 0 {
				result = json.RawMessage(`{}`)
			}
			resp.Result = result
		}
		_ = st.writeFrame(resp)
	}()
}

func (st *StdioTransport) readLoop(stdout io.Reader) {
	defer func() {
		st.inboundCancel()
		_ = st.cmd.Wait()
		close(st.reapDone)
	}()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), maxScanTokenBytes)

	var scanErr error
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var env rpcEnvelope
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.Method != "" {
			st.dispatchServerMessage(env)
			continue
		}
		if env.ID == nil {
			continue
		}
		responseID, ok := rpcNumericID(env.ID)
		if !ok {
			continue
		}
		st.pendMu.Lock()
		ch, ok := st.pending[responseID]
		if ok {
			delete(st.pending, responseID)
		}
		st.pendMu.Unlock()
		if !ok {
			continue
		}
		if env.Error != nil {
			ch <- rpcResult{err: env.Error}
		} else {
			ch <- rpcResult{raw: env.Result}
		}
	}
	scanErr = sc.Err()

	closeErr := errors.New("mcp stdio transport closed")
	if scanErr != nil {
		closeErr = fmt.Errorf("mcp stdio read: %w", scanErr)
	}
	if se := st.stderr.String(); se != "" {
		closeErr = fmt.Errorf("%s (stderr: %s)", closeErr.Error(), se)
	}

	st.pendMu.Lock()
	close(st.doneCh)
	for id, ch := range st.pending {
		delete(st.pending, id)
		ch <- rpcResult{err: closeErr}
	}
	st.pendMu.Unlock()
}

func (st *StdioTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := st.nextID.Add(1)
	ch := make(chan rpcResult, 1)

	st.pendMu.Lock()
	select {
	case <-st.doneCh:
		st.pendMu.Unlock()
		errMsg := "mcp stdio transport closed"
		if se := st.stderr.String(); se != "" {
			errMsg += " (stderr: " + se + ")"
		}
		return nil, errors.New(errMsg)
	default:
		st.pending[id] = ch
		st.pendMu.Unlock()
	}

	env := rpcEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := st.writeFrame(env); err != nil {
		st.pendMu.Lock()
		delete(st.pending, id)
		st.pendMu.Unlock()
		return nil, err
	}

	select {
	case res := <-ch:
		return res.raw, res.err
	case <-ctx.Done():
		st.pendMu.Lock()
		delete(st.pending, id)
		st.pendMu.Unlock()
		return nil, ctx.Err()
	}
}

func (st *StdioTransport) Notify(_ context.Context, method string, params any) error {
	env := rpcEnvelope{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return st.writeFrame(env)
}

func (st *StdioTransport) writeFrame(env rpcEnvelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	_, err = st.stdin.Write(raw)
	return err
}

func (st *StdioTransport) Close() error {
	st.closeOnce.Do(func() {
		st.inboundCancel()
		_ = st.stdin.Close()
		select {
		case <-st.reapDone:
		case <-time.After(150 * time.Millisecond):
			if st.cmd.Process != nil {
				_ = st.cmd.Process.Kill()
			}
			<-st.reapDone
		}
	})
	return nil
}

// HTTPTransport communicates with StreamableHTTP / JSON-RPC HTTP MCP servers.
type HTTPTransport struct {
	url       string
	headers   map[string]string
	client    *http.Client
	dataDir   string
	nextID    atomic.Int64
	sessMu    sync.RWMutex
	sessionID string
	authMu    sync.Mutex

	inboundCtx    context.Context
	inboundCancel context.CancelFunc
	handlerMu     sync.RWMutex
	handler       serverMessageHandler
	listenMu      sync.Mutex
	listenStarted bool
	closeOnce     sync.Once
}

type HTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("mcp http %d: %s", e.StatusCode, e.Body)
}

// NewHTTPTransport builds a StreamableHTTP MCP transport for cfg.URL.
func NewHTTPTransport(cfg ServerConfig, client *http.Client) *HTTPTransport {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	dataDir, _ := config.HomeDataDir()
	inboundCtx, inboundCancel := context.WithCancel(context.Background())
	return &HTTPTransport{
		url:           cfg.URL,
		headers:       cfg.Headers,
		client:        client,
		dataDir:       dataDir,
		inboundCtx:    inboundCtx,
		inboundCancel: inboundCancel,
	}
}

func (ht *HTTPTransport) SetServerMessageHandler(handler serverMessageHandler) {
	ht.handlerMu.Lock()
	ht.handler = handler
	ht.handlerMu.Unlock()
}

func (ht *HTTPTransport) serverMessageHandler() serverMessageHandler {
	ht.handlerMu.RLock()
	defer ht.handlerMu.RUnlock()
	return ht.handler
}

func (ht *HTTPTransport) dispatchServerMessage(env rpcEnvelope) {
	handler := ht.serverMessageHandler()
	if handler == nil {
		return
	}
	if env.ID == nil && env.Method != "notifications/tools/list_changed" && env.Method != "notifications/resources/list_changed" && env.Method != "notifications/prompts/list_changed" {
		_, _ = handler(ht.inboundCtx, env)
		return
	}
	go func() {
		result, rpcErr := handler(ht.inboundCtx, env)
		if env.ID == nil {
			return
		}
		respEnv := rpcEnvelope{JSONRPC: "2.0", ID: env.ID}
		if rpcErr != nil {
			respEnv.Error = rpcErr
		} else {
			if len(result) == 0 {
				result = json.RawMessage(`{}`)
			}
			respEnv.Result = result
		}
		postCtx, cancel := context.WithTimeout(ht.inboundCtx, 30*time.Second)
		defer cancel()
		resp, err := ht.doPost(postCtx, respEnv)
		if err == nil && resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
			_ = resp.Body.Close()
		}
	}()
}

func (ht *HTTPTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := ht.nextID.Add(1)
	env := rpcEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	resp, err := ht.doPost(ctx, env)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		ht.sessMu.Lock()
		ht.sessionID = sid
		ht.sessMu.Unlock()
	}

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	if method == "initialize" {
		ht.startServerStream()
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseSSEResponse(resp.Body, id, ht.dispatchServerMessage)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxScanTokenBytes))
	if err != nil {
		return nil, err
	}
	var out rpcEnvelope
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("mcp invalid json response: %w", err)
	}
	if out.Error != nil {
		return nil, out.Error
	}
	return out.Result, nil
}

func (ht *HTTPTransport) Notify(ctx context.Context, method string, params any) error {
	env := rpcEnvelope{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	resp, err := ht.doPost(ctx, env)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("mcp http notify %s: unexpected status %d", method, resp.StatusCode)
	}
	return nil
}

func (ht *HTTPTransport) Close() error {
	ht.closeOnce.Do(func() {
		ht.inboundCancel()
	})
	return nil
}

func (ht *HTTPTransport) startServerStream() {
	if ht.serverMessageHandler() == nil {
		return
	}
	ht.listenMu.Lock()
	if ht.listenStarted {
		ht.listenMu.Unlock()
		return
	}
	ht.listenStarted = true
	ht.listenMu.Unlock()
	go ht.serverStreamLoop()
}

func (ht *HTTPTransport) serverStreamLoop() {
	streamClient := *ht.client
	streamClient.Timeout = 0
	backoff := 200 * time.Millisecond
	for {
		if ht.inboundCtx.Err() != nil {
			return
		}
		req, err := http.NewRequestWithContext(ht.inboundCtx, http.MethodGet, ht.url, nil)
		if err != nil {
			return
		}
		req.Header.Set("Accept", "text/event-stream")
		for k, v := range ht.headers {
			req.Header.Set(k, v)
		}
		if !hasConfiguredAuthorizationHeader(ht.headers) {
			if accessToken := ht.oauthBearerToken(ht.inboundCtx); accessToken != "" {
				req.Header.Set("Authorization", "Bearer "+accessToken)
			}
		}
		ht.sessMu.RLock()
		sid := ht.sessionID
		ht.sessMu.RUnlock()
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}

		resp, err := streamClient.Do(req)
		if err != nil {
			if ht.inboundCtx.Err() != nil {
				return
			}
		} else {
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusBadRequest {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
				_ = resp.Body.Close()
				return
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				backoff = 200 * time.Millisecond
				_ = readServerSSEStream(resp.Body, ht.dispatchServerMessage)
				_ = resp.Body.Close()
			} else {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
				_ = resp.Body.Close()
			}
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ht.inboundCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
}

func readServerSSEStream(r io.Reader, dispatch func(rpcEnvelope)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxScanTokenBytes)
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" || payload == "[DONE]" {
			return
		}
		var env rpcEnvelope
		if json.Unmarshal([]byte(payload), &env) == nil && env.Method != "" && dispatch != nil {
			dispatch(env)
		}
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	return sc.Err()
}

func (ht *HTTPTransport) doPost(ctx context.Context, env rpcEnvelope) (*http.Response, error) {
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ht.url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range ht.headers {
		req.Header.Set(k, v)
	}
	if !hasConfiguredAuthorizationHeader(ht.headers) {
		if accessToken := ht.oauthBearerToken(ctx); accessToken != "" {
			req.Header.Set("Authorization", "Bearer "+accessToken)
		}
	}
	ht.sessMu.RLock()
	sid := ht.sessionID
	ht.sessMu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	return ht.client.Do(req)
}

func hasConfiguredAuthorizationHeader(headers map[string]string) bool {
	for k := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "Authorization") {
			return true
		}
	}
	return false
}

func (ht *HTTPTransport) oauthBearerToken(ctx context.Context) string {
	if ht.dataDir == "" || ht.url == "" {
		return ""
	}
	ht.authMu.Lock()
	defer ht.authMu.Unlock()

	tok, ok := LoadOAuthToken(ht.dataDir, ht.url)
	if !ok {
		return ""
	}
	if oauthTokenExpiring(tok) && tok.RefreshToken != "" {
		if refreshed, err := RefreshOAuthToken(ctx, ht.client, ht.dataDir, ht.url, tok); err == nil {
			tok = refreshed
		}
	}
	return tok.AccessToken
}

func oauthTokenExpiring(tok OAuthToken) bool {
	return !tok.ExpiresAt.IsZero() && !time.Now().Add(30*time.Second).Before(tok.ExpiresAt)
}

func parseSSEResponse(r io.Reader, wantID int64, dispatch func(rpcEnvelope)) (json.RawMessage, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxScanTokenBytes)

	var (
		dataLines []string
		fallback  *rpcEnvelope
	)

	handleEvent := func() (json.RawMessage, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" || payload == "[DONE]" {
			return nil, false, nil
		}
		var out rpcEnvelope
		if json.Unmarshal([]byte(payload), &out) != nil {
			return nil, false, nil
		}
		if out.Method != "" {
			if dispatch != nil {
				dispatch(out)
			}
			return nil, false, nil
		}
		if responseID, ok := rpcNumericID(out.ID); ok && responseID == wantID {
			if out.Error != nil {
				return nil, true, out.Error
			}
			return out.Result, true, nil
		}
		if out.Result != nil || out.Error != nil {
			cp := out
			fallback = &cp
		}
		return nil, false, nil
	}

	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if res, done, err := handleEvent(); done {
				return res, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if res, done, err := handleEvent(); done {
		return res, err
	}
	if fallback != nil {
		if fallback.Error != nil {
			return nil, fallback.Error
		}
		return fallback.Result, nil
	}
	return nil, errors.New("mcp sse response ended without matching JSON-RPC result")
}

// RemoteTool captures a single tool definition returned by MCP tools/list.
type RemoteTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint,omitempty"`
	} `json:"annotations,omitempty"`
}

// RemoteResource captures a single resource definition returned by MCP resources/list.
type RemoteResource struct {
	Server      string `json:"server"`
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// RemotePrompt captures a single prompt definition returned by MCP prompts/list.
type RemotePrompt struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Client wraps an initialized MCP session and exposes discovered tools, resources, and prompts.
type Client struct {
	serverName string

	mu               sync.RWMutex
	transport        Transport
	transportFactory func(context.Context) (Transport, error)
	generation       uint64
	reconnectMu      sync.Mutex

	manager    *Manager
	workDir    string
	extraIndex *tool.ExtraIndex
	refreshMu  sync.Mutex

	progressMu       sync.RWMutex
	progressEmitters map[string]func(string)
	progressSeq      atomic.Int64

	tools     []RemoteTool
	resources []RemoteResource
	prompts   []RemotePrompt
	logs      []string
}

// NewClient wraps an arbitrary Transport for an MCP server.
func NewClient(serverName string, transport Transport) *Client {
	return &Client{
		serverName:       serverName,
		transport:        transport,
		progressEmitters: make(map[string]func(string)),
	}
}

// Connect performs initialize -> notifications/initialized -> tools/list, then
// best-effort discovery of optional MCP resources and prompts.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.RLock()
	tr := c.transport
	c.mu.RUnlock()
	if tr == nil {
		return errors.New("mcp transport is closed")
	}
	c.attachServerMessageHandler(tr)
	if _, err := tr.Call(ctx, "initialize", c.initializeParams()); err != nil {
		return fmt.Errorf("mcp %s initialize: %w", c.serverName, err)
	}
	_ = tr.Notify(ctx, "notifications/initialized", map[string]any{})

	all, err := c.listTools(ctx)
	if err != nil {
		return err
	}

	var (
		resources []RemoteResource
		prompts   []RemotePrompt
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resources = c.listResources(ctx)
	}()
	go func() {
		defer wg.Done()
		prompts = c.listPrompts(ctx)
	}()
	wg.Wait()

	c.mu.Lock()
	c.tools = all
	c.resources = resources
	c.prompts = prompts
	c.mu.Unlock()
	return nil
}

func (c *Client) listTools(ctx context.Context) ([]RemoteTool, error) {
	var (
		cursor string
		all    []RemoteTool
	)
	for page := 0; page < maxToolListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("mcp %s tools/list: %w", c.serverName, err)
		}
		var listRes struct {
			Tools      []RemoteTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &listRes); err != nil {
			return nil, fmt.Errorf("mcp %s decode tools/list: %w", c.serverName, err)
		}
		all = append(all, listRes.Tools...)
		if listRes.NextCursor == "" {
			break
		}
		cursor = listRes.NextCursor
	}
	return all, nil
}

func (c *Client) listResources(ctx context.Context) []RemoteResource {
	var (
		cursor string
		out    []RemoteResource
	)
	for page := 0; page < maxToolListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "resources/list", params)
		if err != nil {
			return out
		}
		var listRes struct {
			Resources []struct {
				URI         string `json:"uri"`
				Name        string `json:"name"`
				Description string `json:"description"`
				MimeType    string `json:"mimeType"`
			} `json:"resources"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &listRes); err != nil {
			return out
		}
		for _, rr := range listRes.Resources {
			if strings.TrimSpace(rr.URI) == "" {
				continue
			}
			out = append(out, RemoteResource{
				Server:      c.serverName,
				URI:         rr.URI,
				Name:        rr.Name,
				Description: rr.Description,
				MimeType:    rr.MimeType,
			})
		}
		if listRes.NextCursor == "" {
			break
		}
		cursor = listRes.NextCursor
	}
	return out
}

func (c *Client) listPrompts(ctx context.Context) []RemotePrompt {
	var (
		cursor string
		out    []RemotePrompt
	)
	for page := 0; page < maxToolListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "prompts/list", params)
		if err != nil {
			return out
		}
		var listRes struct {
			Prompts []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"prompts"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &listRes); err != nil {
			return out
		}
		for _, rp := range listRes.Prompts {
			if strings.TrimSpace(rp.Name) == "" {
				continue
			}
			out = append(out, RemotePrompt{
				Server:      c.serverName,
				Name:        rp.Name,
				Description: rp.Description,
			})
		}
		if listRes.NextCursor == "" {
			break
		}
		cursor = listRes.NextCursor
	}
	return out
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.RLock()
	tr := c.transport
	factory := c.transportFactory
	gen := c.generation
	c.mu.RUnlock()
	if tr == nil {
		return nil, errors.New("mcp transport is closed")
	}

	raw, err := tr.Call(ctx, method, params)
	if err == nil || factory == nil || !isClosedPipeError(err) {
		return raw, err
	}
	return c.reconnectAndRetry(ctx, method, params, gen)
}

func isClosedPipeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "transport closed") ||
		strings.Contains(msg, "closed pipe") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "the pipe is being closed") ||
		strings.Contains(msg, "the pipe has been ended") ||
		strings.Contains(msg, "file already closed") ||
		strings.Contains(msg, "eof")
}

func (c *Client) reconnectAndRetry(ctx context.Context, method string, params any, oldGen uint64) (json.RawMessage, error) {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()

	c.mu.RLock()
	curGen := c.generation
	oldTr := c.transport
	factory := c.transportFactory
	c.mu.RUnlock()

	// Another concurrent call may already have completed the reconnect. Retry once
	// on that fresh transport instead of spawning another server process.
	if curGen != oldGen {
		if oldTr == nil {
			return nil, errors.New("mcp transport is closed")
		}
		return oldTr.Call(ctx, method, params)
	}
	if factory == nil {
		return nil, errors.New("mcp stdio reconnect unavailable")
	}

	newTr, err := factory(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp %s reconnect spawn: %w", c.serverName, err)
	}
	c.attachServerMessageHandler(newTr)
	if _, err := newTr.Call(ctx, "initialize", c.initializeParams()); err != nil {
		_ = newTr.Close()
		return nil, fmt.Errorf("mcp %s reconnect initialize: %w", c.serverName, err)
	}
	_ = newTr.Notify(ctx, "notifications/initialized", map[string]any{})

	c.mu.Lock()
	c.transport = newTr
	c.generation++
	c.mu.Unlock()
	if oldTr != nil {
		_ = oldTr.Close()
	}

	// Retry the original request exactly once after re-initialization.
	return newTr.Call(ctx, method, params)
}

// BridgedTools wraps every discovered remote MCP tool as a tool.Tool.
func (c *Client) BridgedTools() []*BridgedTool {
	c.mu.RLock()
	tools := append([]RemoteTool(nil), c.tools...)
	c.mu.RUnlock()
	out := make([]*BridgedTool, 0, len(tools))
	for _, rt := range tools {
		out = append(out, newBridgedTool(c.serverName, rt, c))
	}
	return out
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	tr := c.transport
	c.transport = nil
	c.mu.Unlock()
	if tr == nil {
		return nil
	}
	return tr.Close()
}

// BridgedTool adapts an MCP server tool to pxs's internal/tool.Tool interface.
type BridgedTool struct {
	serverName   string
	rawName      string
	name         string
	description  string
	inputSchema  json.RawMessage
	readOnlyHint bool
	client       *Client
}

func bridgedToolName(serverName, remoteName string) string {
	return "mcp__" + sanitizeIdent(serverName) + "__" + sanitizeIdent(remoteName)
}

func newBridgedTool(serverName string, def RemoteTool, cl *Client) *BridgedTool {
	schema := bytes.TrimSpace(def.InputSchema)
	var chk map[string]any
	if len(schema) == 0 || json.Unmarshal(schema, &chk) != nil {
		schema = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	desc := strings.TrimSpace(def.Description)
	if desc == "" {
		desc = def.Name
	}
	return &BridgedTool{
		serverName:   serverName,
		rawName:      def.Name,
		name:         bridgedToolName(serverName, def.Name),
		description:  fmt.Sprintf("[MCP:%s] %s", serverName, desc),
		inputSchema:  schema,
		readOnlyHint: def.Annotations.ReadOnlyHint,
		client:       cl,
	}
}

func (b *BridgedTool) Name() string                           { return b.name }
func (b *BridgedTool) Description() string                    { return b.description }
func (b *BridgedTool) InputSchema() json.RawMessage           { return b.inputSchema }
func (b *BridgedTool) IsConcurrencySafe(json.RawMessage) bool { return b.readOnlyHint }
func (b *BridgedTool) IsMutating(json.RawMessage) bool        { return !b.readOnlyHint }
func (b *BridgedTool) PreviewDiff(tool.CallContext, json.RawMessage) string {
	return ""
}

func (b *BridgedTool) Summarize(input json.RawMessage) string {
	preview := strings.TrimSpace(string(input))
	if preview == "" || preview == "null" {
		preview = "{}"
	}
	if len(preview) > 60 {
		preview = preview[:57] + "..."
	}
	return fmt.Sprintf("%s(%s)", b.name, preview)
}

func (b *BridgedTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	args := map[string]any{}
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) > 0 && string(trimmed) != "null" {
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return tool.Result{Output: fmt.Sprintf("invalid arguments JSON for %s: %v", b.name, err), IsError: true}
		}
	}

	progressToken := fmt.Sprintf("pxs-%s-%d", sanitizeIdent(b.serverName), b.client.progressSeq.Add(1))
	unregisterProgress := b.client.registerProgressEmitter(progressToken, callCtx.EmitProgress)
	defer unregisterProgress()

	raw, err := b.client.call(ctx, "tools/call", map[string]any{
		"name":      b.rawName,
		"arguments": args,
		"_meta": map[string]any{
			"progressToken": progressToken,
		},
	})
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("MCP %s error: %v", b.name, err), IsError: true}
	}

	var callRes struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text,omitempty"`
			MimeType string          `json:"mimeType,omitempty"`
			Data     string          `json:"data,omitempty"`
			Resource json.RawMessage `json:"resource,omitempty"`
		} `json:"content"`
		IsError bool `json:"isError,omitempty"`
	}
	if err := json.Unmarshal(raw, &callRes); err != nil {
		return tool.Result{Output: string(raw)}
	}

	var (
		parts  []string
		blocks []ir.ContentBlock
	)
	for _, block := range callRes.Content {
		if block.Type == "image" && block.Data != "" {
			blocks = append(blocks, ir.ImageBlock(block.MimeType, block.Data))
		}
		if block.Type == "text" {
			parts = append(parts, block.Text)
		} else {
			if bRaw, err := json.Marshal(block); err == nil {
				parts = append(parts, string(bRaw))
			}
		}
	}
	out := strings.Join(parts, "\n")
	if out == "" && len(raw) > 0 {
		out = string(raw)
	}
	return tool.Result{
		Output:  out,
		Blocks:  blocks,
		IsError: callRes.IsError,
	}
}

// ServerStatus reports a connected MCP server and its bridged tool names.
type ServerStatus struct {
	Name      string
	ToolNames []string
	LogLines  []string
}

// Manager owns active MCP client connections for a SessionEngine lifecycle.
type Manager struct {
	mu      sync.Mutex
	clients []*Client

	// ExtraConfigPaths are additional .mcp.json-format files loaded after the
	// standard user and project MCP configuration files.
	ExtraConfigPaths []string

	SamplingHandler       SamplingHandler
	ElicitationHandler    ElicitationHandler
	ProgressHandler       ProgressHandler
	ResourceUpdateHandler ResourceUpdateHandler

	resourceCacheMu sync.Mutex
	resourceCache   map[string]string
}

// Status returns a snapshot of currently connected MCP servers and their tools.
func (m *Manager) Status() []ServerStatus {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ServerStatus, 0, len(m.clients))
	for _, cl := range m.clients {
		var tnames []string
		for _, bt := range cl.BridgedTools() {
			tnames = append(tnames, bt.Name())
		}
		out = append(out, ServerStatus{
			Name:      cl.serverName,
			ToolNames: tnames,
			LogLines:  cl.logSnapshot(),
		})
	}
	return out
}

func (m *Manager) clientsSnapshot() []*Client {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*Client(nil), m.clients...)
}

func (c *Client) resourceSnapshot() []RemoteResource {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]RemoteResource(nil), c.resources...)
}

func (c *Client) promptSnapshot() []RemotePrompt {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]RemotePrompt(nil), c.prompts...)
}

// ListResources returns a deterministic snapshot of all resources exposed by connected servers.
func (m *Manager) ListResources() []RemoteResource {
	var out []RemoteResource
	for _, cl := range m.clientsSnapshot() {
		out = append(out, cl.resourceSnapshot()...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Server != out[j].Server {
			return out[i].Server < out[j].Server
		}
		return out[i].URI < out[j].URI
	})
	return out
}

// ListPrompts returns a deterministic snapshot of all prompts exposed by connected servers.
func (m *Manager) ListPrompts() []RemotePrompt {
	var out []RemotePrompt
	for _, cl := range m.clientsSnapshot() {
		out = append(out, cl.promptSnapshot()...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Server != out[j].Server {
			return out[i].Server < out[j].Server
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (m *Manager) findClient(serverName string) *Client {
	for _, cl := range m.clientsSnapshot() {
		if cl.serverName == serverName {
			return cl
		}
	}
	return nil
}

func splitMCPToolName(fullName string) (serverName, toolName string, ok bool) {
	fullName = strings.TrimSpace(fullName)
	if !strings.HasPrefix(fullName, "mcp__") {
		return "", "", false
	}
	rest := strings.TrimPrefix(fullName, "mcp__")
	idx := strings.Index(rest, "__")
	if idx <= 0 || idx+2 >= len(rest) {
		return "", "", false
	}
	return rest[:idx], rest[idx+2:], true
}

// CallTool invokes a connected MCP tool using its bridged mcp__server__tool name.
// Text content blocks are concatenated with newlines; the boolean return value is
// the MCP tool result's isError flag.
func (m *Manager) CallTool(ctx context.Context, fullName string, args json.RawMessage) (string, bool, error) {
	if m == nil {
		return "", false, errors.New("MCP manager is nil")
	}
	serverName, toolName, ok := splitMCPToolName(fullName)
	if !ok {
		return "", false, fmt.Errorf("invalid MCP tool name %q (expected mcp__server__tool)", strings.TrimSpace(fullName))
	}

	var client *Client
	remoteName := toolName
	for _, cl := range m.clientsSnapshot() {
		if cl.serverName != serverName && sanitizeIdent(cl.serverName) != serverName {
			continue
		}
		client = cl
		// If this tool was discovered, recover its original remote name (the
		// bridged name may have sanitized whitespace or punctuation).
		for _, bt := range cl.BridgedTools() {
			if bt.Name() == strings.TrimSpace(fullName) {
				remoteName = bt.rawName
				break
			}
		}
		break
	}
	if client == nil {
		return "", false, fmt.Errorf("MCP server %q is not connected", serverName)
	}

	arguments := make(map[string]any)
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) > 0 && string(trimmed) != "null" {
		if err := json.Unmarshal(trimmed, &arguments); err != nil {
			return "", false, fmt.Errorf("invalid arguments for %s: %w", fullName, err)
		}
		if arguments == nil {
			arguments = make(map[string]any)
		}
	}

	raw, err := client.call(ctx, "tools/call", map[string]any{
		"name":      remoteName,
		"arguments": arguments,
	})
	if err != nil {
		return "", false, err
	}
	var callRes struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text,omitempty"`
		} `json:"content"`
		IsError bool `json:"isError,omitempty"`
	}
	if err := json.Unmarshal(raw, &callRes); err != nil {
		return "", false, fmt.Errorf("decode tools/call response from %s: %w", fullName, err)
	}
	parts := make([]string, 0, len(callRes.Content))
	for _, block := range callRes.Content {
		if block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n"), callRes.IsError, nil
}

// ReadResource reads one MCP resource and returns concatenated text (or blob payload) contents.
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (string, error) {
	cl := m.findClient(serverName)
	if cl == nil {
		return "", fmt.Errorf("MCP server %q is not connected", serverName)
	}
	if cached, ok := m.cachedResource(serverName, uri); ok {
		return cached, nil
	}
	raw, err := cl.call(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return "", err
	}
	var res struct {
		Contents []struct {
			Text string `json:"text"`
			Blob string `json:"blob"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode resources/read response: %w", err)
	}
	var parts []string
	for _, content := range res.Contents {
		if content.Text != "" {
			parts = append(parts, content.Text)
		} else if content.Blob != "" {
			parts = append(parts, content.Blob)
		}
	}
	body := strings.Join(parts, "\n")
	m.storeCachedResource(serverName, uri, body)
	return body, nil
}

// GetPrompt invokes one MCP prompt and returns concatenated text from its messages.
func (m *Manager) GetPrompt(ctx context.Context, serverName, promptName, args string) (string, error) {
	cl := m.findClient(serverName)
	if cl == nil {
		return "", fmt.Errorf("MCP server %q is not connected", serverName)
	}
	params := map[string]any{"name": promptName}
	if args != "" {
		params["arguments"] = map[string]any{"input": args}
	}
	raw, err := cl.call(ctx, "prompts/get", params)
	if err != nil {
		return "", err
	}
	var res struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode prompts/get response: %w", err)
	}
	var parts []string
	for _, msg := range res.Messages {
		var single struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content, &single); err == nil && single.Text != "" {
			parts = append(parts, single.Text)
			continue
		}
		var multi []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content, &multi); err == nil {
			for _, block := range multi {
				if block.Text != "" {
					parts = append(parts, block.Text)
				}
			}
		}
	}
	return strings.Join(parts, "\n"), nil
}

func NewManager() *Manager {
	return &Manager{resourceCache: make(map[string]string)}
}

// ConnectAll discovers MCP servers from user and workspace configs, connects concurrently
// with a bounded timeout, and registers discovered tools deterministically into extraIdx.
func (m *Manager) ConnectAll(ctx context.Context, workDir string, extraIdx *tool.ExtraIndex) int {
	extraPaths := append([]string(nil), m.ExtraConfigPaths...)
	configs := loadConfigsWithExtraPaths(workDir, extraPaths)
	if len(configs) == 0 {
		return 0
	}

	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)

	type serverResult struct {
		client *Client
		tools  []*BridgedTool
	}
	results := make([]*serverResult, len(names))

	var wg sync.WaitGroup
	for i, name := range names {
		cfg := configs[name]
		wg.Add(1)
		go func(idx int, srvName string, sc ServerConfig) {
			defer wg.Done()
			sCtx, cancel := context.WithTimeout(ctx, defaultConnectTimeout)
			defer cancel()

			var (
				tr  Transport
				err error
			)
			var factory func(context.Context) (Transport, error)
			if sc.URL != "" {
				httpClient := &http.Client{Timeout: 60 * time.Second}
				cfgType := strings.ToLower(strings.TrimSpace(sc.Type))
				switch {
				case cfgType == "sse":
					tr = NewLegacySSETransport(sc, httpClient)
				case (cfgType == "" || cfgType == "http" || cfgType == "streamable-http" || cfgType == "streamablehttp") && legacySSEURL(sc.URL):
					tr = newAutoHTTPTransport(sc, httpClient)
				default:
					tr = NewHTTPTransport(sc, httpClient)
				}
			} else {
				factory = func(fctx context.Context) (Transport, error) {
					return NewStdioTransport(fctx, workDir, sc)
				}
				tr, err = factory(sCtx)
				if err != nil {
					return
				}
			}
			cl := NewClient(srvName, tr)
			cl.transportFactory = factory
			cl.manager = m
			cl.workDir = workDir
			cl.extraIndex = extraIdx
			if err := cl.Connect(sCtx); err != nil {
				_ = cl.Close()
				return
			}
			results[idx] = &serverResult{
				client: cl,
				tools:  cl.BridgedTools(),
			}
		}(i, name, cfg)
	}
	wg.Wait()

	count := 0
	m.mu.Lock()
	defer m.mu.Unlock()
	hasResources := false
	for _, sr := range results {
		if sr == nil {
			continue
		}
		m.clients = append(m.clients, sr.client)
		if len(sr.client.resourceSnapshot()) > 0 {
			hasResources = true
		}
		for _, bt := range sr.tools {
			if extraIdx != nil {
				extraIdx.Add(bt)
			}
			count++
		}
	}
	if hasResources && extraIdx != nil {
		extraIdx.Add(&listMCPResourcesTool{manager: m})
		extraIdx.Add(&readMCPResourceTool{manager: m})
		count += 2
	}
	return count
}

func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	clients := append([]*Client(nil), m.clients...)
	m.clients = nil
	m.mu.Unlock()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type listMCPResourcesTool struct {
	manager *Manager
}

func (t *listMCPResourcesTool) Name() string { return "ListMCPResources" }
func (t *listMCPResourcesTool) Description() string {
	return "List resources exposed by connected MCP servers."
}
func (t *listMCPResourcesTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (t *listMCPResourcesTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (t *listMCPResourcesTool) IsMutating(json.RawMessage) bool        { return false }
func (t *listMCPResourcesTool) Summarize(json.RawMessage) string       { return "ListMCPResources()" }
func (t *listMCPResourcesTool) PreviewDiff(tool.CallContext, json.RawMessage) string {
	return ""
}
func (t *listMCPResourcesTool) Execute(context.Context, tool.CallContext, json.RawMessage) tool.Result {
	resources := t.manager.ListResources()
	if len(resources) == 0 {
		return tool.Result{Output: "No MCP resources are currently exposed by connected servers."}
	}
	var sb strings.Builder
	for _, rr := range resources {
		label := rr.URI
		if rr.Name != "" {
			label = rr.Name + " (" + rr.URI + ")"
		}
		fmt.Fprintf(&sb, "- [%s] %s", rr.Server, label)
		if rr.MimeType != "" {
			fmt.Fprintf(&sb, " — %s", rr.MimeType)
		}
		if rr.Description != "" {
			fmt.Fprintf(&sb, ": %s", rr.Description)
		}
		sb.WriteByte('\n')
	}
	return tool.Result{Output: strings.TrimRight(sb.String(), "\n")}
}

type readMCPResourceTool struct {
	manager *Manager
}

func (t *readMCPResourceTool) Name() string { return "ReadMCPResource" }
func (t *readMCPResourceTool) Description() string {
	return "Read a resource from a connected MCP server by server name and URI."
}
func (t *readMCPResourceTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"server": {"type": "string", "description": "Connected MCP server name"},
			"uri": {"type": "string", "description": "MCP resource URI"}
		},
		"required": ["server", "uri"]
	}`)
}
func (t *readMCPResourceTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (t *readMCPResourceTool) IsMutating(json.RawMessage) bool        { return false }
func (t *readMCPResourceTool) Summarize(input json.RawMessage) string {
	var a struct {
		Server string `json:"server"`
		URI    string `json:"uri"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("ReadMCPResource(%s, %s)", a.Server, a.URI)
}
func (t *readMCPResourceTool) PreviewDiff(tool.CallContext, json.RawMessage) string {
	return ""
}
func (t *readMCPResourceTool) Execute(ctx context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Server     string `json:"server"`
		ServerName string `json:"serverName"`
		URI        string `json:"uri"`
	}
	if err := json.Unmarshal(input, &a); err != nil {
		return tool.Result{Output: "invalid arguments JSON: " + err.Error(), IsError: true}
	}
	server := strings.TrimSpace(a.Server)
	if server == "" {
		server = strings.TrimSpace(a.ServerName)
	}
	if server == "" || strings.TrimSpace(a.URI) == "" {
		return tool.Result{Output: "server and uri are required", IsError: true}
	}
	out, err := t.manager.ReadResource(ctx, server, a.URI)
	if err != nil {
		return tool.Result{Output: err.Error(), IsError: true}
	}
	return tool.Result{Output: out}
}

func sanitizeIdent(s string) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			sb.WriteRune(r)
		case unicode.IsSpace(r):
			sb.WriteByte('_')
		default:
			sb.WriteByte('_')
		}
	}
	if sb.Len() == 0 {
		return "tool"
	}
	return sb.String()
}

func mergedEnv(extra map[string]string) []string {
	env := os.Environ()
	if len(extra) == 0 {
		return env
	}
	out := make([]string, len(env), len(env)+len(extra))
	copy(out, env)
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}
