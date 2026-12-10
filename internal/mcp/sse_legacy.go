package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
)

type LegacySSETransport struct {
	url       string
	headers   map[string]string
	client    *http.Client
	sseClient *http.Client
	dataDir   string
	nextID    atomic.Int64
	authMu    sync.Mutex

	inboundCtx    context.Context
	inboundCancel context.CancelFunc
	closeOnce     sync.Once

	handlerMu sync.RWMutex
	handler   serverMessageHandler

	connectMu        sync.Mutex
	stateMu          sync.Mutex
	postURL          string
	streamOpen       bool
	generation       uint64
	activeBody       io.Closer
	reconnectPending bool

	pendMu  sync.Mutex
	pending map[int64]chan rpcResult
}

func NewLegacySSETransport(cfg ServerConfig, client *http.Client) *LegacySSETransport {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	sseClient := *client
	sseClient.Timeout = 0
	dataDir, _ := config.HomeDataDir()
	inboundCtx, inboundCancel := context.WithCancel(context.Background())
	return &LegacySSETransport{
		url:           cfg.URL,
		headers:       cfg.Headers,
		client:        client,
		sseClient:     &sseClient,
		dataDir:       dataDir,
		inboundCtx:    inboundCtx,
		inboundCancel: inboundCancel,
		pending:       make(map[int64]chan rpcResult),
	}
}

func (lt *LegacySSETransport) SetServerMessageHandler(handler serverMessageHandler) {
	lt.handlerMu.Lock()
	lt.handler = handler
	lt.handlerMu.Unlock()
}

func (lt *LegacySSETransport) serverMessageHandler() serverMessageHandler {
	lt.handlerMu.RLock()
	defer lt.handlerMu.RUnlock()
	return lt.handler
}

