package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/proxystacksLab/pxs/internal/tool"
)

const (
	rpcInvalidParams  = -32602
	rpcInternalError  = -32603
	rpcMethodNotFound = -32601
	maxServerLogLines = 20
)

type SamplingContent struct {
	Type        string          `json:"type"`
	Text        string          `json:"text,omitempty"`
	Data        string          `json:"data,omitempty"`
	MimeType    string          `json:"mimeType,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
}

type SamplingMessage struct {
	Role    string          `json:"role"`
	Content SamplingContent `json:"content"`
}

type SamplingRequest struct {
	ServerName       string            `json:"-"`
	Messages         []SamplingMessage `json:"messages"`
	ModelPreferences json.RawMessage   `json:"modelPreferences,omitempty"`
	SystemPrompt     string            `json:"systemPrompt,omitempty"`
	IncludeContext   string            `json:"includeContext,omitempty"`
	Temperature      float64           `json:"temperature,omitempty"`
	MaxTokens        int               `json:"maxTokens,omitempty"`
	StopSequences    []string          `json:"stopSequences,omitempty"`
	Metadata         map[string]any    `json:"metadata,omitempty"`
}

type SamplingResult struct {
	Role       string          `json:"role"`
	Content    SamplingContent `json:"content"`
	Model      string          `json:"model"`
	StopReason string          `json:"stopReason,omitempty"`
}

type SamplingHandler func(ctx context.Context, req SamplingRequest) (SamplingResult, error)

type ElicitationHandler func(ctx context.Context, serverName, message string, schema json.RawMessage) (action string, content map[string]any, err error)

type ProgressNotification struct {
	ProgressToken any     `json:"progressToken,omitempty"`
	Progress      float64 `json:"progress,omitempty"`
	Total         float64 `json:"total,omitempty"`
	Message       string  `json:"message,omitempty"`
}

type ProgressHandler func(serverName string, progress ProgressNotification)

type ResourceUpdateHandler func(serverName, uri string)

type serverMessageHandler func(context.Context, rpcEnvelope) (json.RawMessage, *rpcError)

type serverMessageTransport interface {
	SetServerMessageHandler(serverMessageHandler)
}

func newRPCError(code int, message string) *rpcError {
	return &rpcError{Code: code, Message: message}
}

func rpcNumericID(v any) (int64, bool) {
	switch id := v.(type) {
	case float64:
		if id == float64(int64(id)) {
			return int64(id), true
		}
	case int64:
		return id, true
	case int:
		return int64(id), true
	case json.Number:
		if n, err := id.Int64(); err == nil {
			return n, true
		}
	}
	return 0, false
}

func progressTokenString(v any) string {
	switch tok := v.(type) {
	case nil:
		return ""
	case string:
		return tok
	case float64:
		if tok == float64(int64(tok)) {
			return fmt.Sprintf("%d", int64(tok))
		}
		return fmt.Sprintf("%v", tok)
	case json.Number:
		return tok.String()
	default:
		return fmt.Sprintf("%v", tok)
	}
}

func marshalRPCResult(v any) (json.RawMessage, *rpcError) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, newRPCError(rpcInternalError, err.Error())
	}
	return raw, nil
}

func decodeRPCParams(params any, out any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func initializeParams(capabilities map[string]any) map[string]any {
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	return map[string]any{
		"protocolVersion": defaultProtocolVersion,
		"capabilities":    capabilities,
		"clientInfo": map[string]any{
			"name":    "pxs",
			"version": "0.1.0",
		},
	}
}

func (c *Client) clientCapabilities() map[string]any {
	caps := map[string]any{
		"roots": map[string]any{"listChanged": true},
	}
	if c != nil && c.manager != nil {
		if c.manager.SamplingHandler != nil {
			caps["sampling"] = map[string]any{}
		}
		if c.manager.ElicitationHandler != nil {
			caps["elicitation"] = map[string]any{}
		}
	}
	return caps
}

func (c *Client) initializeParams() map[string]any {
	return initializeParams(c.clientCapabilities())
}

func (c *Client) attachServerMessageHandler(tr Transport) {
	if tr == nil {
		return
	}
	if st, ok := tr.(serverMessageTransport); ok {
		st.SetServerMessageHandler(c.handleServerMessage)
	}
}

func (c *Client) handleServerMessage(ctx context.Context, env rpcEnvelope) (json.RawMessage, *rpcError) {
	switch env.Method {
	case "ping":
		return marshalRPCResult(map[string]any{})
	case "roots/list":
		return c.handleRootsList()
	case "sampling/createMessage":
		return c.handleSamplingCreateMessage(ctx, env.Params)
	case "elicitation/create":
		return c.handleElicitationCreate(ctx, env.Params)
	}

	if strings.HasPrefix(env.Method, "notifications/") {
		c.handleServerNotification(ctx, env.Method, env.Params)
		if env.ID != nil {
			return marshalRPCResult(map[string]any{})
		}
		return nil, nil
	}
	return nil, newRPCError(rpcMethodNotFound, "method not found: "+env.Method)
}

func (c *Client) handleRootsList() (json.RawMessage, *rpcError) {
	workDir := c.workDir
	if strings.TrimSpace(workDir) == "" {
		workDir = "."
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) || name == "" {
		name = "workspace"
	}
	return marshalRPCResult(map[string]any{
		"roots": []map[string]any{{
			"uri":  fileURIForPath(abs),
			"name": name,
		}},
	})
}

func fileURIForPath(path string) string {
	slash := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && len(slash) >= 2 && slash[1] == ':' && !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func (c *Client) handleSamplingCreateMessage(ctx context.Context, params any) (json.RawMessage, *rpcError) {
	if c.manager == nil || c.manager.SamplingHandler == nil {
		return nil, newRPCError(rpcMethodNotFound, "sampling is not supported by this client")
	}
	var req SamplingRequest
	if err := decodeRPCParams(params, &req); err != nil {
		return nil, newRPCError(rpcInvalidParams, "invalid sampling/createMessage params: "+err.Error())
	}
	req.ServerName = c.serverName
	res, err := c.manager.SamplingHandler(ctx, req)
	if err != nil {
		return nil, newRPCError(rpcInternalError, err.Error())
	}
	if res.Role == "" {
		res.Role = "assistant"
	}
	return marshalRPCResult(res)
}

func (c *Client) handleElicitationCreate(ctx context.Context, params any) (json.RawMessage, *rpcError) {
	if c.manager == nil || c.manager.ElicitationHandler == nil {
		return nil, newRPCError(rpcMethodNotFound, "elicitation is not supported by this client")
	}
	var req struct {
		Message         string          `json:"message"`
		RequestedSchema json.RawMessage `json:"requestedSchema"`
		Schema          json.RawMessage `json:"schema"`
	}
	if err := decodeRPCParams(params, &req); err != nil {
		return nil, newRPCError(rpcInvalidParams, "invalid elicitation/create params: "+err.Error())
	}
	schema := req.RequestedSchema
	if len(schema) == 0 {
		schema = req.Schema
	}
	action, content, err := c.manager.ElicitationHandler(ctx, c.serverName, req.Message, schema)
	if err != nil {
		return nil, newRPCError(rpcInternalError, err.Error())
	}
	action = strings.ToLower(strings.TrimSpace(action))
	switch action {
	case "accept", "decline", "cancel":
	default:
		return nil, newRPCError(rpcInternalError, "elicitation handler returned invalid action "+fmt.Sprintf("%q", action))
	}
	result := map[string]any{"action": action}
	if action == "accept" && content != nil {
		result["content"] = content
	}
	return marshalRPCResult(result)
}

func (c *Client) handleServerNotification(ctx context.Context, method string, params any) {
	switch method {
	case "notifications/tools/list_changed":
		_ = c.refreshTools(ctx)
	case "notifications/resources/list_changed":
		_ = c.refreshResources(ctx)
	case "notifications/prompts/list_changed":
		_ = c.refreshPrompts(ctx)
	case "notifications/progress":
		var p ProgressNotification
		if err := decodeRPCParams(params, &p); err == nil {
			c.emitProgress(p)
		}
	case "notifications/message":
		var msg struct {
			Level  string `json:"level"`
			Logger string `json:"logger"`
			Data   any    `json:"data"`
		}
		if err := decodeRPCParams(params, &msg); err == nil {
			c.appendLog(formatServerLog(msg.Level, msg.Logger, msg.Data))
		}
	case "notifications/resources/updated":
		var updated struct {
			URI string `json:"uri"`
		}
		if err := decodeRPCParams(params, &updated); err == nil {
			if c.manager != nil {
				c.manager.invalidateResource(c.serverName, updated.URI)
				if c.manager.ResourceUpdateHandler != nil {
					c.manager.ResourceUpdateHandler(c.serverName, updated.URI)
				}
			}
		}
	}
}

func formatServerLog(level, logger string, data any) string {
	level = strings.TrimSpace(level)
	if level == "" {
		level = "info"
	}
	var payload string
	switch v := data.(type) {
	case nil:
		payload = ""
	case string:
		payload = v
	default:
		if raw, err := json.Marshal(v); err == nil {
			payload = string(raw)
		} else {
			payload = fmt.Sprintf("%v", v)
		}
	}
	if logger = strings.TrimSpace(logger); logger != "" {
		return fmt.Sprintf("[%s] [%s] %s", level, logger, payload)
	}
	return fmt.Sprintf("[%s] %s", level, payload)
}

func (c *Client) appendLog(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs = append(c.logs, line)
	if len(c.logs) > maxServerLogLines {
		c.logs = append([]string(nil), c.logs[len(c.logs)-maxServerLogLines:]...)
	}
}

func (c *Client) logSnapshot() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]string(nil), c.logs...)
}

func (c *Client) emitProgress(p ProgressNotification) {
	if c.manager != nil && c.manager.ProgressHandler != nil {
		c.manager.ProgressHandler(c.serverName, p)
	}
	token := progressTokenString(p.ProgressToken)
	if token == "" {
		return
	}
	c.progressMu.RLock()
	emit := c.progressEmitters[token]
	c.progressMu.RUnlock()
	if emit != nil {
		emit(formatProgressNotification(p))
	}
}

func formatProgressNotification(p ProgressNotification) string {
	msg := strings.TrimSpace(p.Message)
	if msg != "" {
		return msg
	}
	if p.Total > 0 {
		return fmt.Sprintf("progress %g/%g", p.Progress, p.Total)
	}
	return fmt.Sprintf("progress %g", p.Progress)
}

func (c *Client) registerProgressEmitter(token string, emit func(string)) func() {
	if token == "" || emit == nil {
		return func() {}
	}
	c.progressMu.Lock()
	c.progressEmitters[token] = emit
	c.progressMu.Unlock()
	return func() {
		c.progressMu.Lock()
		delete(c.progressEmitters, token)
		c.progressMu.Unlock()
	}
}

func (c *Client) refreshTools(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.mu.RLock()
	oldTools := append([]RemoteTool(nil), c.tools...)
	c.mu.RUnlock()
	oldNames := make(map[string]bool, len(oldTools))
	for _, rt := range oldTools {
		oldNames[bridgedToolName(c.serverName, rt.Name)] = true
	}

	tools, err := c.listTools(ctx)
	if err != nil {
		return err
	}
	newNames := make(map[string]bool, len(tools))
	for _, rt := range tools {
		newNames[bridgedToolName(c.serverName, rt.Name)] = true
	}

	c.mu.Lock()
	c.tools = tools
	c.mu.Unlock()

	if c.extraIndex != nil {
		for name := range oldNames {
			if !newNames[name] {
				c.extraIndex.Remove(name)
			}
		}
		for _, rt := range tools {
			c.extraIndex.Replace(newBridgedTool(c.serverName, rt, c))
		}
	}
	return nil
}

func (c *Client) refreshResources(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	resources := c.listResources(ctx)
	c.mu.Lock()
	c.resources = resources
	c.mu.Unlock()
	if c.manager != nil {
		c.manager.syncResourceHelperTools(c.extraIndex)
	}
	return nil
}

func (c *Client) refreshPrompts(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	prompts := c.listPrompts(ctx)
	c.mu.Lock()
	c.prompts = prompts
	c.mu.Unlock()
	return nil
}

func (m *Manager) syncResourceHelperTools(extraIdx *tool.ExtraIndex) {
	if m == nil || extraIdx == nil {
		return
	}
	hasResources := false
	for _, cl := range m.clientsSnapshot() {
		if len(cl.resourceSnapshot()) > 0 {
			hasResources = true
			break
		}
	}
	if hasResources {
		extraIdx.Replace(&listMCPResourcesTool{manager: m})
		extraIdx.Replace(&readMCPResourceTool{manager: m})
		return
	}
	extraIdx.Remove("ListMCPResources")
	extraIdx.Remove("ReadMCPResource")
}

func (m *Manager) invalidateResource(serverName, uri string) {
	if m == nil {
		return
	}
	m.resourceCacheMu.Lock()
	defer m.resourceCacheMu.Unlock()
	if m.resourceCache == nil {
		return
	}
	if uri == "" {
		prefix := serverName + "\x00"
		for key := range m.resourceCache {
			if strings.HasPrefix(key, prefix) {
				delete(m.resourceCache, key)
			}
		}
		return
	}
	delete(m.resourceCache, serverName+"\x00"+uri)
}

func resourceCacheKey(serverName, uri string) string {
	return serverName + "\x00" + uri
}

func (m *Manager) cachedResource(serverName, uri string) (string, bool) {
	if m == nil {
		return "", false
	}
	m.resourceCacheMu.Lock()
	defer m.resourceCacheMu.Unlock()
	if m.resourceCache == nil {
		return "", false
	}
	v, ok := m.resourceCache[resourceCacheKey(serverName, uri)]
	return v, ok
}

func (m *Manager) storeCachedResource(serverName, uri, body string) {
	if m == nil {
		return
	}
	m.resourceCacheMu.Lock()
	defer m.resourceCacheMu.Unlock()
	if m.resourceCache == nil {
		m.resourceCache = make(map[string]string)
	}
	m.resourceCache[resourceCacheKey(serverName, uri)] = body
}

func (m *Manager) SubscribeResource(ctx context.Context, serverName, uri string) error {
	if strings.TrimSpace(uri) == "" {
		return fmt.Errorf("resource uri is required")
	}
	cl := m.findClient(serverName)
	if cl == nil {
		return fmt.Errorf("MCP server %q is not connected", serverName)
	}
	_, err := cl.call(ctx, "resources/subscribe", map[string]any{"uri": uri})
	return err
}

func (m *Manager) UnsubscribeResource(ctx context.Context, serverName, uri string) error {
	if strings.TrimSpace(uri) == "" {
		return fmt.Errorf("resource uri is required")
	}
	cl := m.findClient(serverName)
	if cl == nil {
		return fmt.Errorf("MCP server %q is not connected", serverName)
	}
	_, err := cl.call(ctx, "resources/unsubscribe", map[string]any{"uri": uri})
	return err
}
