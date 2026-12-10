package provider_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/provider"
)

func TestAnthropicAndOpenAISSEProtocolsAndCacheBreakpoints(t *testing.T) {
	var capturedAnthropicBody []byte
	var capturedSessionHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			capturedSessionHeader = r.Header.Get("X-ProxyStacks-Session-ID")
			capturedAnthropicBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)

			events := []string{
				`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":100,"cache_read_input_tokens":900,"cache_creation_input_tokens":50}}}`,
				`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Inspecting repo..."}}`,
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`,
				`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
				`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"Read"}}`,
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":"}}`,
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"go.mod\"}"}}`,
				`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":1}`,
				`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
				`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Reading module."}}`,
				`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":2}`,
				`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`,
				`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
			}
			for _, ev := range events {
				_, _ = fmt.Fprintf(w, "%s\n\n", ev)
				if flusher != nil {
					flusher.Flush()
				}
			}

		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			chunks := []string{
				`data: {"id":"chatcmpl_1","model":"deepseek-v4.1-flash","choices":[{"delta":{"reasoning_content":"Fast scan"}}]}`,
				`data: {"id":"chatcmpl_1","model":"deepseek-v4.1-flash","choices":[{"delta":{"content":"Done!"}}]}`,
				`data: {"id":"chatcmpl_1","model":"deepseek-v4.1-flash","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":500,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":400}}}`,
				`data: [DONE]`,
			}
			for _, ch := range chunks {
				_, _ = fmt.Fprintf(w, "%s\n\n", ch)
			}

		case "/v1/credits":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"balance_usd": 88.50}`))
		}
	}))
	defer srv.Close()

	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-pxs-test"

	router := provider.NewRouter(cfg)

	// 1. Test Anthropic SSE + early OnToolUseReady firing BEFORE text block arrives!
	earlyToolFiredBeforeText := false
	sawText := false

	// Include an unsigned DeepSeek thinking block in history to verify cross-model sanitization
	history := []ir.Message{
		{
			ID:   "prev_asst",
			Role: ir.RoleAssistant,
			Content: []ir.ContentBlock{
				ir.ThinkingBlock("unsigned reasoning from deepseek", ""),
				ir.TextBlock("Earlier step."),
			},
		},
		ir.NewUserText("u1", "Read go.mod"),
	}

	msg, cost, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID:     "sess_sticky_123",
		Slot:          provider.SlotMain,
		SystemStatic:  "Static rules",
		SystemProject: "Project AGENTS.md",
		Tools: []provider.ToolSpec{
			{Name: "Read", Description: "Read file", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Name: "Grep", Description: "Grep file", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		Messages: history,
	}, provider.StreamCallbacks{
		OnTextDelta: func(string) {
			sawText = true
		},
		OnToolUseReady: func(b ir.ContentBlock) {
			if b.Name == "Read" && !sawText {
				earlyToolFiredBeforeText = true
			}
		},
	})
	if err != nil {
		t.Fatalf("Anthropic StreamChat failed: %v", err)
	}
	if !earlyToolFiredBeforeText {
		t.Fatal("expected OnToolUseReady to fire live on content_block_stop BEFORE subsequent text block")
	}
	if capturedSessionHeader != "sess_sticky_123" {
		t.Fatalf("expected X-ProxyStacks-Session-ID header, got %q", capturedSessionHeader)
	}
	// Verify exactly 4 cache_control markers placed (Anthropic's hard maximum!)
	markerCount := strings.Count(string(capturedAnthropicBody), `"cache_control"`)
	if markerCount != 4 {
		t.Fatalf("expected exactly 4 cache_control breakpoints, got %d in %s", markerCount, string(capturedAnthropicBody))
	}
	// Verify unsigned thinking block from prior OpenAI/DeepSeek turn was stripped cleanly
	if strings.Contains(string(capturedAnthropicBody), "unsigned reasoning from deepseek") {
		t.Fatal("expected unsigned non-Anthropic thinking block to be stripped before /v1/messages")
	}
	if msg.Usage.CacheReadInputTokens != 900 || cost.SavedPercent() < 70 {
		t.Fatalf("unexpected usage/cost calculation: usage=%+v cost=%+v", msg.Usage, cost)
	}

	// 2. Test OpenAI /v1/chat/completions SSE via SlotFast (deepseek-v4.1-flash)
	fastMsg, fastCost, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID: "sess_sticky_123",
		Slot:      provider.SlotFast,
		Messages:  []ir.Message{ir.NewUserText("u2", "Quick scan")},
	}, provider.StreamCallbacks{})
	if err != nil {
		t.Fatalf("OpenAI StreamChat failed: %v", err)
	}
	if fastMsg.PlainText() != "Done!" || fastMsg.Usage.CacheReadInputTokens != 400 {
		t.Fatalf("unexpected OpenAI parsed message: %+v", fastMsg)
	}
	if fastCost.SavedViaRoutingUSD <= 0 {
		t.Fatalf("expected positive SavedViaRoutingUSD on SlotFast vs Opus baseline, got %+v", fastCost)
	}
}

func TestRouterFallbackFromFastToMainOn503(t *testing.T) {
	var fastHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			fastHits.Add(1)
			http.Error(w, `{"error":"upstream overloaded"}`, http.StatusServiceUnavailable)
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_fb\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":50}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Recovered on main slot\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
	}))
	defer srv.Close()

	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"

	router := provider.NewRouter(cfg)
	router.SetRetryBaseDelay(2 * time.Millisecond)

	msg, _, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID: "sess_fb",
		Slot:      provider.SlotFast,
		Messages:  []ir.Message{ir.NewUserText("u1", "hi")},
	}, provider.StreamCallbacks{})
	if err != nil {
		t.Fatalf("expected fallback to SlotMain to succeed, got err: %v", err)
	}
	if fastHits.Load() != 3 {
		t.Fatalf("expected 3 attempts on SlotFast before fallback, got %d", fastHits.Load())
	}
	if msg.PlainText() != "Recovered on main slot" {
		t.Fatalf("unexpected fallback message text: %q", msg.PlainText())
	}
}

func TestOpenAIResponsesWireAndTopupURL(t *testing.T) {
	var sawResponsesReq bool
	var capturedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/credits":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"balance_usd": 0.25, "topup_url": "https://proxystacks.com/topup"}`))
		case "/v1/responses":
			sawResponsesReq = true
			raw, _ := io.ReadAll(r.Body)
			capturedBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			events := []string{
				"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"Thinking...\"}",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Checking go.mod.\"}",
				"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_rsp_1\",\"name\":\"Read\"}}",
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"delta\":\"{\\\"file_path\\\":\\\"go.mod\\\"}\"}",
				"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_rsp_1\",\"name\":\"Read\"}}",
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_99\",\"model\":\"gpt-5.3-codex\",\"status\":\"completed\",\"usage\":{\"input_tokens\":100,\"output_tokens\":20,\"input_tokens_details\":{\"cached_tokens\":80}}}}",
			}
			for _, ev := range events {
				_, _ = fmt.Fprintf(w, "%s\n\n", ev)
			}
		}
	}))
	defer srv.Close()

	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-resp"
	cfg.WireProtocol = "responses"

	router := provider.NewRouter(cfg)
	gotBalCh := make(chan float64, 1)
	router.FetchBalanceAsync(context.Background(), func(b float64) { gotBalCh <- b })
	if bal := <-gotBalCh; bal != 0.25 || router.LastTopupURL() != "https://proxystacks.com/topup" {
		t.Fatalf("unexpected credits/topup: bal=%v url=%q", bal, router.LastTopupURL())
	}

	var earlyCalled atomic.Bool
	msg, _, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID:    "sess_resp",
		Slot:         provider.SlotPlan,
		SystemStatic: "Static",
		Messages:     []ir.Message{ir.NewUserText("u1", "inspect go.mod")},
		Tools:        []provider.ToolSpec{{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}, provider.StreamCallbacks{
		OnToolUseReady: func(b ir.ContentBlock) {
			if b.ID == "call_rsp_1" && b.Name == "Read" {
				earlyCalled.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("WireOpenAIResponses failed: %v", err)
	}
	if !sawResponsesReq || !earlyCalled.Load() {
		t.Fatalf("expected /v1/responses + early OnToolUseReady, sawReq=%v early=%v", sawResponsesReq, earlyCalled.Load())
	}
	if strings.Contains(capturedBody, "prompt_cache_key") {
		t.Fatal("expected prompt_cache_key to be omitted on non-proxystacks/non-openai host")
	}
	if msg.PlainText() != "Checking go.mod." || msg.Usage.CacheReadInputTokens != 80 || msg.Usage.InputTokens != 20 {
		t.Fatalf("unexpected Responses API parsed message: %+v", msg)
	}
}

func TestWirePayloadsSerializeImagesReasoningEffortAndJSONSchema(t *testing.T) {
	var capturedOpenAI string
	var capturedAnthropic string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/chat/completions":
			capturedOpenAI = string(raw)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl_img\",\"model\":\"gpt-5.3-codex\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl_img\",\"model\":\"gpt-5.3-codex\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		case "/v1/messages":
			capturedAnthropic = string(raw)
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_img\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":1}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
	}))
	defer srv.Close()

	t.Setenv("PXS_HOME", t.TempDir())
	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	router := provider.NewRouter(cfg)

	image := ir.ImageBlock("image/png", "aGVsbG8=")
	messages := []ir.Message{{
		ID:   "u_img",
		Role: ir.RoleUser,
		Content: []ir.ContentBlock{
			ir.TextBlock("inspect this image"),
			image,
		},
	}}

	if _, _, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID:       "sess_wire",
		Model:           "gpt-5.3-codex",
		Messages:        messages,
		ReasoningEffort: "max",
		JSONSchema:      `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`,
	}, provider.StreamCallbacks{}); err != nil {
		t.Fatalf("OpenAI StreamChat failed: %v", err)
	}
	if !strings.Contains(capturedOpenAI, `"reasoning_effort":"high"`) {
		t.Fatalf("expected max effort normalized to high in OpenAI payload: %s", capturedOpenAI)
	}
	if !strings.Contains(capturedOpenAI, `"response_format"`) || !strings.Contains(capturedOpenAI, `"json_schema"`) || !strings.Contains(capturedOpenAI, `"pxs_response"`) {
		t.Fatalf("expected OpenAI JSON schema response_format: %s", capturedOpenAI)
	}
	if !strings.Contains(capturedOpenAI, `"image_url"`) || !strings.Contains(capturedOpenAI, `data:image/png;base64,aGVsbG8=`) {
		t.Fatalf("expected OpenAI image_url data URL: %s", capturedOpenAI)
	}

	if _, _, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID: "sess_wire",
		Model:     "claude-sonnet-4-6",
		Messages:  messages,
	}, provider.StreamCallbacks{}); err != nil {
		t.Fatalf("Anthropic StreamChat failed: %v", err)
	}
	if !strings.Contains(capturedAnthropic, `"type":"image"`) || !strings.Contains(capturedAnthropic, `"media_type":"image/png"`) || !strings.Contains(capturedAnthropic, `"data":"aGVsbG8="`) {
		t.Fatalf("expected Anthropic base64 image source: %s", capturedAnthropic)
	}
}

