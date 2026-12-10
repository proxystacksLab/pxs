package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
)

// StdioServer exposes pxs built-in tools over MCP newline-delimited JSON-RPC 2.0 on stdio.
type StdioServer struct {
	workDir string
	tools   []tool.Tool
	byName  map[string]tool.Tool
	policy  *permission.Policy
	tracker *tool.FileStateTracker
	in      io.Reader
	out     io.Writer
	writeMu sync.Mutex
}

type serverRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type serverRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type serverToolEntry struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type serverContentItem struct {
	Type     string  `json:"type"`
	Text     *string `json:"text,omitempty"`
	Data     string  `json:"data,omitempty"`
	MimeType string  `json:"mimeType,omitempty"`
}

type serverCallToolResult struct {
	Content []serverContentItem `json:"content"`
	IsError bool                `json:"isError"`
}

func textContentItem(text string) serverContentItem {
	return serverContentItem{
		Type: "text",
		Text: &text,
	}
}

// NewStdioServer creates an MCP JSON-RPC 2.0 stdio server backed by the given tools and permission policy.
func NewStdioServer(workDir string, tools []tool.Tool, policy *permission.Policy, in io.Reader, out io.Writer) *StdioServer {
	absWork := workDir
	if strings.TrimSpace(workDir) != "" {
		if resolved, err := filepath.Abs(workDir); err == nil {
			absWork = resolved
		}
	}
	copied := make([]tool.Tool, 0, len(tools))
	byName := make(map[string]tool.Tool, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}
		copied = append(copied, t)
		byName[t.Name()] = t
	}
	return &StdioServer{
		workDir: absWork,
		tools:   copied,
		byName:  byName,
		policy:  policy,
		tracker: tool.NewFileStateTracker(),
		in:      in,
		out:     out,
	}
}

// Serve processes newline-delimited JSON-RPC 2.0 requests from in and writes responses to out
// until EOF or ctx cancellation.
func (s *StdioServer) Serve(ctx context.Context) error {
	if s.in == nil || s.out == nil {
		return fmt.Errorf("mcp stdio server requires non-nil reader and writer")
	}

	lineCh := make(chan []byte, 16)
	errCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(s.in)
		sc.Buffer(make([]byte, 64*1024), maxScanTokenBytes)
		for sc.Scan() {
			raw := bytes.TrimSpace(sc.Bytes())
			if len(raw) == 0 {
				continue
			}
			cp := make([]byte, len(raw))
			copy(cp, raw)
			select {
			case lineCh <- cp:
			case <-ctx.Done():
				errCh <- ctx.Err()
				close(lineCh)
				return
			}
		}
		errCh <- sc.Err()
		close(lineCh)
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lineCh:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return <-errCh
			}
			s.handleLine(ctx, line)
		}
	}
}

func (s *StdioServer) handleLine(ctx context.Context, line []byte) {
	var req serverRPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		_ = s.writeError(json.RawMessage("null"), -32700, "Parse error")
		return
	}

	trimmedID := bytes.TrimSpace(req.ID)
	hasID := len(trimmedID) > 0

	// JSON-RPC notifications (such as notifications/initialized or notifications/*) carry no id
	// and must never elicit a response frame.
	if !hasID {
		return
	}
	if strings.HasPrefix(req.Method, "notifications/") {
		return
	}
	if strings.TrimSpace(req.Method) == "" {
		_ = s.writeError(trimmedID, -32600, "Invalid Request")
		return
	}

	switch req.Method {
	case "initialize":
		_ = s.writeResult(trimmedID, map[string]any{
			"protocolVersion": defaultProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": false,
				},
			},
			"serverInfo": map[string]any{
				"name":    "pxs",
				"version": config.Version,
			},
		})

	case "ping":
		_ = s.writeResult(trimmedID, map[string]any{})

	case "tools/list":
		entries := make([]serverToolEntry, 0, len(s.tools))
		for _, t := range s.tools {
			rawSchema := bytes.TrimSpace(t.InputSchema())
			if len(rawSchema) == 0 || string(rawSchema) == "null" || !json.Valid(rawSchema) {
				rawSchema = json.RawMessage(`{"type":"object"}`)
			}
			entries = append(entries, serverToolEntry{
				Name:        t.Name(),
				Description: t.Description(),
				InputSchema: rawSchema,
			})
		}
		_ = s.writeResult(trimmedID, map[string]any{
			"tools": entries,
		})

	case "tools/call":
		s.handleToolsCall(ctx, trimmedID, req.Params)

	default:
		_ = s.writeError(trimmedID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
	}
}

