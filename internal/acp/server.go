package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcClientCall struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  any             `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type clientCallResult struct {
	result json.RawMessage
	err    error
}

type clientCapabilities struct {
	FS struct {
		ReadTextFile  bool `json:"readTextFile"`
		WriteTextFile bool `json:"writeTextFile"`
	} `json:"fs"`
	Terminal bool `json:"terminal"`
}

// Server implements a zero-dependency Agent Client Protocol (ACP) JSON-RPC 2.0 server over stdio
// so VS Code, JetBrains, Zed, and Neovim users can drive pxs + ProxyStacks natively.
type Server struct {
	cfg *config.Config
	in  io.Reader
	out io.Writer

	writeMu       sync.Mutex
	mu            sync.Mutex
	sessions      map[string]*engine.SessionEngine
	cancels       map[string]context.CancelFunc
	clientCaps    clientCapabilities
	shuttingDown  atomic.Bool
	toolInputs    map[string]json.RawMessage
	nextClientID  atomic.Int64
	clientCallsMu sync.Mutex
	clientCalls   map[string]chan clientCallResult
}

func NewServer(cfg *config.Config, in io.Reader, out io.Writer) *Server {
	return &Server{
		cfg:         cfg,
		in:          in,
		out:         out,
		sessions:    make(map[string]*engine.SessionEngine),
		cancels:     make(map[string]context.CancelFunc),
		toolInputs:  make(map[string]json.RawMessage),
		clientCalls: make(map[string]chan clientCallResult),
	}
}

func (s *Server) Serve(ctx context.Context) error {
	defer s.closeAll()
	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var handlers sync.WaitGroup
	var promptHandlers sync.WaitGroup

	for sc.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		// JSON-RPC responses from the IDE client have an id but no method. Route
		// them to the pending server->client call instead of treating them as
		// unknown incoming methods.
		if req.Method == "" && len(req.ID) > 0 {
			s.routeClientResponse(req)
			continue
		}
		if req.Method == "session/prompt" {
			promptHandlers.Add(1)
			go func() {
				defer promptHandlers.Done()
				s.handleRequest(ctx, req)
			}()
			continue
		}
		handlers.Add(1)
		go func() {
			defer handlers.Done()
			s.handleRequest(ctx, req)
		}()
	}
	scanErr := sc.Err()

	// IDE clients commonly close stdin immediately after their final requests.
	// Cancel prompt turns, drain non-prompt handlers for a bounded period, and
	// give cancelled prompts a shorter grace period before session teardown.
	s.shuttingDown.Store(true)
	s.cancelInFlightTurns()
	waitForACPHandlers(&handlers, 5*time.Second)
	waitForACPHandlers(&promptHandlers, time.Second)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return scanErr
}

func waitForACPHandlers(wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (s *Server) handleRequest(ctx context.Context, req rpcRequest) {
	switch req.Method {
	case "initialize":
		var params struct {
			ClientCapabilities clientCapabilities `json:"clientCapabilities"`
		}
		_ = json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.clientCaps = params.ClientCapabilities
		s.mu.Unlock()
		s.reply(req.ID, map[string]any{
			"protocolVersion": 1,
			"agentInfo": map[string]any{
				"name":    "pxs",
				"title":   "ProxyStacks Coding Harness",
				"version": config.Version,
			},
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"promptCapabilities": map[string]any{
					"image":           false, // session/prompt currently flattens to text; image blocks are not forwarded yet
					"embeddedContext": true,
				},
				"mcpCapabilities": map[string]any{
					"http": true,
					"sse":  true,
				},
			},
			"authMethods": []map[string]any{{
				"id":          "proxystacks-api-key",
				"name":        "ProxyStacks API key",
				"description": "Set PROXYSTACKS_API_KEY or run pxs login",
			}},
		}, nil)

	case "authenticate":
		if strings.TrimSpace(s.cfg.APIKey) == "" {
			s.reply(req.ID, nil, &rpcError{Code: -32000, Message: "no ProxyStacks API key configured; run `pxs login` or set PROXYSTACKS_API_KEY"})
			return
		}
		s.reply(req.ID, map[string]any{}, nil)

	case "session/new":
		var params struct {
			CWD string `json:"cwd"`
		}
		_ = json.Unmarshal(req.Params, &params)
		se, err := s.createSession(params.CWD, "")
		if err != nil {
			s.reply(req.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
			return
		}
		sid := se.SessionID()
		s.mu.Lock()
		s.sessions[sid] = se
		s.mu.Unlock()
		s.reply(req.ID, s.sessionResponse(se), nil)
		s.sendAvailableCommandsUpdate(sid, se)

	case "session/load":
		var params struct {
			SessionID string `json:"sessionId"`
			CWD       string `json:"cwd"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.SessionID) == "" {
			s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "sessionId required"})
			return
		}
		s.mu.Lock()
		if se, ok := s.sessions[params.SessionID]; ok {
			s.mu.Unlock()
			s.reply(req.ID, s.sessionResponse(se), nil)
			s.sendAvailableCommandsUpdate(se.SessionID(), se)
			return
		}
		s.mu.Unlock()

		cwd := params.CWD
		if cwd == "" {
			if dag, err := store.Open(s.cfg.DataDir); err == nil {
				if meta, ok := dag.GetSession(params.SessionID); ok {
					cwd = meta.CWD
				}
			}
		}
		se, err := s.createSession(cwd, params.SessionID)
		if err != nil {
			s.reply(req.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
			return
		}
		s.mu.Lock()
		s.sessions[params.SessionID] = se
		s.mu.Unlock()
		s.reply(req.ID, s.sessionResponse(se), nil)
		s.sendAvailableCommandsUpdate(se.SessionID(), se)

	case "session/list":
		dag, err := store.Open(s.cfg.DataDir)
		if err != nil {
			s.reply(req.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
			return
		}
		sessionInfos := make([]map[string]any, 0)
		for _, meta := range dag.ListSessions() {
			sessionInfos = append(sessionInfos, map[string]any{
				"sessionId": meta.ID,
				"cwd":       meta.CWD,
				"title":     meta.Title,
				"createdAt": meta.CreatedAt,
				"updatedAt": meta.UpdatedAt,
			})
		}
		s.reply(req.ID, map[string]any{"sessions": sessionInfos}, nil)

	case "session/undo":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.SessionID) == "" {
			s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "sessionId required"})
			return
		}
		se, ok := s.lookupSession(params.SessionID)
		if !ok {
			s.reply(req.ID, nil, &rpcError{Code: -32004, Message: "unknown sessionId"})
			return
		}
		msg, err := se.UndoLastTurn(ctx)
		if err != nil {
			s.reply(req.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
			return
		}
		s.reply(req.ID, map[string]any{"sessionId": params.SessionID, "message": msg}, nil)

	case "session/set_mode":
		var params struct {
			SessionID string `json:"sessionId"`
			Mode      string `json:"mode"`
			Effort    string `json:"effort"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.SessionID) == "" {
			s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "sessionId required"})
			return
		}
		se, ok := s.lookupSession(params.SessionID)
		if !ok {
			s.reply(req.ID, nil, &rpcError{Code: -32004, Message: "unknown sessionId"})
			return
		}
		if strings.TrimSpace(params.Mode) != "" {
			mode, valid := config.NormalizePermissionMode(params.Mode)
			if !valid {
				s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "unknown permission mode " + params.Mode})
				return
			}
			se.Policy.SetMode(mode)
			se.Cfg.PermissionMode = mode
		}
		if strings.TrimSpace(params.Effort) != "" {
			effort, valid := config.NormalizeEffort(params.Effort)
			if !valid {
				s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "unknown reasoning effort " + params.Effort})
				return
			}
			se.Cfg.ReasoningEffort = effort
		}
		s.reply(req.ID, map[string]any{
			"sessionId": params.SessionID,
			"mode":      string(se.Policy.Mode()),
			"effort":    se.Cfg.ReasoningEffort,
		}, nil)

	case "session/set_model":
		var params struct {
			SessionID string `json:"sessionId"`
			ModelID   string `json:"modelId"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.SessionID) == "" || strings.TrimSpace(params.ModelID) == "" {
			s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "sessionId and modelId required"})
			return
		}
		se, ok := s.lookupSession(params.SessionID)
		if !ok {
			s.reply(req.ID, nil, &rpcError{Code: -32004, Message: "unknown sessionId"})
			return
		}
		se.Cfg.Slots.Main = strings.TrimSpace(params.ModelID)
		s.reply(req.ID, map[string]any{}, nil)

	case "session/prompt":
		var params struct {
			SessionID string          `json:"sessionId"`
			Prompt    json.RawMessage `json:"prompt"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.SessionID == "" || len(params.Prompt) == 0 {
			s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "sessionId and prompt required"})
			return
		}
		prompt, err := decodeACPPrompt(params.Prompt)
		if err != nil || strings.TrimSpace(prompt) == "" {
			s.reply(req.ID, nil, &rpcError{Code: -32602, Message: "prompt must be a string or an array of content blocks"})
			return
		}
		s.mu.Lock()
		se, ok := s.sessions[params.SessionID]
		if !ok {
			s.mu.Unlock()
			s.reply(req.ID, nil, &rpcError{Code: -32004, Message: "unknown sessionId"})
			return
		}
		turnCtx, cancel := context.WithCancel(ctx)
		s.cancels[params.SessionID] = cancel
		shuttingDown := s.shuttingDown.Load()
		s.mu.Unlock()
		if shuttingDown {
			cancel()
		}

		se.SetAskUserHandler(func(askCtx context.Context, question string, options []string) (string, error) {
			raw, err := s.callClient(askCtx, "session/ask_user", map[string]any{
				"sessionId": params.SessionID,
				"question":  question,
				"options":   options,
			})
			if err != nil {
				return "", err
			}
			var resp struct {
				Answer string `json:"answer"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				return "", err
			}
			return resp.Answer, nil
		})

		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.cancels, params.SessionID)
			s.mu.Unlock()
		}()

		err = se.RunTurn(turnCtx, prompt, func(ev ir.EngineEvent) {
			s.sendEngineUpdate(params.SessionID, se, ev)
		}, func(approvalCtx context.Context, approvalReq ir.ApprovalRequest) ir.ApprovalDecision {
			if se.Policy.Mode() == config.PermAutoEdit || se.Policy.Mode() == config.PermYolo {
				return ir.ApprovalAllowOnce
			}
			s.rememberToolInput(params.SessionID, approvalReq.ToolCallID, approvalReq.Input)
			raw, err := s.callClient(approvalCtx, "session/request_permission", s.permissionRequestParams(params.SessionID, se, approvalReq))
			if err != nil {
				return ir.ApprovalDeny
			}
			return parsePermissionDecision(raw, se)
		})
		if err != nil {
			if errors.Is(err, context.Canceled) {
				s.reply(req.ID, map[string]any{"stopReason": "cancelled"}, nil)
				return
			}
			s.reply(req.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
			return
		}
		usage, cost := se.Totals()
		s.reply(req.ID, map[string]any{
			"stopReason": "end_turn",
			"usage":      usage,
			"cost":       cost,
		}, nil)

	case "session/cancel":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		if cancel, ok := s.cancels[params.SessionID]; ok {
			cancel()
		}
		s.mu.Unlock()
		if len(req.ID) > 0 {
			s.reply(req.ID, map[string]any{"cancelled": true}, nil)
		}

	default:
		if len(req.ID) > 0 {
			s.reply(req.ID, nil, &rpcError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)})
		}
	}
}