func TestCatalogModelsMergeOverrideAndSort(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("PXS_HOME", dataDir)
	catalog := `{"etag":"test","models":[{"model":"claude-sonnet-4-6","wire":"anthropic","context_window":12345,"max_output_tokens":111},{"model":"zz-dynamic","wire":"openai","context_window":777,"max_output_tokens":88}]}`
	if err := os.WriteFile(filepath.Join(dataDir, "catalog_cache.json"), []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	router := provider.NewRouter(cfg)
	models := router.CatalogModels()
	if len(models) != len(provider.BuiltinCatalogModels())+1 {
		t.Fatalf("expected builtin models plus one dynamic model, got %d", len(models))
	}
	names := make([]string, len(models))
	byName := make(map[string]provider.HarnessProfile, len(models))
	for i, p := range models {
		names[i] = p.Model
		byName[p.Model] = p
	}
	if !sort.StringsAreSorted(names) {
		t.Fatalf("CatalogModels must be sorted by model: %v", names)
	}
	if got := byName["claude-sonnet-4-6"].ContextWindow; got != 12345 {
		t.Fatalf("expected dynamic catalog to override builtin claude-sonnet-4-6 context window, got %d", got)
	}
	if got := byName["zz-dynamic"].ContextWindow; got != 777 {
		t.Fatalf("expected dynamic zz-dynamic profile, got %d", got)
	}
	for _, required := range []string{"claude-opus-4-7", "gpt-5.3-codex", "deepseek-v4.1-flash", "qwen3-coder-plus", "gemini-2.5-pro"} {
		if _, ok := byName[required]; !ok {
			t.Fatalf("expected builtin catalog model %q in %v", required, names)
		}
	}
}

func TestRouterMainSlotFallbackModelOnPersistent503(t *testing.T) {
	var mainHits atomic.Int32
	var fallbackHits atomic.Int32
	var fallbackBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			mainHits.Add(1)
			http.Error(w, `{"error":"upstream overloaded"}`, http.StatusServiceUnavailable)
		case "/v1/chat/completions":
			fallbackHits.Add(1)
			fallbackBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			chunks := []string{
				`data: {"id":"chatcmpl_fb","model":"deepseek-v4","choices":[{"delta":{"content":"Recovered with fallback model"}}]}`,
				`data: {"id":"chatcmpl_fb","model":"deepseek-v4","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
				`data: [DONE]`,
			}
			for _, ch := range chunks {
				_, _ = fmt.Fprintf(w, "%s\n\n", ch)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.FallbackModel = "deepseek-v4"

	router := provider.NewRouter(cfg)
	router.SetRetryBaseDelay(time.Millisecond)
	msg, _, err := router.StreamChat(context.Background(), provider.ChatRequest{
		SessionID: "sess_fallback_model",
		Slot:      provider.SlotMain,
		Messages:  []ir.Message{ir.NewUserText("u1", "hi")},
	}, provider.StreamCallbacks{})
	if err != nil {
		t.Fatalf("expected fallback model retry to succeed, got %v", err)
	}
	if mainHits.Load() != 3 {
		t.Fatalf("expected the original main model to exhaust 3 attempts, got %d", mainHits.Load())
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("expected exactly one fallback-model attempt, got %d", fallbackHits.Load())
	}
	if !strings.Contains(string(fallbackBody), `"model":"deepseek-v4"`) {
		t.Fatalf("fallback request did not use configured fallback model: %s", fallbackBody)
	}
	if msg.PlainText() != "Recovered with fallback model" {
		t.Fatalf("unexpected fallback response text: %q", msg.PlainText())
	}
}
