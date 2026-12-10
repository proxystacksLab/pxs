package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
)

type anthropicSystemBlock struct {
	Type         string           `json:"type"`
	Text         string           `json:"text"`
	CacheControl *ir.CacheControl `json:"cache_control,omitempty"`
}

type anthropicContentBlocks []ir.ContentBlock

type anthropicWireMessage struct {
	Role    ir.Role                `json:"role"`
	Content anthropicContentBlocks `json:"content"`
}

func (blocks anthropicContentBlocks) MarshalJSON() ([]byte, error) {
	out := make([]json.RawMessage, 0, len(blocks))
	for _, b := range blocks {
		raw, err := marshalAnthropicContentBlock(b)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return json.Marshal(out)
}

func marshalAnthropicContentBlock(b ir.ContentBlock) (json.RawMessage, error) {
	m := map[string]any{"type": string(b.Type)}
	if b.CacheControl != nil {
		m["cache_control"] = b.CacheControl
	}

	switch b.Type {
	case ir.BlockText:
		m["text"] = b.Text
	case ir.BlockThinking:
		m["thinking"] = b.Thinking
		if b.Signature != "" {
			m["signature"] = b.Signature
		}
	case ir.BlockRedactedThinking:
		m["data"] = b.Data
	case ir.BlockToolUse:
		m["id"] = b.ID
		m["name"] = b.Name
		input := b.Input
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		m["input"] = input
	case ir.BlockImage:
		m["source"] = anthropicImageSource(b)
	case ir.BlockToolResult:
		m["tool_use_id"] = b.ToolUseID
		if b.IsError {
			m["is_error"] = true
		}
		if content, ok := anthropicToolResultContent(b); ok {
			m["content"] = content
		}
	}
	raw, err := json.Marshal(m)
	return json.RawMessage(raw), err
}

func anthropicImageSource(b ir.ContentBlock) map[string]string {
	return map[string]string{
		"type":       "base64",
		"media_type": b.MediaType,
		"data":       b.Data,
	}
}

func anthropicToolResultContent(b ir.ContentBlock) (any, bool) {
	hasImage := false
	for _, c := range b.Content {
		if c.Type == ir.BlockImage {
			hasImage = true
			break
		}
	}
	if !hasImage {
		if text := b.ResultText(); text != "" {
			return text, true
		}
		return nil, false
	}

	parts := make([]map[string]any, 0, len(b.Content)+1)
	if b.Text != "" {
		parts = append(parts, map[string]any{"type": "text", "text": b.Text})
	}
	for _, c := range b.Content {
		switch c.Type {
		case ir.BlockText:
			if c.Text != "" {
				part := map[string]any{"type": "text", "text": c.Text}
				if c.CacheControl != nil {
					part["cache_control"] = c.CacheControl
				}
				parts = append(parts, part)
			}
		case ir.BlockImage:
			part := map[string]any{"type": "image", "source": anthropicImageSource(c)}
			if c.CacheControl != nil {
				part["cache_control"] = c.CacheControl
			}
			parts = append(parts, part)
		}
	}
	return parts, true
}

type anthropicThinkingCfg struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

type anthropicWireRequest struct {
	Model     string                 `json:"model"`
	MaxTokens int                    `json:"max_tokens"`
	Stream    bool                   `json:"stream"`
	System    []anthropicSystemBlock `json:"system,omitempty"`
	Tools     []ToolSpec             `json:"tools,omitempty"`
	Messages  []anthropicWireMessage `json:"messages"`
	Thinking  *anthropicThinkingCfg  `json:"thinking,omitempty"`
}

// buildAnthropicPayload constructs a side-effect-free Anthropic /v1/messages payload
// and places at most 4 ephemeral cache_control breakpoints:
//  1. Static harness prompt
//  2. Project AGENTS.md / rules prompt
//  3. Last tool definition
//  4. Latest conversation turn block
func buildAnthropicPayload(req ChatRequest, enableCache bool, supportsThinkingOpt ...bool) anthropicWireRequest {
	budget := 0
	const maxCacheMarkers = 4

	var sysBlocks []anthropicSystemBlock
	if strings.TrimSpace(req.SystemStatic) != "" {
		sb := anthropicSystemBlock{Type: "text", Text: req.SystemStatic}
		if enableCache && budget < maxCacheMarkers {
			sb.CacheControl = ir.EphemeralCache()
			budget++
		}
		sysBlocks = append(sysBlocks, sb)
	}
	if strings.TrimSpace(req.SystemProject) != "" {
		sb := anthropicSystemBlock{Type: "text", Text: req.SystemProject}
		if enableCache && budget < maxCacheMarkers {
			sb.CacheControl = ir.EphemeralCache()
			budget++
		}
		sysBlocks = append(sysBlocks, sb)
	}
	if schema, ok := validJSONSchema(req.JSONSchema); ok {
		sysBlocks = append(sysBlocks, anthropicSystemBlock{
			Type: "text",
			Text: "IMPORTANT: Respond ONLY with raw valid JSON conforming to this JSON Schema:\n" + string(schema),
		})
	}

	var tools []ToolSpec
	if len(req.Tools) > 0 {
		tools = make([]ToolSpec, len(req.Tools))
		copy(tools, req.Tools)
		for i := range tools {
			tools[i].CacheControl = nil
		}
		if enableCache && budget < maxCacheMarkers {
			tools[len(tools)-1].CacheControl = ir.EphemeralCache()
			budget++
		}
	}

	wireMsgs := normalizeAnthropicMessages(req.Messages)
	if enableCache && budget < maxCacheMarkers && len(wireMsgs) > 0 {
		// Rolling 2-turn tail breakpoints when 2 markers remain (max 4 total breakpoints per Anthropic limit).
		if len(wireMsgs) >= 2 && (maxCacheMarkers-budget) >= 2 {
			prevMsg := &wireMsgs[len(wireMsgs)-2]
			if len(prevMsg.Content) > 0 {
				prevMsg.Content[len(prevMsg.Content)-1].CacheControl = ir.EphemeralCache()
				budget++
			}
		}
		lastMsg := &wireMsgs[len(wireMsgs)-1]
		if budget < maxCacheMarkers && len(lastMsg.Content) > 0 {
			lastMsg.Content[len(lastMsg.Content)-1].CacheControl = ir.EphemeralCache()
			budget++
		}
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = 8192
	}

	out := anthropicWireRequest{
		Model:     req.Model,
		MaxTokens: maxTok,
		Stream:    true,
		System:    sysBlocks,
		Tools:     tools,
		Messages:  wireMsgs,
	}

	supportsThinking := ResolveProfile(req.Model, "", nil).SupportsThinking
	if len(supportsThinkingOpt) > 0 {
		supportsThinking = supportsThinkingOpt[0]
	}
	thinkingBudget := req.ThinkingBudget
	if strings.EqualFold(strings.TrimSpace(req.ReasoningEffort), "off") {
		thinkingBudget = 0
	} else if thinkingBudget <= 0 && supportsThinking {
		if effort, ok := normalizedReasoningEffort(req.ReasoningEffort); ok {
			switch effort {
			case "low":
				thinkingBudget = 2048
			case "medium":
				thinkingBudget = 4096
			case "high":
				thinkingBudget = 8192
			case "max":
				thinkingBudget = 16000
			}
			if req.MaxTokens > 1024 && thinkingBudget >= req.MaxTokens {
				thinkingBudget = req.MaxTokens - 1
			}
		}
	}
	if thinkingBudget >= 1024 && maxTok > thinkingBudget {
		out.Thinking = &anthropicThinkingCfg{
			Type:         "enabled",
			BudgetTokens: thinkingBudget,
		}
	}
	return out
}

// normalizeAnthropicMessages deep-clones messages, strips unsigned reasoning blocks
// created by non-Anthropic slots (e.g., DeepSeek/OpenAI in Hybrid mode), and merges
// adjacent messages of the same role so Anthropic's strict alternation invariant holds.
func normalizeAnthropicMessages(msgs []ir.Message) []anthropicWireMessage {
	var out []anthropicWireMessage
	for _, m := range msgs {
		var clean []ir.ContentBlock
		for _, b := range m.Content {
			cp := b.Clone()
			cp.CacheControl = nil
			if cp.Type == ir.BlockThinking && cp.Signature == "" {
				// Unsigned thinking came from an OpenAI/DeepSeek slot; omit rather than trigger HTTP 400.
				continue
			}
			if cp.Type == ir.BlockRedactedThinking && cp.Data == "" {
				continue
			}
			if cp.Type == ir.BlockText && cp.Text == "" {
				continue
			}
			clean = append(clean, cp)
		}
		if len(clean) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1].Role == m.Role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, clean...)
		} else {
			out = append(out, anthropicWireMessage{
				Role:    m.Role,
				Content: anthropicContentBlocks(clean),
			})
		}
	}
	return out
}