func decodeACPPrompt(raw json.RawMessage) (string, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", err
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		typ, _ := block["type"].(string)
		switch typ {
		case "text":
			if text, _ := block["text"].(string); text != "" {
				parts = append(parts, text)
			}
		case "resource":
			if resource, ok := block["resource"].(map[string]any); ok {
				if text, _ := resource["text"].(string); text != "" {
					parts = append(parts, text)
				}
			}
		case "resource_link":
			name, _ := block["name"].(string)
			uri, _ := block["uri"].(string)
			if name != "" || uri != "" {
				parts = append(parts, strings.TrimSpace(name+" "+uri))
			}
		}
	}
	return strings.Join(parts, "\n"), nil
}

func (s *Server) permissionRequestParams(sessionID string, se *engine.SessionEngine, approvalReq ir.ApprovalRequest) map[string]any {
	workDir := ""
	if se != nil && se.Cfg != nil {
		workDir = se.Cfg.WorkDir
	}
	input := parseJSONObject(approvalReq.Input)
	toolCall := map[string]any{
		"toolCallId": approvalReq.ToolCallID,
		"title":      approvalReq.Summary,
		"kind":       acpToolKind(approvalReq.ToolName),
		"status":     "pending",
		"content":    initialToolContent(approvalReq.ToolName, input, workDir),
		"locations":  toolLocations(approvalReq.ToolName, input, approvalReq.Summary, workDir),
	}
	if len(approvalReq.Input) > 0 {
		var rawInput any
		if json.Unmarshal(approvalReq.Input, &rawInput) == nil {
			toolCall["rawInput"] = rawInput
		}
	}
	return map[string]any{
		"sessionId": sessionID,
		"toolCall":  toolCall,
		"options": []map[string]any{
			{"kind": "allow_always", "name": "Always Allow", "optionId": "allow_always"},
			{"kind": "allow_once", "name": "Allow", "optionId": "allow"},
			{"kind": "reject_once", "name": "Reject", "optionId": "reject"},
			{"kind": "reject_always", "name": "Always Reject", "optionId": "reject_always"},
		},
		"toolCallId": approvalReq.ToolCallID,
		"toolName":   approvalReq.ToolName,
		"summary":    approvalReq.Summary,
		"diff":       approvalReq.Diff,
	}
}