func (lt *LegacySSETransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := lt.ensureConnected(ctx); err != nil {
		return nil, err
	}
	id := lt.nextID.Add(1)
	ch := make(chan rpcResult, 1)
	lt.pendMu.Lock()
	lt.pending[id] = ch
	lt.pendMu.Unlock()
	unregister := func() {
		lt.pendMu.Lock()
		delete(lt.pending, id)
		lt.pendMu.Unlock()
	}

	env := rpcEnvelope{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	body, err := lt.postMessage(ctx, env)
	if err != nil {
		unregister()
		return nil, err
	}
	if len(bytes.TrimSpace(body)) > 0 {
		var direct rpcEnvelope
		if json.Unmarshal(body, &direct) == nil && direct.Method == "" {
			if responseID, ok := rpcNumericID(direct.ID); ok && responseID == id {
				unregister()
				if direct.Error != nil {
					return nil, direct.Error
				}
				return direct.Result, nil
			}
		}
	}

	select {
	case res := <-ch:
		return res.raw, res.err
	case <-ctx.Done():
		unregister()
		return nil, ctx.Err()
	case <-lt.inboundCtx.Done():
		unregister()
		return nil, errors.New("mcp legacy sse transport closed")
	}
}

func (lt *LegacySSETransport) Notify(ctx context.Context, method string, params any) error {
	if err := lt.ensureConnected(ctx); err != nil {
		return err
	}
	env := rpcEnvelope{JSONRPC: "2.0", Method: method, Params: params}
	_, err := lt.postMessage(ctx, env)
	return err
}

func (lt *LegacySSETransport) Close() error {
	lt.closeOnce.Do(func() {
		lt.inboundCancel()
		lt.stateMu.Lock()
		body := lt.activeBody
		lt.activeBody = nil
		lt.streamOpen = false
		lt.stateMu.Unlock()
		if body != nil {
			_ = body.Close()
		}
		lt.failPending(errors.New("mcp legacy sse transport closed"))
	})
	return nil
}

func (lt *LegacySSETransport) ensureConnected(ctx context.Context) error {
	lt.connectMu.Lock()
	defer lt.connectMu.Unlock()

	lt.stateMu.Lock()
	ready := lt.streamOpen && lt.postURL != ""
	lt.stateMu.Unlock()
	if ready {
		return nil
	}
	return lt.openStream(ctx)
}

func (lt *LegacySSETransport) openStream(ctx context.Context) error {
	if err := lt.inboundCtx.Err(); err != nil {
		return errors.New("mcp legacy sse transport closed")
	}
	req, err := http.NewRequestWithContext(lt.inboundCtx, http.MethodGet, lt.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range lt.headers {
		req.Header.Set(k, v)
	}
	if !hasConfiguredAuthorizationHeader(lt.headers) {
		if accessToken := lt.oauthBearerToken(ctx); accessToken != "" {
			req.Header.Set("Authorization", "Bearer "+accessToken)
		}
	}

	resp, err := lt.sseClient.Do(req)
	if err != nil {
		return fmt.Errorf("mcp legacy sse connect: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return &HTTPStatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}

	lt.stateMu.Lock()
	lt.generation++
	gen := lt.generation
	lt.activeBody = resp.Body
	lt.streamOpen = false
	lt.postURL = ""
	lt.stateMu.Unlock()

	endpointCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	go lt.readSSE(resp.Body, gen, endpointCh, doneCh)

	select {
	case endpoint := <-endpointCh:
		postURL, err := resolveLegacyEndpoint(lt.url, endpoint)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		lt.stateMu.Lock()
		if lt.generation == gen {
			lt.postURL = postURL
			lt.streamOpen = true
		}
		lt.stateMu.Unlock()
		return nil
	case err := <-doneCh:
		if err == nil {
			err = errors.New("mcp legacy sse stream ended before endpoint event")
		}
		return err
	case <-ctx.Done():
		_ = resp.Body.Close()
		return ctx.Err()
	case <-lt.inboundCtx.Done():
		_ = resp.Body.Close()
		return errors.New("mcp legacy sse transport closed")
	}
}

func resolveLegacyEndpoint(baseURL, endpoint string) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	var decoded string
	if json.Unmarshal([]byte(endpoint), &decoded) == nil {
		endpoint = decoded
	}
	if endpoint == "" {
		return "", errors.New("mcp legacy sse endpoint event was empty")
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse legacy sse base url: %w", err)
	}
	ref, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse legacy sse endpoint url: %w", err)
	}
	resolved := base.ResolveReference(ref)
	// The POST endpoint receives configured headers and OAuth bearer tokens, so a
	// malicious/compromised SSE stream must not be able to redirect it to another origin.
	if !strings.EqualFold(resolved.Scheme, base.Scheme) || !strings.EqualFold(resolved.Host, base.Host) {
		return "", fmt.Errorf("mcp legacy sse endpoint %q is not same-origin as %q", resolved.Redacted(), base.Redacted())
	}
	return resolved.String(), nil
}

func (lt *LegacySSETransport) readSSE(body io.ReadCloser, generation uint64, endpointCh chan<- string, doneCh chan<- error) {
	defer body.Close()
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), maxScanTokenBytes)

	var (
		eventName string
		dataLines []string
	)
	flush := func() {
		if len(dataLines) == 0 {
			eventName = ""
			return
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		name := eventName
		eventName = ""
		if payload == "" {
			return
		}
		if name == "endpoint" {
			select {
			case endpointCh <- payload:
			default:
			}
			return
		}
		if name != "" && name != "message" {
			return
		}
		var env rpcEnvelope
		if json.Unmarshal([]byte(payload), &env) != nil {
			return
		}
		if env.Method != "" {
			lt.dispatchServerMessage(env)
			return
		}
		if responseID, ok := rpcNumericID(env.ID); ok {
			lt.pendMu.Lock()
			ch, found := lt.pending[responseID]
			if found {
				delete(lt.pending, responseID)
			}
			lt.pendMu.Unlock()
			if found {
				if env.Error != nil {
					ch <- rpcResult{err: env.Error}
				} else {
					ch <- rpcResult{raw: env.Result}
				}
			}
		}
	}

	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()

	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	select {
	case doneCh <- err:
	default:
	}
	lt.markStreamClosed(generation, err)
}

func (lt *LegacySSETransport) markStreamClosed(generation uint64, cause error) {
	lt.stateMu.Lock()
	current := lt.generation == generation
	if current {
		lt.streamOpen = false
		lt.postURL = ""
		lt.activeBody = nil
	}
	lt.stateMu.Unlock()
	if !current || lt.inboundCtx.Err() != nil {
		return
	}
	lt.failPending(fmt.Errorf("mcp legacy sse stream closed: %w", cause))
	lt.scheduleReconnect()
}

func (lt *LegacySSETransport) scheduleReconnect() {
	lt.stateMu.Lock()
	if lt.reconnectPending {
		lt.stateMu.Unlock()
		return
	}
	lt.reconnectPending = true
	lt.stateMu.Unlock()

	go func() {
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-lt.inboundCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
		lt.stateMu.Lock()
		lt.reconnectPending = false
		lt.stateMu.Unlock()
		if lt.inboundCtx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(lt.inboundCtx, 5*time.Second)
		_ = lt.ensureConnected(ctx)
		cancel()
	}()
}

func (lt *LegacySSETransport) failPending(err error) {
	lt.pendMu.Lock()
	defer lt.pendMu.Unlock()
	for id, ch := range lt.pending {
		delete(lt.pending, id)
		ch <- rpcResult{err: err}
	}
}

func (lt *LegacySSETransport) postMessage(ctx context.Context, env rpcEnvelope) ([]byte, error) {
	lt.stateMu.Lock()
	postURL := lt.postURL
	lt.stateMu.Unlock()
	if postURL == "" {
		return nil, errors.New("mcp legacy sse POST endpoint is not ready")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range lt.headers {
		req.Header.Set(k, v)
	}
	if !hasConfiguredAuthorizationHeader(lt.headers) {
		if accessToken := lt.oauthBearerToken(ctx); accessToken != "" {
			req.Header.Set("Authorization", "Bearer "+accessToken)
		}
	}
	resp, err := lt.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxScanTokenBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	return body, readErr
}

func (lt *LegacySSETransport) dispatchServerMessage(env rpcEnvelope) {
	handler := lt.serverMessageHandler()
	if handler == nil {
		return
	}
	if env.ID == nil && env.Method != "notifications/tools/list_changed" && env.Method != "notifications/resources/list_changed" && env.Method != "notifications/prompts/list_changed" {
		_, _ = handler(lt.inboundCtx, env)
		return
	}
	go func() {
		result, rpcErr := handler(lt.inboundCtx, env)
		if env.ID == nil {
			return
		}
		respEnv := rpcEnvelope{JSONRPC: "2.0", ID: env.ID}
		if rpcErr != nil {
			respEnv.Error = rpcErr
		} else {
			if len(result) == 0 {
				result = json.RawMessage(`{}`)
			}
			respEnv.Result = result
		}
		postCtx, cancel := context.WithTimeout(lt.inboundCtx, 30*time.Second)
		defer cancel()
		_, _ = lt.postMessage(postCtx, respEnv)
	}()
}

func (lt *LegacySSETransport) oauthBearerToken(ctx context.Context) string {
	if lt.dataDir == "" || lt.url == "" {
		return ""
	}
	lt.authMu.Lock()
	defer lt.authMu.Unlock()

	tok, ok := LoadOAuthToken(lt.dataDir, lt.url)
	if !ok {
		return ""
	}
	if oauthTokenExpiring(tok) && tok.RefreshToken != "" {
		if refreshed, err := RefreshOAuthToken(ctx, lt.client, lt.dataDir, lt.url, tok); err == nil {
			tok = refreshed
		}
	}
	return tok.AccessToken
}

func legacySSEURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimRight(u.Path, "/")), "/sse")
}

