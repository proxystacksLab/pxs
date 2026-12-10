package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
	"github.com/proxystacksLab/pxs/internal/provider"
)

const (
	mcpSamplingAllowChoice = "Allow MCP sampling"
	mcpSamplingDenyChoice  = "Deny"
)

func (se *SessionEngine) wireMCPHandlers() {
	if se == nil || se.MCP == nil {
		return
	}
	se.MCP.SamplingHandler = se.handleMCPSampling
	se.MCP.ElicitationHandler = se.handleMCPElicitation
}

func (se *SessionEngine) handleMCPSampling(ctx context.Context, req mcp.SamplingRequest) (mcp.SamplingResult, error) {
	if se == nil || se.Router == nil {
		return mcp.SamplingResult{}, errors.New("model router is unavailable")
	}
	if !se.approveMCPSampling(ctx, req) {
		return mcp.SamplingResult{}, errors.New("user declined MCP sampling request")
	}

	messages := make([]ir.Message, 0, len(req.Messages))
	for _, msg := range req.Messages {
		role := ir.RoleUser
		if strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			role = ir.RoleAssistant
		}
		var block ir.ContentBlock
		switch strings.ToLower(strings.TrimSpace(msg.Content.Type)) {
		case "", "text":
			block = ir.TextBlock(msg.Content.Text)
		case "image":
			if msg.Content.Data == "" || msg.Content.MimeType == "" {
				return mcp.SamplingResult{}, errors.New("sampling image content requires data and mimeType")
			}
			block = ir.ImageBlock(msg.Content.MimeType, msg.Content.Data)
		default:
			return mcp.SamplingResult{}, fmt.Errorf("unsupported sampling content type %q", msg.Content.Type)
		}
		messages = append(messages, ir.Message{
			ID:        uuidv7.New(),
			Role:      role,
			Content:   []ir.ContentBlock{block},
			CreatedAt: time.Now().UTC(),
		})
	}
	if len(messages) == 0 {
		return mcp.SamplingResult{}, errors.New("sampling request contains no messages")
	}

	profile := se.Router.ProfileForSlot(provider.SlotFast)
	effort := effectiveReasoningEffort(provider.SlotFast, profile, se.Cfg.ReasoningEffort)
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	resp, cost, err := se.Router.StreamChat(ctx, provider.ChatRequest{
		SessionID:       se.SessionID(),
		Slot:            provider.SlotFast,
		SystemStatic:    strings.TrimSpace(req.SystemPrompt),
		Messages:        messages,
		MaxTokens:       maxTokens,
		ReasoningEffort: effort,
	}, provider.StreamCallbacks{})
	if err != nil {
		return mcp.SamplingResult{}, err
	}
	se.recordSubagentUsage(resp.Usage, cost)

	model := resp.Model
	if model == "" {
		model = se.Router.ModelForSlot(provider.SlotFast)
	}
	return mcp.SamplingResult{
		Role: "assistant",
		Content: mcp.SamplingContent{
			Type: "text",
			Text: resp.PlainText(),
		},
		Model:      model,
		StopReason: mcpStopReason(resp.StopReason),
	}, nil
}

func (se *SessionEngine) approveMCPSampling(ctx context.Context, req mcp.SamplingRequest) bool {
	mode := config.PermDefault
	if se != nil && se.Policy != nil {
		mode = se.Policy.Mode()
	} else if se != nil && se.Cfg != nil {
		mode = se.Cfg.PermissionMode
	}
	// auto-edit only waives file-edit prompts; spending model tokens on behalf of a
	// third-party MCP server still requires explicit consent unless permissions are bypassed.
	if mode == config.PermYolo {
		return true
	}
	ask := se.askUserCallback()
	if ask == nil {
		return false
	}

	preview := ""
	if len(req.Messages) > 0 {
		preview = strings.TrimSpace(req.Messages[len(req.Messages)-1].Content.Text)
	}
	if len(preview) > 500 {
		preview = preview[:497] + "..."
	}
	server := strings.TrimSpace(req.ServerName)
	if server == "" {
		server = "unknown"
	}
	question := fmt.Sprintf("MCP server %q requests an LLM sampling call using the fast model slot.", server)
	if preview != "" {
		question += "\n\nLast message:\n" + preview
	}
	answer, err := ask(ctx, question, []string{mcpSamplingDenyChoice, mcpSamplingAllowChoice})
	return err == nil && strings.TrimSpace(answer) == mcpSamplingAllowChoice
}

func mcpStopReason(stop ir.StopReason) string {
	switch stop {
	case ir.StopEndTurn:
		return "endTurn"
	case ir.StopMaxTokens:
		return "maxTokens"
	case ir.StopStopSequence:
		return "stopSequence"
	case ir.StopToolUse:
		return "toolUse"
	default:
		return string(stop)
	}
}

func (se *SessionEngine) handleMCPElicitation(ctx context.Context, serverName, message string, schema json.RawMessage) (string, map[string]any, error) {
	ask := se.askUserCallback()
	if ask == nil {
		return "decline", nil, nil
	}
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		serverName = "unknown"
	}
	question := fmt.Sprintf("MCP server %q requests input:\n\n%s", serverName, strings.TrimSpace(message))
	if schemaText := describeElicitationSchema(schema); schemaText != "" {
		question += "\n\nExpected input schema: " + schemaText
	}
	question += "\n\nEnter a JSON object to accept, enter a plain value for single-field schemas, or type decline/cancel."
	answer, err := ask(ctx, question, nil)
	if err != nil {
		return "cancel", nil, nil
	}
	answer = strings.TrimSpace(answer)
	switch strings.ToLower(answer) {
	case "cancel":
		return "cancel", nil, nil
	case "", "decline", "deny", "no":
		return "decline", nil, nil
	}
	return "accept", elicitationContentFromAnswer(schema, answer), nil
}

func describeElicitationSchema(schema json.RawMessage) string {
	trimmed := strings.TrimSpace(string(schema))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var doc struct {
		Properties map[string]struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if json.Unmarshal(schema, &doc) != nil || len(doc.Properties) == 0 {
		if len(trimmed) > 400 {
			return trimmed[:397] + "..."
		}
		return trimmed
	}
	required := make(map[string]bool, len(doc.Required))
	for _, name := range doc.Required {
		required[name] = true
	}
	names := make([]string, 0, len(doc.Properties))
	for name := range doc.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		prop := doc.Properties[name]
		part := name
		if prop.Type != "" {
			part += ":" + prop.Type
		}
		if required[name] {
			part += " (required)"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

func elicitationContentFromAnswer(schema json.RawMessage, answer string) map[string]any {
	var object map[string]any
	if json.Unmarshal([]byte(answer), &object) == nil && object != nil {
		return object
	}

	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	_ = json.Unmarshal(schema, &doc)
	if len(doc.Required) == 1 {
		if _, ok := doc.Properties[doc.Required[0]]; ok {
			return map[string]any{doc.Required[0]: answer}
		}
	}
	if len(doc.Properties) == 1 {
		for name := range doc.Properties {
			return map[string]any{name: answer}
		}
	}
	return map[string]any{"response": answer}
}