func parsePermissionDecision(raw json.RawMessage, se *engine.SessionEngine) ir.ApprovalDecision {
	var resp struct {
		Decision string         `json:"decision"`
		Outcome  map[string]any `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ir.ApprovalDeny
	}
	if len(resp.Outcome) > 0 {
		outcome, _ := resp.Outcome["outcome"].(string)
		if outcome == "cancelled" {
			return ir.ApprovalDeny
		}
		if outcome == "selected" {
			optionID, _ := resp.Outcome["optionId"].(string)
			switch optionID {
			case "allow", "allow_once":
				return ir.ApprovalAllowOnce
			case "allow_always", "allow_session":
				return ir.ApprovalAllowSession
			default:
				return ir.ApprovalDeny
			}
		}
		return ir.ApprovalDeny
	}
	switch strings.ToLower(strings.TrimSpace(resp.Decision)) {
	case "allow_once", "allow":
		return ir.ApprovalAllowOnce
	case "allow_session", "allow_always":
		return ir.ApprovalAllowSession
	case "bypass":
		se.Policy.SetMode(config.PermYolo)
		se.Cfg.PermissionMode = config.PermYolo
		return ir.ApprovalAllowOnce
	default:
		return ir.ApprovalDeny
	}
}

func (s *Server) sessionResponse(se *engine.SessionEngine) map[string]any {
	return map[string]any{
		"sessionId": se.SessionID(),
		"cwd":       se.Cfg.WorkDir,
		"models":    sessionModelState(se),
		"modes":     sessionModeState(se),
	}
}

func sessionModeState(se *engine.SessionEngine) map[string]any {
	return map[string]any{
		"currentModeId": string(se.Policy.Mode()),
		"availableModes": []map[string]any{
			{"id": "default", "name": "Default", "description": "Ask before editing files or running commands"},
			{"id": "auto-edit", "name": "Auto Edit", "description": "Automatically accept file edits"},
			{"id": "plan", "name": "Plan", "description": "Read-only planning mode"},
			{"id": "yolo", "name": "Bypass Permissions", "description": "Bypass permission prompts"},
		},
	}
}

func (s *Server) createSession(cwd, resumeSessionID string) (*engine.SessionEngine, error) {
	sessCfg := *s.cfg
	if cwd != "" {
		sessCfg.WorkDir = cwd
	}
	se, err := engine.NewSessionEngine(&sessCfg, engine.Options{
		Title:           "ACP IDE Session",
		ResumeSessionID: resumeSessionID,
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	caps := s.clientCaps
	s.mu.Unlock()
	if caps.FS.ReadTextFile || caps.FS.WriteTextFile || caps.Terminal {
		clientFS := &acpClientFS{
			server:          s,
			sessionID:       se.SessionID(),
			readEnabled:     caps.FS.ReadTextFile,
			writeEnabled:    caps.FS.WriteTextFile,
			terminalEnabled: caps.Terminal,
		}
		if caps.Terminal {
			se.SetClientFS(clientFS)
		} else {
			se.SetClientFS(&acpClientFSWithoutTerminal{delegate: clientFS})
		}
	}
	return se, nil
}

func (s *Server) lookupSession(sessionID string) (*engine.SessionEngine, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, ok := s.sessions[sessionID]
	return se, ok
}

func toolInputKey(sessionID, toolCallID string) string {
	return sessionID + "\x00" + toolCallID
}

func (s *Server) rememberToolInput(sessionID, toolCallID string, input json.RawMessage) {
	if sessionID == "" || toolCallID == "" || len(input) == 0 {
		return
	}
	cloned := append(json.RawMessage(nil), input...)
	s.mu.Lock()
	s.toolInputs[toolInputKey(sessionID, toolCallID)] = cloned
	s.mu.Unlock()
}

func (s *Server) takeToolInput(sessionID, toolCallID string, deleteEntry bool) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := toolInputKey(sessionID, toolCallID)
	input := s.toolInputs[key]
	if deleteEntry {
		delete(s.toolInputs, key)
	}
	return input
}

func (s *Server) callClient(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := "pxs-" + fmt.Sprint(s.nextClientID.Add(1))
	idRaw, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	key := string(idRaw)
	ch := make(chan clientCallResult, 1)
	s.clientCallsMu.Lock()
	if s.clientCalls == nil {
		s.clientCalls = make(map[string]chan clientCallResult)
	}
	s.clientCalls[key] = ch
	s.clientCallsMu.Unlock()
	defer func() {
		s.clientCallsMu.Lock()
		delete(s.clientCalls, key)
		s.clientCallsMu.Unlock()
	}()

	raw, err := json.Marshal(rpcClientCall{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	s.writeLine(raw)

	select {
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Server) routeClientResponse(resp rpcRequest) {
	key := string(resp.ID)
	s.clientCallsMu.Lock()
	ch, ok := s.clientCalls[key]
	if ok {
		delete(s.clientCalls, key)
	}
	s.clientCallsMu.Unlock()
	if !ok {
		return
	}
	res := clientCallResult{result: resp.Result}
	if resp.Error != nil {
		res.err = resp.Error
	}
	select {
	case ch <- res:
	default:
	}
}

func (s *Server) cancelInFlightTurns() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.cancels))
	for _, cancel := range s.cancels {
		cancels = append(cancels, cancel)
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Server) closeAll() {
	s.mu.Lock()
	sessions := make([]*engine.SessionEngine, 0, len(s.sessions))
	for _, se := range s.sessions {
		sessions = append(sessions, se)
	}
	s.sessions = make(map[string]*engine.SessionEngine)
	s.mu.Unlock()
	for _, se := range sessions {
		_ = se.Close()
	}
}

func (s *Server) reply(id json.RawMessage, result any, rerr *rpcError) {
	if len(id) == 0 {
		return
	}
	raw, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rerr,
	})
	if err != nil {
		return
	}
	s.writeLine(raw)
}

func (s *Server) notify(method string, params any) {
	raw, err := json.Marshal(rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return
	}
	s.writeLine(raw)
}

func (s *Server) writeLine(raw []byte) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.out.Write(append(raw, '\n'))
}
