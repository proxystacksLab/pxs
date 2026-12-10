package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
)

// Router orchestrates 3-slot model resolution (Fast / Main / Plan), dual-protocol
// SSE dispatch, retry/backoff, async ProxyStacks credit balance polling, and ETag catalog updates.
type Router struct {
	mu             sync.RWMutex
	cfg            *config.Config
	client         *http.Client
	catalog        map[string]HarnessProfile
	etag           string
	retryBaseDelay time.Duration

	balMu       sync.Mutex
	lastBalance *float64
	lastTopup   string
	balInFlight bool
}

func NewRouter(cfg *config.Config) *Router {
	r := &Router{
		cfg: cfg,
		client: &http.Client{
			Timeout: 10 * time.Minute,
		},
		catalog:        make(map[string]HarnessProfile),
		retryBaseDelay: 800 * time.Millisecond,
	}
	r.loadCachedCatalog()
	return r
}

// SetRetryBaseDelay configures the base exponential backoff duration (useful in unit tests).
func (r *Router) SetRetryBaseDelay(d time.Duration) {
	r.mu.Lock()
	r.retryBaseDelay = d
	r.mu.Unlock()
}

func (r *Router) HTTPClient() *http.Client {
	return r.client
}

func (r *Router) ModelForSlot(slot string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	switch slot {
	case SlotFast:
		if r.cfg.Slots.Fast != "" {
			return r.cfg.Slots.Fast
		}
	case SlotPlan:
		if r.cfg.Slots.Plan != "" {
			return r.cfg.Slots.Plan
		}
	}
	return r.cfg.Slots.Main
}

func (r *Router) ProfileForSlot(slot string) HarnessProfile {
	return r.ProfileForModel(r.ModelForSlot(slot))
}

func (r *Router) ProfileForModel(model string) HarnessProfile {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return ResolveProfile(model, r.cfg.WireProtocol, r.catalog)
}

func (r *Router) CatalogModels() []HarnessProfile {
	merged := make(map[string]HarnessProfile)
	for _, p := range BuiltinCatalogModels() {
		merged[p.Model] = p
	}

	r.mu.RLock()
	for key, p := range r.catalog {
		if p.Model == "" {
			p.Model = key
		}
		if p.Model != "" {
			merged[p.Model] = p
		}
	}
	r.mu.RUnlock()

	models := make([]string, 0, len(merged))
	for model := range merged {
		models = append(models, model)
	}
	sort.Strings(models)
	out := make([]HarnessProfile, 0, len(models))
	for _, model := range models {
		out = append(out, merged[model])
	}
	return out
}

func (r *Router) LastBalanceUSD() *float64 {
	r.balMu.Lock()
	defer r.balMu.Unlock()
	if r.lastBalance == nil {
		return nil
	}
	v := *r.lastBalance
	return &v
}

func (r *Router) LastTopupURL() string {
	r.balMu.Lock()
	defer r.balMu.Unlock()
	return r.lastTopup
}

