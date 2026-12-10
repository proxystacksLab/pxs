package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
)

type openAIFunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAIToolSpec struct {
	Type     string            `json:"type"`
	Function openAIFunctionDef `json:"function"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIWireMessage struct {
	Role             string           `json:"role"`
	Content          any              `json:"content,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIJSONSchemaPayload struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

type openAIResponseFormat struct {
	Type       string                  `json:"type"`
	JSONSchema openAIJSONSchemaPayload `json:"json_schema"`
}

type openAIWireRequest struct {
	Model           string                `json:"model"`
	Messages        []openAIWireMessage   `json:"messages"`
	Tools           []openAIToolSpec      `json:"tools,omitempty"`
	MaxTokens       int                   `json:"max_completion_tokens,omitempty"`
	Stream          bool                  `json:"stream"`
	StreamOptions   openAIStreamOptions   `json:"stream_options"`
	PromptCacheKey  string                `json:"prompt_cache_key,omitempty"`
	ReasoningEffort string                `json:"reasoning_effort,omitempty"`
	ResponseFormat  *openAIResponseFormat `json:"response_format,omitempty"`
}

// buildOpenAIPayload converts canonical Anthropic-superset IR messages into
// prefix-cache-friendly OpenAI Chat Completions wire format.
func openAIModelSupportsReasoning(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(lower, "o1") ||
		strings.HasPrefix(lower, "o3") ||
		strings.HasPrefix(lower, "o4") ||
		strings.HasPrefix(lower, "gpt-5") ||
		strings.Contains(lower, "codex")
}

func openAIImagePart(b ir.ContentBlock) openAIContentPart {
	return openAIContentPart{
		Type: "image_url",
		ImageURL: &openAIImageURL{
			URL: "data:" + b.MediaType + ";base64," + b.Data,
		},
	}
}

func openAIToolResultImageParts(b ir.ContentBlock) []openAIContentPart {
	var parts []openAIContentPart
	for _, c := range b.Content {
		if c.Type == ir.BlockImage {
			parts = append(parts, openAIImagePart(c))
		}
	}
	return parts
}

func buildOpenAIPayload(req ChatRequest, supportsThinkingOpt ...bool) openAIWireRequest {
	var msgs []openAIWireMessage

	// Keep static + project system instructions byte-stable at index 0 for automatic prefix KV caching.
	sysCombined := strings.TrimSpace(req.SystemStatic)
	if strings.TrimSpace(req.SystemProject) != "" {
		if sysCombined != "" {
			sysCombined += "\n\n" + strings.TrimSpace(req.SystemProject)
		} else {
			sysCombined = strings.TrimSpace(req.SystemProject)
		}
	}
	if sysCombined != "" {
		msgs = append(msgs, openAIWireMessage{
			Role:    "system",
			Content: sysCombined,
		})
	}

	for _, m := range req.Messages {
		switch m.Role {
		case ir.RoleUser:
			var userTextParts []string
			var userParts []openAIContentPart
			var toolImageParts []openAIContentPart
			hasUserImage := false
			for _, b := range m.Content {
				switch b.Type {
				case ir.BlockToolResult:
					outText := b.ResultText()
					if outText == "" {
						outText = "(empty output)"
					}
					msgs = append(msgs, openAIWireMessage{
						Role:       "tool",
						ToolCallID: b.ToolUseID,
						Content:    outText,
					})
					toolImageParts = append(toolImageParts, openAIToolResultImageParts(b)...)
				case ir.BlockText:
					if b.Text != "" {
						userTextParts = append(userTextParts, b.Text)
						userParts = append(userParts, openAIContentPart{Type: "text", Text: b.Text})
					}
				case ir.BlockImage:
					hasUserImage = true
					userParts = append(userParts, openAIImagePart(b))
				}
			}
			if len(toolImageParts) > 0 {
				content := make([]openAIContentPart, 0, len(toolImageParts)+1)
				content = append(content, openAIContentPart{Type: "text", Text: "[Tool image attachment]"})
				content = append(content, toolImageParts...)
				msgs = append(msgs, openAIWireMessage{Role: "user", Content: content})
			}
			if hasUserImage {
				if len(userParts) > 0 {
					msgs = append(msgs, openAIWireMessage{Role: "user", Content: userParts})
				}
			} else if len(userTextParts) > 0 {
				msgs = append(msgs, openAIWireMessage{
					Role:    "user",
					Content: strings.Join(userTextParts, "\n"),
				})
			}

		case ir.RoleAssistant:
			var textParts []string
			var thinkingParts []string
			var calls []openAIToolCall
			for _, b := range m.Content {
				switch b.Type {
				case ir.BlockText:
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case ir.BlockThinking:
					if b.Thinking != "" {
						thinkingParts = append(thinkingParts, b.Thinking)
					}
				case ir.BlockToolUse:
					args := string(b.Input)
					if strings.TrimSpace(args) == "" {
						args = "{}"
					}
					var tc openAIToolCall
					tc.ID = b.ID
					tc.Type = "function"
					tc.Function.Name = b.Name
					tc.Function.Arguments = args
					calls = append(calls, tc)
				}
			}
			if len(textParts) > 0 || len(calls) > 0 || len(thinkingParts) > 0 {
				wm := openAIWireMessage{
					Role:      "assistant",
					ToolCalls: calls,
				}
				if text := strings.Join(textParts, "\n"); text != "" {
					wm.Content = text
				}
				if len(thinkingParts) > 0 && strings.Contains(strings.ToLower(req.Model), "deepseek") {
					wm.ReasoningContent = strings.Join(thinkingParts, "\n")
				}
				msgs = append(msgs, wm)
			}
		}
	}

	var tools []openAIToolSpec
	for _, t := range req.Tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, openAIToolSpec{
			Type: "function",
			Function: openAIFunctionDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  schema,
			},
		})
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = 8192
	}

	out := openAIWireRequest{
		Model:         req.Model,
		Messages:      msgs,
		Tools:         tools,
		MaxTokens:     maxTok,
		Stream:        true,
		StreamOptions: openAIStreamOptions{IncludeUsage: true},
	}

	supportsReasoning := openAIModelSupportsReasoning(req.Model)
	if len(supportsThinkingOpt) > 0 {
		supportsReasoning = supportsReasoning || supportsThinkingOpt[0]
	}
	if effort, ok := normalizedReasoningEffort(req.ReasoningEffort); ok && supportsReasoning {
		if effort == "max" {
			effort = "high"
		}
		out.ReasoningEffort = effort
	}
	if schema, ok := validJSONSchema(req.JSONSchema); ok {
		out.ResponseFormat = &openAIResponseFormat{
			Type: "json_schema",
			JSONSchema: openAIJSONSchemaPayload{
				Name:   "pxs_response",
				Schema: schema,
			},
		}
	}
	return out
}

