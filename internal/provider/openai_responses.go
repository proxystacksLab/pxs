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

type responsesToolSpec struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type responsesReasoning struct {
	Effort string `json:"effort"`
}

type responsesTextFormat struct {
	Type   string          `json:"type"`
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

type responsesText struct {
	Format responsesTextFormat `json:"format"`
}

type responsesWireRequest struct {
	Model           string              `json:"model"`
	Instructions    string              `json:"instructions,omitempty"`
	Input           []map[string]any    `json:"input"`
	Tools           []responsesToolSpec `json:"tools,omitempty"`
	MaxOutputTokens int                 `json:"max_output_tokens,omitempty"`
	Stream          bool                `json:"stream"`
	PromptCacheKey  string              `json:"prompt_cache_key,omitempty"`
	Reasoning       *responsesReasoning `json:"reasoning,omitempty"`
	Text            *responsesText      `json:"text,omitempty"`
}

func responsesImageURL(b ir.ContentBlock) string {
	return "data:" + b.MediaType + ";base64," + b.Data
}

func responsesInputImagePart(b ir.ContentBlock) map[string]any {
	return map[string]any{
		"type":      "input_image",
		"image_url": responsesImageURL(b),
	}
}

func buildResponsesPayload(req ChatRequest, baseURL string) responsesWireRequest {
	instructions := strings.TrimSpace(req.SystemStatic)
	if sp := strings.TrimSpace(req.SystemProject); sp != "" {
		if instructions != "" {
			instructions += "\n\n" + sp
		} else {
			instructions = sp
		}
	}

	var input []map[string]any
	for _, m := range req.Messages {
		switch m.Role {
		case ir.RoleUser:
			var texts []string
			var userParts []map[string]any
			hasUserImage := false
			for _, b := range m.Content {
				switch b.Type {
				case ir.BlockToolResult:
					out := b.ResultText()
					if out == "" {
						out = "(empty output)"
					}
					input = append(input, map[string]any{
						"type":    "function_call_output",
						"call_id": b.ToolUseID,
						"output":  out,
					})
					var toolImages []map[string]any
					for _, c := range b.Content {
						if c.Type == ir.BlockImage {
							toolImages = append(toolImages, responsesInputImagePart(c))
						}
					}
					if len(toolImages) > 0 {
						input = append(input, map[string]any{
							"type":    "message",
							"role":    "user",
							"content": toolImages,
						})
					}
				case ir.BlockText:
					if b.Text != "" {
						texts = append(texts, b.Text)
						userParts = append(userParts, map[string]any{
							"type": "input_text",
							"text": b.Text,
						})
					}
				case ir.BlockImage:
					hasUserImage = true
					userParts = append(userParts, responsesInputImagePart(b))
				}
			}
			if hasUserImage {
				if len(userParts) > 0 {
					input = append(input, map[string]any{
						"type":    "message",
						"role":    "user",
						"content": userParts,
					})
				}
			} else if len(texts) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": strings.Join(texts, "\n"),
				})
			}

		case ir.RoleAssistant:
			var texts []string
			var calls []ir.ContentBlock
			for _, b := range m.Content {
				switch b.Type {
				case ir.BlockText:
					if b.Text != "" {
						texts = append(texts, b.Text)
					}
				case ir.BlockToolUse:
					calls = append(calls, b)
				}
			}
			if len(texts) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": strings.Join(texts, "\n"),
				})
			}
			for _, c := range calls {
				args := strings.TrimSpace(string(c.Input))
				if args == "" {
					args = "{}"
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   c.ID,
					"name":      c.Name,
					"arguments": args,
				})
			}
		}
	}

	var tools []responsesToolSpec
	for _, t := range req.Tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, responsesToolSpec{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  schema,
		})
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = 8192
	}

	out := responsesWireRequest{
		Model:           req.Model,
		Instructions:    instructions,
		Input:           input,
		Tools:           tools,
		MaxOutputTokens: maxTok,
		Stream:          true,
	}
	if req.SessionID != "" && isProxyStacksOrOpenAI(baseURL) {
		out.PromptCacheKey = req.SessionID
	}
	if effort, ok := normalizedReasoningEffort(req.ReasoningEffort); ok {
		if effort == "max" {
			effort = "high"
		}
		out.Reasoning = &responsesReasoning{Effort: effort}
	}
	if schema, ok := validJSONSchema(req.JSONSchema); ok {
		out.Text = &responsesText{Format: responsesTextFormat{
			Type:   "json_schema",
			Name:   "pxs_response",
			Schema: schema,
		}}
	}
	return out
}

func isProxyStacksOrOpenAI(baseURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseURL))
	return strings.Contains(lower, "proxystacks") || strings.Contains(lower, "api.openai.com")
}