// StreamChat executes a single streaming turn against ProxyStacks with exponential backoff
// on transient 429/5xx errors (provided no tool_use blocks were already dispatched), falling
// back once from SlotFast/SlotPlan to SlotMain if retries are exhausted before tool dispatch.
func (r *Router) StreamChat(ctx context.Context, req ChatRequest, cb StreamCallbacks) (ir.Message, ir.CostBreakdown, error) {
	if req.Model == "" {
		req.Model = r.ModelForSlot(req.Slot)
	}
	profile := r.ProfileForModel(req.Model)
	if req.MaxTokens <= 0 {
		req.MaxTokens = profile.MaxOutputTokens
	}

	r.mu.RLock()
	baseURL := r.cfg.BaseURL
	apiKey := r.cfg.APIKey
	baseDelay := r.retryBaseDelay
	r.mu.RUnlock()
	if baseDelay <= 0 {
		baseDelay = 800 * time.Millisecond
	}

	const maxAttempts = 3
	var (
		lastMsg ir.Message
		lastErr error
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		msg, cost, dispatchedTools, err := r.streamOnce(ctx, baseURL, apiKey, req, profile, cb)
		if err == nil {
			return msg, cost, nil
		}
		lastMsg, lastErr = msg, err

		var apiErr *APIError
		if dispatchedTools || ctx.Err() != nil || !errors.As(err, &apiErr) || !apiErr.IsRetryable() {
			return msg, ir.CostBreakdown{}, err
		}
		if attempt == maxAttempts {
			break
		}

		backoff := time.Duration(attempt*attempt) * baseDelay
		if apiErr.RetryAfter > backoff && apiErr.RetryAfter <= 30*time.Second {
			backoff = apiErr.RetryAfter
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return msg, ir.CostBreakdown{}, ctx.Err()
		case <-timer.C:
		}
	}

	// Retry a persistently failing main-slot request once with the configured fallback model.
	if ctx.Err() == nil && (req.Slot == "" || req.Slot == SlotMain) {
		fallbackModel := strings.TrimSpace(r.cfg.FallbackModel)
		if fallbackModel != "" && fallbackModel != req.Model {
			fbReq := req
			fbReq.Model = fallbackModel
			fbProfile := r.ProfileForModel(fallbackModel)
			if fbReq.MaxTokens == profile.MaxOutputTokens && fbProfile.MaxOutputTokens > 0 {
				fbReq.MaxTokens = fbProfile.MaxOutputTokens
			}
			fbMsg, fbCost, _, fbErr := r.streamOnce(ctx, baseURL, apiKey, fbReq, fbProfile, cb)
			if fbErr == nil {
				return fbMsg, fbCost, nil
			}
			return fbMsg, ir.CostBreakdown{}, fbErr
		}
	}

	// Fallback once to SlotMain when a secondary slot (SlotFast / SlotPlan) suffers persistent 429/5xx.
	if ctx.Err() == nil && req.Slot != "" && req.Slot != SlotMain {
		mainModel := r.ModelForSlot(SlotMain)
		if mainModel != "" && mainModel != req.Model {
			fbReq := req
			fbReq.Slot = SlotMain
			fbReq.Model = mainModel
			fbProfile := r.ProfileForModel(mainModel)
			if fbReq.MaxTokens == profile.MaxOutputTokens && fbProfile.MaxOutputTokens > 0 {
				fbReq.MaxTokens = fbProfile.MaxOutputTokens
			}
			fbMsg, fbCost, _, fbErr := r.streamOnce(ctx, baseURL, apiKey, fbReq, fbProfile, cb)
			if fbErr == nil {
				return fbMsg, fbCost, nil
			}
			return fbMsg, ir.CostBreakdown{}, fbErr
		}
	}

	if lastErr != nil {
		return lastMsg, ir.CostBreakdown{}, lastErr
	}
	return ir.Message{}, ir.CostBreakdown{}, errors.New("unreachable retry exhaustion")
}

func (r *Router) streamOnce(
	ctx context.Context,
	baseURL, apiKey string,
	req ChatRequest,
	profile HarnessProfile,
	cb StreamCallbacks,
) (ir.Message, ir.CostBreakdown, bool, error) {
	dispatchedTools := false
	wrappedCB := StreamCallbacks{
		OnTextDelta:     cb.OnTextDelta,
		OnThinkingDelta: cb.OnThinkingDelta,
		OnToolUseReady: func(b ir.ContentBlock) {
			dispatchedTools = true
			if cb.OnToolUseReady != nil {
				cb.OnToolUseReady(b)
			}
		},
	}

	var (
		msg ir.Message
		err error
	)
	switch profile.Wire {
	case WireAnthropic:
		msg, err = streamAnthropic(ctx, r.client, baseURL, apiKey, req, profile.SupportsPromptCache, wrappedCB, profile.SupportsThinking)
	case WireOpenAIResponses:
		msg, err = streamOpenAIResponses(ctx, r.client, baseURL, apiKey, req, wrappedCB)
	default:
		msg, err = streamOpenAI(ctx, r.client, baseURL, apiKey, req, wrappedCB, profile.SupportsThinking)
	}
	if err != nil {
		return msg, ir.CostBreakdown{}, dispatchedTools, err
	}
	cost := ir.ComputeCost(msg.Usage, profile.Pricing)
	if bal := r.LastBalanceUSD(); bal != nil {
		cost.RemainingBalanceUSD = *bal
	}
	return msg, cost, dispatchedTools, nil
}