func streamOpenAI(
	ctx context.Context,
	httpClient *http.Client,
	baseURL, apiKey string,
	req ChatRequest,
	cb StreamCallbacks,
	supportsThinkingOpt ...bool,
) (ir.Message, error) {
	payload := buildOpenAIPayload(req, supportsThinkingOpt...)
	if req.SessionID != "" && isProxyStacksOrOpenAI(baseURL) {
		payload.PromptCacheKey = req.SessionID
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ir.Message{}, err
	}

	endpoint := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(endpoint, "/v1") {
		endpoint += "/v1"
	}
	endpoint += "/chat/completions"

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return ir.Message{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("X-ProxyStacks-Client", "pxs/"+config.Version)
	if req.SessionID != "" {
		httpReq.Header.Set("X-ProxyStacks-Session-ID", req.SessionID)
	}
	if apiKey != "" {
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

	return parseOpenAISSE(resp.Body, req.Model, cb)
}

type partialOpenAITool struct {
	id      string
	name    string
	argsBuf strings.Builder
	emitted bool
}

func (pt *partialOpenAITool) toBlock() ir.ContentBlock {
	id := pt.id
	if id == "" {
		id = "call_" + uuidv7.New()[:8]
	}
	raw := strings.TrimSpace(pt.argsBuf.String())
	var input json.RawMessage
	if raw == "" {
		input = json.RawMessage(`{}`)
	} else if json.Valid([]byte(raw)) {
		input = json.RawMessage(raw)
	} else {
		fallback, _ := json.Marshal(map[string]string{"_invalid_json": raw})
		input = fallback
	}
	return ir.ToolUse(id, pt.name, input)
}

func parseOpenAISSE(r io.Reader, fallbackModel string, cb StreamCallbacks) (ir.Message, error) {
	msg := ir.Message{
		ID:         uuidv7.New(),
		Role:       ir.RoleAssistant,
		Model:      fallbackModel,
		StopReason: ir.StopEndTurn,
		CreatedAt:  time.Now().UTC(),
	}

	var textBuf strings.Builder
	var thinkingBuf strings.Builder
	toolMap := make(map[int]*partialOpenAITool)
	maxToolIdx := -1

	emitCompletedBefore := func(currentIdx int) {
		for i := 0; i < currentIdx; i++ {
			pt, ok := toolMap[i]
			if ok && !pt.emitted && pt.name != "" {
				pt.emitted = true
				if cb.OnToolUseReady != nil {
					cb.OnToolUseReady(pt.toBlock())
				}
			}
		}
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "[DONE]" {
			break
		}

		var chunk struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}

		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return msg, fmt.Errorf("openai stream error: %s", chunk.Error.Message)
		}
		if chunk.ID != "" {
			msg.ID = chunk.ID
		}
		if chunk.Model != "" {
			msg.Model = chunk.Model
		}
		if chunk.Usage != nil {
			cached := 0
			if chunk.Usage.PromptTokensDetails != nil {
				cached = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			uncached := chunk.Usage.PromptTokens - cached
			if uncached < 0 {
				uncached = 0
			}
			msg.Usage = ir.Usage{
				InputTokens:          uncached,
				CacheReadInputTokens: cached,
				OutputTokens:         chunk.Usage.CompletionTokens,
			}
		}

		for _, ch := range chunk.Choices {
			if ch.Delta.ReasoningContent != "" {
				thinkingBuf.WriteString(ch.Delta.ReasoningContent)
				if cb.OnThinkingDelta != nil {
					cb.OnThinkingDelta(ch.Delta.ReasoningContent)
				}
			}
			if ch.Delta.Reasoning != "" {
				thinkingBuf.WriteString(ch.Delta.Reasoning)
				if cb.OnThinkingDelta != nil {
					cb.OnThinkingDelta(ch.Delta.Reasoning)
				}
			}
			if ch.Delta.Content != "" {
				textBuf.WriteString(ch.Delta.Content)
				if cb.OnTextDelta != nil {
					cb.OnTextDelta(ch.Delta.Content)
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index > maxToolIdx {
					maxToolIdx = tc.Index
				}
				emitCompletedBefore(tc.Index)
				pt, ok := toolMap[tc.Index]
				if !ok {
					pt = &partialOpenAITool{}
					toolMap[tc.Index] = pt
				}
				if tc.ID != "" {
					pt.id = tc.ID
				}
				if tc.Function.Name != "" {
					pt.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					pt.argsBuf.WriteString(tc.Function.Arguments)
				}
			}
			switch ch.FinishReason {
			case "tool_calls":
				msg.StopReason = ir.StopToolUse
			case "length":
				msg.StopReason = ir.StopMaxTokens
			case "stop":
				msg.StopReason = ir.StopEndTurn
			}
		}
	}
	if err := sc.Err(); err != nil {
		return msg, err
	}

	if thinkingBuf.Len() > 0 {
		msg.Content = append(msg.Content, ir.ThinkingBlock(thinkingBuf.String(), ""))
	}
	if textBuf.Len() > 0 {
		msg.Content = append(msg.Content, ir.TextBlock(textBuf.String()))
	}
	for i := 0; i <= maxToolIdx; i++ {
		pt, ok := toolMap[i]
		if !ok || pt.name == "" {
			continue
		}
		blk := pt.toBlock()
		if !pt.emitted {
			pt.emitted = true
			if cb.OnToolUseReady != nil {
				cb.OnToolUseReady(blk.Clone())
			}
		}
		msg.Content = append(msg.Content, blk)
	}
	if len(msg.ToolUseBlocks()) > 0 && msg.StopReason == ir.StopEndTurn {
		msg.StopReason = ir.StopToolUse
	}
	return msg, nil
}