func streamOpenAIResponses(
	ctx context.Context,
	httpClient *http.Client,
	baseURL, apiKey string,
	req ChatRequest,
	cb StreamCallbacks,
) (ir.Message, error) {
	payload := buildResponsesPayload(req, baseURL)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ir.Message{}, err
	}

	endpoint := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(endpoint, "/v1") {
		endpoint += "/v1"
	}
	endpoint += "/responses"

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

	return parseResponsesSSE(resp.Body, req.Model, cb)
}

func parseResponsesSSE(r io.Reader, fallbackModel string, cb StreamCallbacks) (ir.Message, error) {
	msg := ir.Message{
		ID:         uuidv7.New(),
		Role:       ir.RoleAssistant,
		Model:      fallbackModel,
		StopReason: ir.StopEndTurn,
		CreatedAt:  time.Now().UTC(),
	}

	var textBuf strings.Builder
	var thinkingBuf strings.Builder
	callsByItemID := make(map[string]*partialOpenAITool)
	var callOrder []*partialOpenAITool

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
			Type   string `json:"type"`
			ItemID string `json:"item_id"`
			Delta  string `json:"delta"`
			Item   struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Response struct {
				ID     string `json:"id"`
				Model  string `json:"model"`
				Status string `json:"status"`
				Usage  *struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					InputTokensDetails *struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
			Error *struct {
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
		case "response.output_text.delta":
			if env.Delta != "" {
				textBuf.WriteString(env.Delta)
				if cb.OnTextDelta != nil {
					cb.OnTextDelta(env.Delta)
				}
			}

		case "response.reasoning_summary_text.delta", "response.reasoning.delta":
			if env.Delta != "" {
				thinkingBuf.WriteString(env.Delta)
				if cb.OnThinkingDelta != nil {
					cb.OnThinkingDelta(env.Delta)
				}
			}

		case "response.output_item.added":
			if env.Item.Type == "function_call" {
				key := env.Item.ID
				if key == "" {
					key = env.Item.CallID
				}
				pt := &partialOpenAITool{
					id:   env.Item.CallID,
					name: env.Item.Name,
				}
				if pt.id == "" {
					pt.id = env.Item.ID
				}
				if env.Item.Arguments != "" {
					pt.argsBuf.WriteString(env.Item.Arguments)
				}
				callsByItemID[key] = pt
				callOrder = append(callOrder, pt)
			}

		case "response.function_call_arguments.delta":
			pt, ok := callsByItemID[env.ItemID]
			if ok && env.Delta != "" {
				pt.argsBuf.WriteString(env.Delta)
			}

		case "response.output_item.done":
			if env.Item.Type == "function_call" {
				key := env.Item.ID
				if key == "" {
					key = env.Item.CallID
				}
				pt, ok := callsByItemID[key]
				if !ok {
					pt = &partialOpenAITool{id: env.Item.CallID, name: env.Item.Name}
					callsByItemID[key] = pt
					callOrder = append(callOrder, pt)
				}
				if env.Item.CallID != "" {
					pt.id = env.Item.CallID
				}
				if env.Item.Name != "" {
					pt.name = env.Item.Name
				}
				if pt.argsBuf.Len() == 0 && env.Item.Arguments != "" {
					pt.argsBuf.WriteString(env.Item.Arguments)
				}
				if !pt.emitted && pt.name != "" {
					pt.emitted = true
					if cb.OnToolUseReady != nil {
						cb.OnToolUseReady(pt.toBlock())
					}
				}
			}

		case "response.completed":
			if env.Response.ID != "" {
				msg.ID = env.Response.ID
			}
			if env.Response.Model != "" {
				msg.Model = env.Response.Model
			}
			if env.Response.Status == "incomplete" {
				msg.StopReason = ir.StopMaxTokens
			}
			if env.Response.Usage != nil {
				cached := 0
				if env.Response.Usage.InputTokensDetails != nil {
					cached = env.Response.Usage.InputTokensDetails.CachedTokens
				}
				uncached := env.Response.Usage.InputTokens - cached
				if uncached < 0 {
					uncached = 0
				}
				msg.Usage = ir.Usage{
					InputTokens:          uncached,
					CacheReadInputTokens: cached,
					OutputTokens:         env.Response.Usage.OutputTokens,
				}
			}

		case "error", "response.failed":
			if env.Error != nil && env.Error.Message != "" {
				return fmt.Errorf("responses stream error: %s", env.Error.Message)
			}
			return fmt.Errorf("responses stream failed")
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

	if thinkingBuf.Len() > 0 {
		msg.Content = append(msg.Content, ir.ThinkingBlock(thinkingBuf.String(), ""))
	}
	if textBuf.Len() > 0 {
		msg.Content = append(msg.Content, ir.TextBlock(textBuf.String()))
	}
	for _, pt := range callOrder {
		if pt.name == "" {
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