func streamAnthropic(
	ctx context.Context,
	httpClient *http.Client,
	baseURL, apiKey string,
	req ChatRequest,
	enableCache bool,
	cb StreamCallbacks,
	supportsThinkingOpt ...bool,
) (ir.Message, error) {
	payload := buildAnthropicPayload(req, enableCache, supportsThinkingOpt...)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ir.Message{}, err
	}

	endpoint := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(endpoint, "/v1") {
		endpoint += "/v1"
	}
	endpoint += "/messages"

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return ir.Message{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	httpReq.Header.Set("anthropic-beta", "prompt-caching-2024-07-31")
	httpReq.Header.Set("X-ProxyStacks-Client", "pxs/"+config.Version)
	if req.SessionID != "" {
		httpReq.Header.Set("X-ProxyStacks-Session-ID", req.SessionID)
	}
	if apiKey != "" {
		httpReq.Header.Set("x-api-key", apiKey)
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return ir.Message{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return ir.Message{}, &APIError{
			StatusCode: resp.StatusCode,
			Body:       string(raw),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	return parseAnthropicSSE(resp.Body, req.Model, cb)
}

type partialAnthropicBlock struct {
	block   ir.ContentBlock
	jsonBuf strings.Builder
	emitted bool
}

func parseAnthropicSSE(r io.Reader, fallbackModel string, cb StreamCallbacks) (ir.Message, error) {
	msg := ir.Message{
		ID:         uuidv7.New(),
		Role:       ir.RoleAssistant,
		Model:      fallbackModel,
		StopReason: ir.StopEndTurn,
		CreatedAt:  time.Now().UTC(),
	}

	blocks := make(map[int]*partialAnthropicBlock)
	maxIdx := -1

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)

	var eventType string
	var dataLines []string

	flushEvent := func() error {
		if len(dataLines) == 0 {
			eventType = ""
			return nil
		}
		raw := strings.Join(dataLines, "\n")
		ev := eventType
		dataLines = dataLines[:0]
		eventType = ""

		if raw == "[DONE]" {
			return nil
		}

		var env struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message struct {
				ID    string   `json:"id"`
				Model string   `json:"model"`
				Usage ir.Usage `json:"usage"`
			} `json:"message"`
			ContentBlock struct {
				Type      ir.BlockType    `json:"type"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Text      string          `json:"text"`
				Thinking  string          `json:"thinking"`
				Signature string          `json:"signature"`
				Data      string          `json:"data"`
				Input     json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta struct {
				Type        string        `json:"type"`
				Text        string        `json:"text"`
				Thinking    string        `json:"thinking"`
				Signature   string        `json:"signature"`
				PartialJSON string        `json:"partial_json"`
				StopReason  ir.StopReason `json:"stop_reason"`
			} `json:"delta"`
			Usage ir.Usage `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return nil
		}
		kind := ev
		if kind == "" {
			kind = env.Type
		}

		switch kind {
		case "message_start":
			if env.Message.ID != "" {
				msg.ID = env.Message.ID
			}
			if env.Message.Model != "" {
				msg.Model = env.Message.Model
			}
			msg.Usage = msg.Usage.Add(env.Message.Usage)

		case "content_block_start":
			idx := env.Index
			if idx > maxIdx {
				maxIdx = idx
			}
			pb := &partialAnthropicBlock{
				block: ir.ContentBlock{
					Type:      env.ContentBlock.Type,
					ID:        env.ContentBlock.ID,
					Name:      env.ContentBlock.Name,
					Text:      env.ContentBlock.Text,
					Thinking:  env.ContentBlock.Thinking,
					Signature: env.ContentBlock.Signature,
					Data:      env.ContentBlock.Data,
				},
			}
			if len(env.ContentBlock.Input) > 0 && string(env.ContentBlock.Input) != "{}" {
				pb.jsonBuf.Write(env.ContentBlock.Input)
			}
			blocks[idx] = pb
			if pb.block.Text != "" && cb.OnTextDelta != nil {
				cb.OnTextDelta(pb.block.Text)
			}
			if pb.block.Thinking != "" && cb.OnThinkingDelta != nil {
				cb.OnThinkingDelta(pb.block.Thinking)
			}

		case "content_block_delta":
			pb, ok := blocks[env.Index]
			if !ok {
				pb = &partialAnthropicBlock{block: ir.ContentBlock{Type: ir.BlockText}}
				blocks[env.Index] = pb
				if env.Index > maxIdx {
					maxIdx = env.Index
				}
			}
			switch env.Delta.Type {
			case "text_delta":
				pb.block.Text += env.Delta.Text
				if cb.OnTextDelta != nil && env.Delta.Text != "" {
					cb.OnTextDelta(env.Delta.Text)
				}
			case "thinking_delta":
				pb.block.Thinking += env.Delta.Thinking
				if cb.OnThinkingDelta != nil && env.Delta.Thinking != "" {
					cb.OnThinkingDelta(env.Delta.Thinking)
				}
			case "signature_delta":
				pb.block.Signature += env.Delta.Signature
			case "input_json_delta":
				pb.jsonBuf.WriteString(env.Delta.PartialJSON)
			}

		case "content_block_stop":
			pb, ok := blocks[env.Index]
			if ok && !pb.emitted {
				finalizeAnthropicBlock(pb)
				pb.emitted = true
				// Fire early tool execution before the rest of the SSE stream finishes!
				if pb.block.Type == ir.BlockToolUse && cb.OnToolUseReady != nil {
					cb.OnToolUseReady(pb.block.Clone())
				}
			}

		case "message_delta":
			if env.Delta.StopReason != "" {
				msg.StopReason = env.Delta.StopReason
			}
			if env.Usage.OutputTokens > msg.Usage.OutputTokens {
				msg.Usage.OutputTokens = env.Usage.OutputTokens
			}
			if env.Usage.InputTokens > 0 && msg.Usage.InputTokens == 0 {
				msg.Usage.InputTokens = env.Usage.InputTokens
			}

		case "error":
			return fmt.Errorf("anthropic stream error (%s): %s", env.Error.Type, env.Error.Message)
		}
		return nil
	}

	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if err := flushEvent(); err != nil {
				return msg, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := flushEvent(); err != nil {
		return msg, err
	}
	if err := sc.Err(); err != nil {
		return msg, err
	}

	for i := 0; i <= maxIdx; i++ {
		pb, ok := blocks[i]
		if !ok {
			continue
		}
		if !pb.emitted {
			finalizeAnthropicBlock(pb)
			pb.emitted = true
			if pb.block.Type == ir.BlockToolUse && cb.OnToolUseReady != nil {
				cb.OnToolUseReady(pb.block.Clone())
			}
		}
		msg.Content = append(msg.Content, pb.block)
	}
	if len(msg.ToolUseBlocks()) > 0 && msg.StopReason == ir.StopEndTurn {
		msg.StopReason = ir.StopToolUse
	}
	return msg, nil
}

func finalizeAnthropicBlock(pb *partialAnthropicBlock) {
	if pb.block.Type != ir.BlockToolUse {
		return
	}
	raw := strings.TrimSpace(pb.jsonBuf.String())
	if raw == "" {
		pb.block.Input = json.RawMessage(`{}`)
		return
	}
	if json.Valid([]byte(raw)) {
		pb.block.Input = json.RawMessage(raw)
	} else {
		// Preserve malformed JSON string inside an object so tool executor can report a clean schema error.
		fallback, _ := json.Marshal(map[string]string{"_invalid_json": raw})
		pb.block.Input = fallback
	}
}

func parseRetryAfter(hdr string) time.Duration {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0
	}
	if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}
