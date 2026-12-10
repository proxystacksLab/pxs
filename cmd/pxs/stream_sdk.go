package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type sdkInboundFrame struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	Message   json.RawMessage `json:"message"`
	Content   json.RawMessage `json:"content"`
	Prompt    string          `json:"prompt"`
	Text      string          `json:"text"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Decision  string          `json:"decision"`
	Answer    string          `json:"answer"`
}

type sdkControlRequest struct {
	Subtype string `json:"subtype"`
	Mode    string `json:"mode"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
}

type sdkControlResponse struct {
	Decision string
	Answer   string
}

type streamSDKState struct {
	mu          sync.Mutex
	active      bool
	inputClosed bool
	turnCancel  context.CancelFunc
	pending     map[string]chan sdkControlResponse
	nextRequest int
	lastErr     error
}

func newStreamSDKState() *streamSDKState {
	return &streamSDKState{pending: make(map[string]chan sdkControlResponse)}
}

func (s *streamSDKState) startTurn(cancel context.CancelFunc) {
	s.mu.Lock()
	s.active = true
	s.turnCancel = cancel
	s.mu.Unlock()
}

func (s *streamSDKState) finishTurn() {
	s.mu.Lock()
	s.turnCancel = nil
	s.active = false
	s.mu.Unlock()
}

func (s *streamSDKState) isActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *streamSDKState) cancelTurn() bool {
	s.mu.Lock()
	cancel := s.turnCancel
	s.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func (s *streamSDKState) setLastErr(err error) {
	s.mu.Lock()
	s.lastErr = err
	s.mu.Unlock()
}

func (s *streamSDKState) getLastErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func (s *streamSDKState) registerPending() (string, chan sdkControlResponse, bool) {
	s.mu.Lock()
	if s.inputClosed {
		s.mu.Unlock()
		return "", nil, false
	}
	s.nextRequest++
	id := fmt.Sprintf("ctrl_%d", s.nextRequest)
	ch := make(chan sdkControlResponse, 1)
	s.pending[id] = ch
	s.mu.Unlock()
	return id, ch, true
}

func (s *streamSDKState) closeInput() []chan sdkControlResponse {
	s.mu.Lock()
	s.inputClosed = true
	channels := make([]chan sdkControlResponse, 0, len(s.pending))
	for id, ch := range s.pending {
		channels = append(channels, ch)
		delete(s.pending, id)
	}
	s.mu.Unlock()
	return channels
}

func (s *streamSDKState) unregisterPending(id string) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

func (s *streamSDKState) routeResponse(id string, resp sdkControlResponse) bool {
	s.mu.Lock()
	ch, ok := s.pending[id]
	if ok {
		delete(s.pending, id)
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- resp:
	default:
	}
	return true
}

type sdkPromptQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []string
	closed bool
}

func newSDKPromptQueue() *sdkPromptQueue {
	q := &sdkPromptQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *sdkPromptQueue) enqueue(prompt string) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, prompt)
		q.cond.Signal()
	}
	q.mu.Unlock()
}

func (q *sdkPromptQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *sdkPromptQueue) pop() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return "", false
	}
	prompt := q.items[0]
	copy(q.items, q.items[1:])
	q.items = q.items[:len(q.items)-1]
	return prompt, true
}

func sdkMessageText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return ""
	}
	return sdkContentText(msg.Content)
}

func sdkContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var direct string
	if json.Unmarshal(raw, &direct) == nil {
		return direct
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, block := range blocks {
			if block.Type == "" || block.Type == "text" {
				b.WriteString(block.Text)
			}
		}
		return b.String()
	}
	return ""
}