type autoHTTPTransport struct {
	primary *HTTPTransport
	legacy  *LegacySSETransport

	mu        sync.RWMutex
	useLegacy bool
	handler   serverMessageHandler
}

func newAutoHTTPTransport(cfg ServerConfig, client *http.Client) Transport {
	return &autoHTTPTransport{
		primary: NewHTTPTransport(cfg, client),
		legacy:  NewLegacySSETransport(cfg, client),
	}
}

func (at *autoHTTPTransport) current() Transport {
	at.mu.RLock()
	defer at.mu.RUnlock()
	if at.useLegacy {
		return at.legacy
	}
	return at.primary
}

func (at *autoHTTPTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	tr := at.current()
	raw, err := tr.Call(ctx, method, params)
	if err == nil || method != "initialize" || !legacySSEURL(at.primary.url) {
		return raw, err
	}
	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) || (statusErr.StatusCode != http.StatusNotFound && statusErr.StatusCode != http.StatusMethodNotAllowed) {
		return raw, err
	}
	at.mu.Lock()
	at.useLegacy = true
	at.mu.Unlock()
	return at.legacy.Call(ctx, method, params)
}

func (at *autoHTTPTransport) Notify(ctx context.Context, method string, params any) error {
	return at.current().Notify(ctx, method, params)
}

func (at *autoHTTPTransport) Close() error {
	_ = at.primary.Close()
	return at.legacy.Close()
}

func (at *autoHTTPTransport) SetServerMessageHandler(handler serverMessageHandler) {
	at.mu.Lock()
	at.handler = handler
	at.mu.Unlock()
	at.primary.SetServerMessageHandler(handler)
	at.legacy.SetServerMessageHandler(handler)
}