func (s *StdioServer) handleToolsCall(ctx context.Context, id json.RawMessage, rawParams json.RawMessage) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if len(bytes.TrimSpace(rawParams)) == 0 || json.Unmarshal(rawParams, &params) != nil || strings.TrimSpace(params.Name) == "" {
		_ = s.writeError(id, -32602, "Invalid params: tool name is required")
		return
	}

	t, ok := s.byName[params.Name]
	if !ok {
		_ = s.writeError(id, -32602, fmt.Sprintf("Unknown tool %q", params.Name))
		return
	}

	args := bytes.TrimSpace(params.Arguments)
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}

	if permRes := s.checkToolPermission(t, args); permRes.Decision == permission.DecisionDeny || permRes.Decision == permission.DecisionAsk {
		reason := strings.TrimSpace(permRes.Reason)
		if reason == "" {
			reason = "operation not permitted in non-interactive MCP server mode"
		}
		_ = s.writeResult(id, serverCallToolResult{
			Content: []serverContentItem{textContentItem("Permission denied: " + reason)},
			IsError: true,
		})
		return
	}

	callCtx := tool.CallContext{
		WorkDir: s.workDir,
		Tracker: s.tracker,
	}
	res := t.Execute(ctx, callCtx, args)

	content := make([]serverContentItem, 0, 1+len(res.Blocks))
	if res.Output != "" {
		content = append(content, textContentItem(res.Output))
	}
	for _, b := range res.Blocks {
		switch b.Type {
		case ir.BlockImage:
			if b.Data != "" {
				mimeType := b.MediaType
				if mimeType == "" {
					mimeType = "image/png"
				}
				content = append(content, serverContentItem{
					Type:     "image",
					Data:     b.Data,
					MimeType: mimeType,
				})
			}
		case ir.BlockText:
			if b.Text != "" {
				content = append(content, textContentItem(b.Text))
			}
		}
	}
	if len(content) == 0 {
		content = append(content, textContentItem(""))
	}

	_ = s.writeResult(id, serverCallToolResult{
		Content: content,
		IsError: res.IsError,
	})
}

func (s *StdioServer) checkToolPermission(t tool.Tool, args json.RawMessage) permission.CheckResult {
	if s.policy == nil {
		return permission.CheckResult{Decision: permission.DecisionAllow}
	}

	switch t.Name() {
	case "Bash":
		var a struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(args, &a)
		return s.policy.CheckShell(a.Command)

	case "Write", "Edit", "MultiEdit":
		var a struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(args, &a)
		return s.policy.CheckFileWrite(s.resolveTargetPath(a.FilePath))

	case "NotebookEdit":
		var a struct {
			NotebookPath string `json:"notebook_path"`
			FilePath     string `json:"file_path"`
		}
		_ = json.Unmarshal(args, &a)
		target := a.NotebookPath
		if strings.TrimSpace(target) == "" {
			target = a.FilePath
		}
		return s.policy.CheckFileWrite(s.resolveTargetPath(target))

	case "Read":
		var a struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(args, &a)
		return s.policy.CheckFileRead(s.resolveTargetPath(a.FilePath))

	case "WebFetch":
		var a struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(args, &a)
		return s.policy.CheckWebFetch(a.URL)

	case "WebSearch":
		var a struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(args, &a)
		return s.policy.CheckWebSearch(a.Query)

	case "ApplyPatch":
		var a struct {
			Patch string `json:"patch"`
		}
		_ = json.Unmarshal(args, &a)
		for _, p := range tool.ExtractPatchPaths(a.Patch) {
			res := s.policy.CheckFileWrite(s.resolveTargetPath(p))
			if res.Decision != permission.DecisionAllow {
				return res
			}
		}
		return permission.CheckResult{Decision: permission.DecisionAllow}
	}

	if t.IsMutating(args) && s.policy.Mode() == config.PermPlanOnly {
		return permission.CheckResult{
			Decision: permission.DecisionDeny,
			Reason:   "Plan mode is active (read-only).",
		}
	}
	return permission.CheckResult{Decision: permission.DecisionAllow}
}

func (s *StdioServer) resolveTargetPath(target string) string {
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	if s.workDir == "" {
		return filepath.Clean(target)
	}
	return filepath.Clean(filepath.Join(s.workDir, target))
}

func (s *StdioServer) writeResult(id json.RawMessage, result any) error {
	rawResult, err := json.Marshal(result)
	if err != nil {
		return s.writeError(id, -32603, "Internal error: "+err.Error())
	}
	return s.writeResponse(serverRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  rawResult,
	})
}

func (s *StdioServer) writeError(id json.RawMessage, code int, message string) error {
	return s.writeResponse(serverRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: message,
		},
	})
}

func (s *StdioServer) writeResponse(resp serverRPCResponse) error {
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.out.Write(raw)
	return err
}