func runStreamJSONSDK(cfg *config.Config, initialPrompt, outputFormat, resumeID string, in io.Reader, out, errOut io.Writer) int {
	var writeMu sync.Mutex
	var writeErr error
	emitJSON := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		raw = append(raw, '\n')
		writeMu.Lock()
		if writeErr == nil {
			if _, err := out.Write(raw); err != nil {
				writeErr = err
			}
		}
		writeMu.Unlock()
	}
	emitSystemError := func(err error) {
		emitJSON(map[string]any{
			"type":     "system",
			"subtype":  "error",
			"is_error": true,
			"error":    err.Error(),
		})
	}

	if strings.TrimSpace(cfg.APIKey) == "" {
		emitSystemError(errors.New("no API key configured; set PROXYSTACKS_API_KEY or run `pxs login`"))
		return 1
	}

	se, err := engine.NewSessionEngine(cfg, engine.Options{
		ResumeSessionID: resumeID,
		Title:           initialPrompt,
	})
	if err != nil {
		emitSystemError(fmt.Errorf("failed starting session: %w", err))
		return 1
	}
	defer se.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	state := newStreamSDKState()
	forwardEvents := !strings.EqualFold(outputFormat, "json")

	emitJSON(map[string]any{
		"type":            "system",
		"subtype":         "init",
		"session_id":      se.SessionID(),
		"cwd":             se.Cfg.WorkDir,
		"model":           se.Cfg.Slots.Main,
		"permission_mode": string(se.Policy.Mode()),
	})

	approvalHandler := newStreamSDKApprovalHandler(se, state, emitJSON)

	se.SetAskUserHandler(func(actx context.Context, question string, options []string) (string, error) {
		id, ch, registered := state.registerPending()
		if !registered {
			return "", errors.New("stream-json input is closed")
		}
		defer state.unregisterPending(id)
		emitJSON(map[string]any{
			"type":       "control_request",
			"request_id": id,
			"subtype":    "ask_user",
			"question":   question,
			"options":    options,
		})
		select {
		case resp := <-ch:
			decision := strings.ToLower(strings.TrimSpace(resp.Decision))
			if decision == "deny" || decision == "denied" {
				return "", errors.New("user declined question")
			}
			if strings.TrimSpace(resp.Answer) != "" {
				return resp.Answer, nil
			}
			if strings.TrimSpace(resp.Decision) != "" {
				return resp.Decision, nil
			}
			return "", errors.New("empty control_response answer")
		case <-actx.Done():
			return "", actx.Err()
		}
	})

	type turnCapture struct {
		mu        sync.Mutex
		numTurns  int
		finalText strings.Builder
	}

	runTurn := func(prompt string) {
		turnCtx, cancel := context.WithCancel(ctx)
		state.startTurn(cancel)
		capture := &turnCapture{}
		startedAt := time.Now()
		emit := func(ev ir.EngineEvent) {
			capture.mu.Lock()
			switch ev.Type {
			case ir.EventRequestStart:
				capture.numTurns++
				capture.finalText.Reset()
			case ir.EventTextDelta:
				capture.finalText.WriteString(ev.Delta)
			}
			capture.mu.Unlock()
			if forwardEvents {
				emitJSON(ev)
			}
		}

		runErr := se.RunTurn(turnCtx, prompt, emit, approvalHandler)
		state.finishTurn()
		cancel()
		state.setLastErr(runErr)

		capture.mu.Lock()
		numTurns := capture.numTurns
		finalText := strings.TrimSpace(capture.finalText.String())
		capture.mu.Unlock()
		usage, cost := se.Totals()
		res := map[string]any{
			"type":           "result",
			"subtype":        "success",
			"is_error":       runErr != nil,
			"result":         finalText,
			"session_id":     se.SessionID(),
			"num_turns":      numTurns,
			"duration_ms":    time.Since(startedAt).Milliseconds(),
			"total_cost_usd": cost.ActualCostUSD,
			"saved_cost_usd": cost.TotalSavedUSD(),
			"usage":          usage,
		}
		if runErr != nil {
			res["subtype"] = "error"
			res["error"] = runErr.Error()
		}
		emitJSON(res)
	}

	prompts := newSDKPromptQueue()
	if strings.TrimSpace(initialPrompt) != "" {
		prompts.enqueue(initialPrompt)
	}

	runnerDone := make(chan struct{})
	go func() {
		defer close(runnerDone)
		for {
			prompt, ok := prompts.pop()
			if !ok {
				return
			}
			runTurn(prompt)
		}
	}()

	enqueuePrompt := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		prompts.enqueue(text)
	}

	handleControlRequest := func(frame sdkInboundFrame) {
		var req sdkControlRequest
		if len(frame.Request) > 0 {
			_ = json.Unmarshal(frame.Request, &req)
		}
		subtype := strings.ToLower(strings.TrimSpace(req.Subtype))
		if subtype == "" {
			subtype = strings.ToLower(strings.TrimSpace(frame.Subtype))
		}

		var result any
		var ctrlErr error
		switch subtype {
		case "interrupt":
			if state.cancelTurn() {
				result = "interrupt requested"
			} else {
				ctrlErr = errors.New("no active turn")
			}
		case "set_permission_mode":
			mode, ok := config.NormalizePermissionMode(req.Mode)
			if !ok {
				ctrlErr = fmt.Errorf("unknown permission mode %q", req.Mode)
			} else {
				se.Policy.SetMode(mode)
				se.Cfg.PermissionMode = mode
				result = string(mode)
			}
		case "set_model":
			if strings.TrimSpace(req.Model) == "" {
				ctrlErr = errors.New("model cannot be empty")
			} else {
				se.Cfg.Slots.Main = req.Model
				result = req.Model
			}
		case "set_effort":
			effort, ok := config.NormalizeEffort(req.Effort)
			if !ok {
				ctrlErr = fmt.Errorf("unknown reasoning effort %q", req.Effort)
			} else {
				se.Cfg.ReasoningEffort = effort
				result = effort
			}
		case "undo":
			result, ctrlErr = se.UndoLastTurn(ctx)
		default:
			ctrlErr = fmt.Errorf("unknown control request subtype %q", subtype)
		}

		resp := map[string]any{
			"type":       "control_response",
			"request_id": frame.RequestID,
			"ok":         ctrlErr == nil,
		}
		if ctrlErr != nil {
			resp["error"] = ctrlErr.Error()
		} else {
			resp["result"] = result
		}
		emitJSON(resp)
	}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var scanErr error
	var inputErr error
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame sdkInboundFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			if inputErr == nil {
				inputErr = err
			}
			emitSystemError(fmt.Errorf("invalid JSON input frame: %w", err))
			continue
		}
		switch strings.ToLower(strings.TrimSpace(frame.Type)) {
		case "user":
			text := sdkMessageText(frame.Message)
			if text == "" {
				text = sdkContentText(frame.Content)
			}
			enqueuePrompt(text)
		case "prompt":
			text := frame.Prompt
			if text == "" {
				text = frame.Text
			}
			enqueuePrompt(text)
		case "steer":
			steerText := frame.Text
			if steerText == "" {
				steerText = frame.Prompt
			}
			if steerText == "" {
				steerText = sdkMessageText(frame.Message)
			}
			if strings.TrimSpace(steerText) != "" {
				se.Steer(steerText)
				emitJSON(map[string]any{
					"type":    "system",
					"subtype": "steered",
					"text":    steerText,
				})
			}
		case "control_request":
			handleControlRequest(frame)
		case "control_response":
			state.routeResponse(frame.RequestID, sdkControlResponse{
				Decision: frame.Decision,
				Answer:   frame.Answer,
			})
		}
	}
	if err := scanner.Err(); err != nil {
		scanErr = err
		emitSystemError(fmt.Errorf("failed reading stream-json input: %w", err))
	}

	for _, ch := range state.closeInput() {
		select {
		case ch <- sdkControlResponse{Decision: "deny"}:
		default:
		}
	}
	prompts.close()
	<-runnerDone

	if scanErr != nil || inputErr != nil {
		return 1
	}
	writeMu.Lock()
	outputErr := writeErr
	writeMu.Unlock()
	if outputErr != nil {
		return 1
	}
	if state.getLastErr() != nil {
		return 1
	}
	return 0
}