// FetchBalanceAsync queries GET /v1/credits off the critical path (coalesced single-flight)
// to refresh the ProxyStacks remaining token balance in the TUI status bar.
func (r *Router) FetchBalanceAsync(ctx context.Context, onUpdate func(float64)) {
	r.balMu.Lock()
	if r.balInFlight {
		r.balMu.Unlock()
		return
	}
	r.balInFlight = true
	r.balMu.Unlock()

	go func() {
		defer func() {
			r.balMu.Lock()
			r.balInFlight = false
			r.balMu.Unlock()
		}()

		r.mu.RLock()
		baseURL := strings.TrimRight(r.cfg.BaseURL, "/")
		apiKey := r.cfg.APIKey
		r.mu.RUnlock()
		if apiKey == "" {
			return
		}

		endpoint := baseURL
		if !strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/v1"
		}
		endpoint += "/credits"

		reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("X-ProxyStacks-Client", "pxs/"+config.Version)

		resp, err := r.client.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		if err != nil {
			return
		}

		var payload struct {
			BalanceUSD     *float64 `json:"balance_usd"`
			RemainingQuota *float64 `json:"remaining_quota_usd"`
			TopupURL       string   `json:"topup_url"`
			Data           *struct {
				BalanceUSD float64 `json:"balance_usd"`
				TopupURL   string  `json:"topup_url"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			return
		}

		var val *float64
		topup := strings.TrimSpace(payload.TopupURL)
		switch {
		case payload.BalanceUSD != nil:
			val = payload.BalanceUSD
		case payload.RemainingQuota != nil:
			val = payload.RemainingQuota
		case payload.Data != nil:
			v := payload.Data.BalanceUSD
			val = &v
			if topup == "" {
				topup = strings.TrimSpace(payload.Data.TopupURL)
			}
		}
		if val == nil {
			return
		}

		r.balMu.Lock()
		v := *val
		r.lastBalance = &v
		if topup != "" {
			r.lastTopup = topup
		}
		r.balMu.Unlock()

		if onUpdate != nil {
			onUpdate(v)
		}
	}()
}

// RefreshCatalogAsync fetches ETag-cached remote model pricing & window metadata from ProxyStacks.
func (r *Router) RefreshCatalogAsync(ctx context.Context) {
	go func() {
		r.mu.RLock()
		baseURL := strings.TrimRight(r.cfg.BaseURL, "/")
		apiKey := r.cfg.APIKey
		etag := r.etag
		dataDir := r.cfg.DataDir
		r.mu.RUnlock()

		endpoint := baseURL
		if !strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/v1"
		}
		endpoint += "/harness/catalog"

		reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := r.client.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		if err != nil {
			return
		}

		var wrapper struct {
			ETag   string           `json:"etag"`
			Models []HarnessProfile `json:"models"`
		}
		if json.Unmarshal(raw, &wrapper) != nil || len(wrapper.Models) == 0 {
			return
		}

		newETag := resp.Header.Get("ETag")
		if newETag != "" {
			wrapper.ETag = newETag
		}

		r.mu.Lock()
		for _, m := range wrapper.Models {
			if m.Model != "" {
				r.catalog[m.Model] = m
			}
		}
		r.etag = wrapper.ETag
		r.mu.Unlock()

		if dataDir != "" {
			if cachedBytes, err := json.MarshalIndent(wrapper, "", "  "); err == nil {
				_ = os.WriteFile(filepath.Join(dataDir, "catalog_cache.json"), cachedBytes, 0o600)
			}
		}
	}()
}

func (r *Router) loadCachedCatalog() {
	if r.cfg.DataDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(r.cfg.DataDir, "catalog_cache.json"))
	if err != nil {
		return
	}
	var wrapper struct {
		ETag   string           `json:"etag"`
		Models []HarnessProfile `json:"models"`
	}
	if json.Unmarshal(raw, &wrapper) != nil {
		return
	}
	r.etag = wrapper.ETag
	for _, m := range wrapper.Models {
		if m.Model != "" {
			r.catalog[m.Model] = m
		}
	}
}