func newStreamSDKApprovalHandler(se *engine.SessionEngine, state *streamSDKState, emitJSON func(any)) tool.ApprovalHandler {
	return func(actx context.Context, req ir.ApprovalRequest) ir.ApprovalDecision {
		if mcpHandler := permissionPromptApprovalHandler(se); mcpHandler != nil {
			return mcpHandler(actx, req)
		}
		id, ch, registered := state.registerPending()
		if !registered {
			return ir.ApprovalDeny
		}
		defer state.unregisterPending(id)
		emitJSON(map[string]any{
			"type":       "control_request",
			"request_id": id,
			"subtype":    "can_use_tool",
			"tool_name":  req.ToolName,
			"summary":    req.Summary,
			"diff":       req.Diff,
		})
		select {
		case resp := <-ch:
			switch strings.ToLower(strings.TrimSpace(resp.Decision)) {
			case "allow_once", "allow", "approve", "approved":
				return ir.ApprovalAllowOnce
			case "allow_session", "always", "allow_always":
				return ir.ApprovalAllowSession
			case "bypass":
				se.Policy.SetMode(config.PermYolo)
				se.Cfg.PermissionMode = config.PermYolo
				return ir.ApprovalAllowOnce
			default:
				return ir.ApprovalDeny
			}
		case <-actx.Done():
			return ir.ApprovalDeny
		}
	}
}
