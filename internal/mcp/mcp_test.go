package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/tool"
)

func TestLoadConfigsPrecedenceAndEnvExpansion(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_TEST_TOKEN", "tok_secret_123")

	_ = os.MkdirAll(filepath.Join(homeDir, ".pxs"), 0o700)
	_ = os.WriteFile(filepath.Join(homeDir, ".pxs", "mcp.json"), []byte(`{
		"mcpServers": {
			"shared": {"url": "http://user.example.com", "headers": {"Authorization": "Bearer ${PXS_TEST_TOKEN}"}},
			"disabled_srv": {"command": "echo", "disabled": true}
		}
	}`), 0o600)

	_ = os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(`{
		"mcpServers": {
			"shared": {"url": "http://project.example.com", "headers": {"X-Token": "${PXS_TEST_TOKEN}"}},
			"local_cli": {"command": "cat", "args": ["${PXS_TEST_TOKEN}"]}
		}
	}`), 0o644)

	cfgs := mcp.LoadConfigs(workDir)
	if _, ok := cfgs["disabled_srv"]; ok {
		t.Fatal("disabled server should be excluded")
	}
	if got := cfgs["shared"].URL; got != "http://project.example.com" {
		t.Fatalf("expected project .mcp.json to override ~/.pxs/mcp.json, got %q", got)
	}
	if got := cfgs["shared"].Headers["X-Token"]; got != "tok_secret_123" {
		t.Fatalf("expected env expansion in header, got %q", got)
	}
	if len(cfgs["local_cli"].Args) != 1 || cfgs["local_cli"].Args[0] != "tok_secret_123" {
		t.Fatalf("expected env expansion in args, got %+v", cfgs["local_cli"].Args)
	}
}

func TestHTTPTransportJSONAndSSE(t *testing.T) {
	var sawSessionHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "mcp_sess_42")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05"}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") == "mcp_sess_42" {
				sawSessionHeader.Store(true)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[{\"name\":\"search-docs\",\"description\":\"Search internal docs\",\"annotations\":{\"readOnlyHint\":true},\"inputSchema\":{\"type\":\"object\",\"properties\":{\"q\":{\"type\":\"string\"}}}}]}}\n\n", req.ID)
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			q, _ := req.Params.Arguments["q"].(string)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"hit:%s"}]}}`, req.ID, q)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	_ = os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(fmt.Sprintf(`{
		"mcpServers": {
			"docs": {"url": %q}
		}
	}`, srv.URL)), 0o644)

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()

	n := mgr.ConnectAll(context.Background(), workDir, idx)
	if n != 1 {
		t.Fatalf("expected 1 MCP tool connected, got %d", n)
	}
	if !sawSessionHeader.Load() {
		t.Fatal("expected Mcp-Session-Id header to be preserved across HTTP calls")
	}

	// Activate via SearchExtraTools and verify deterministic lookup & execution
	hits := idx.SearchAndActivate("search docs", 5)
	specs := reg.ActiveSpecs(false)
	if len(hits) != 1 || len(specs) != 1 || specs[0].Name != "mcp__docs__search-docs" {
		t.Fatalf("unexpected hits (%d) or specs after SearchAndActivate: %+v", len(hits), specs)
	}
	bt, ok := reg.Lookup("mcp__docs__search-docs")
	if !ok {
		t.Fatal("expected bridged tool registered in Registry")
	}
	if !bt.IsConcurrencySafe(nil) || bt.IsMutating(nil) {
		t.Fatal("expected readOnlyHint=true tool to be concurrency-safe & non-mutating")
	}
	res := bt.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"q":"proxystacks"}`))
	if res.IsError || res.Output != "hit:proxystacks" {
		t.Fatalf("unexpected MCP tool execute result: %+v", res)
	}
}

func TestExtraConfigPathsAndManagerCallTool(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18"}}`, req.ID)
		case "tools/list":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"ping","inputSchema":{"type":"object"}},{"name":"fail","inputSchema":{"type":"object"}}]}}`, req.ID)
		case "tools/call":
			if req.Params.Name == "fail" {
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"failure"}],"isError":true}}`, req.ID)
				return
			}
			q, _ := req.Params.Arguments["q"].(string)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"pong:%s"}]}}`, req.ID, q)
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, req.ID)
		}
	}))
	defer srv.Close()

	extraPath := filepath.Join(workDir, "extra-mcp.json")
	if err := os.WriteFile(extraPath, []byte(fmt.Sprintf(`{"mcpServers":{"extra":{"url":%q}}}`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()
	mgr.ExtraConfigPaths = []string{extraPath}

	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 2 {
		t.Fatalf("expected 2 MCP tools from extra config, got %d", n)
	}
	out, isErr, err := mgr.CallTool(context.Background(), "mcp__extra__ping", json.RawMessage(`{"q":"extra"}`))
	if err != nil || isErr || out != "pong:extra" {
		t.Fatalf("unexpected CallTool result: out=%q isErr=%v err=%v", out, isErr, err)
	}
	out, isErr, err = mgr.CallTool(context.Background(), "mcp__extra__fail", json.RawMessage(`{}`))
	if err != nil || !isErr || out != "failure" {
		t.Fatalf("unexpected failing CallTool result: out=%q isErr=%v err=%v", out, isErr, err)
	}
	out, isErr, err = mgr.CallTool(context.Background(), "mcp__extra__unlisted", json.RawMessage(`{"q":"extra"}`))
	if err != nil || isErr || out != "pong:extra" {
		t.Fatalf("unexpected unlisted CallTool result: out=%q isErr=%v err=%v", out, isErr, err)
	}
	if _, _, err := mgr.CallTool(context.Background(), "mcp__other__ping", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected unconnected MCP server lookup to fail")
	}
	if _, _, err := mgr.CallTool(context.Background(), "not-mcp", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected malformed MCP tool name to fail")
	}
	if _, _, err := mgr.CallTool(context.Background(), "mcp__extra__ping", json.RawMessage(`[1]`)); err == nil {
		t.Fatal("expected non-object MCP arguments to fail")
	}
}

func TestStdioTransportSubprocess(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("GO_WANT_MCP_HELPER", "1")

	_ = os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(fmt.Sprintf(`{
		"mcpServers": {
			"helper": {
				"command": %q,
				"args": ["-test.run=TestHelperMCPStdioProcess"]
			}
		}
	}`, os.Args[0])), 0o644)

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()

	n := mgr.ConnectAll(context.Background(), workDir, idx)
	if n != 2 {
		t.Fatalf("expected 2 stdio MCP tools connected, got %d", n)
	}

	echoTool, ok := reg.Lookup("mcp__helper__echo")
	if !ok {
		t.Fatal("expected mcp__helper__echo registered")
	}
	if echoTool.IsConcurrencySafe(nil) || !echoTool.IsMutating(nil) {
		t.Fatal("expected tool without readOnlyHint to be mutating")
	}
	out := echoTool.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"msg":"hello stdio"}`))
	if out.IsError || out.Output != "stdio:hello stdio" {
		t.Fatalf("unexpected stdio execute output: %+v", out)
	}

	failTool, ok := reg.Lookup("mcp__helper__fail")
	if !ok {
		t.Fatal("expected mcp__helper__fail registered")
	}
	errOut := failTool.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{}`))
	if !errOut.IsError || !strings.Contains(errOut.Output, "boom") {
		t.Fatalf("expected IsError=true from MCP tool result, got %+v", errOut)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close error: %v", err)
	}
}

func TestSaveAndRemoveServerConfigScopes(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)

	path, err := mcp.SaveServerConfig("user", workDir, "docs", mcp.ServerConfig{URL: "https://example.com/mcp"})
	if err != nil {
		t.Fatalf("SaveServerConfig user: %v", err)
	}
	if path != filepath.Join(homeDir, "mcp.json") {
		t.Fatalf("unexpected user config path %q", path)
	}

	projectPath, err := mcp.SaveServerConfig("project", workDir, "local", mcp.ServerConfig{Command: "server", Args: []string{"--flag"}})
	if err != nil {
		t.Fatalf("SaveServerConfig project: %v", err)
	}
	if projectPath != filepath.Join(workDir, ".mcp.json") {
		t.Fatalf("unexpected project config path %q", projectPath)
	}

	// If .pxs/mcp.json already exists, project writes must update that file instead.
	pxsPath := filepath.Join(workDir, ".pxs", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(pxsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pxsPath, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	projectPath, err = mcp.SaveServerConfig("project", workDir, "pxs-server", mcp.ServerConfig{Command: "pxs-mcp"})
	if err != nil {
		t.Fatalf("SaveServerConfig .pxs project: %v", err)
	}
	if projectPath != pxsPath {
		t.Fatalf("expected .pxs/mcp.json target, got %q", projectPath)
	}
	var doc struct {
		MCPServers map[string]mcp.ServerConfig `json:"mcpServers"`
	}
	raw, _ := os.ReadFile(pxsPath)
	if err := json.Unmarshal(raw, &doc); err != nil || doc.MCPServers["pxs-server"].Command != "pxs-mcp" {
		t.Fatalf("expected server in .pxs/mcp.json, err=%v raw=%s", err, raw)
	}

	removedPath, err := mcp.RemoveServerConfig("project", workDir, "pxs-server")
	if err != nil {
		t.Fatalf("RemoveServerConfig: %v", err)
	}
	if removedPath != pxsPath {
		t.Fatalf("unexpected removed path %q", removedPath)
	}
	if _, err := mcp.RemoveServerConfig("project", workDir, "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error removing missing server, got %v", err)
	}
}

func TestGeneratePKCE(t *testing.T) {
	verifier, challenge, err := mcp.GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE: %v", err)
	}
	if len(verifier) != 43 {
		t.Fatalf("expected 43-character verifier for 32 random bytes, got %d", len(verifier))
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != want {
		t.Fatalf("unexpected S256 challenge %q, want %q", challenge, want)
	}
}

func TestDiscoverOAuthEndpoints(t *testing.T) {
	var metadataHits atomic.Int32
	var serverURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		metadataHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"authorization_endpoint":%q,"token_endpoint":%q,"registration_endpoint":%q}`, serverURL+"/auth", serverURL+"/token", serverURL+"/register")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	serverURL = srv.URL

	authURL, tokenURL, regURL, err := mcp.DiscoverOAuthEndpoints(context.Background(), srv.Client(), srv.URL+"/mcp", nil)
	if err != nil {
		t.Fatalf("DiscoverOAuthEndpoints: %v", err)
	}
	if authURL != srv.URL+"/auth" || tokenURL != srv.URL+"/token" || regURL != srv.URL+"/register" {
		t.Fatalf("unexpected discovered endpoints: auth=%q token=%q reg=%q", authURL, tokenURL, regURL)
	}

	before := metadataHits.Load()
	override := &mcp.OAuthConfig{AuthURL: srv.URL + "/override-auth", TokenURL: srv.URL + "/override-token"}
	authURL, tokenURL, regURL, err = mcp.DiscoverOAuthEndpoints(context.Background(), srv.Client(), srv.URL+"/mcp", override)
	if err != nil {
		t.Fatalf("DiscoverOAuthEndpoints override: %v", err)
	}
	if authURL != override.AuthURL || tokenURL != override.TokenURL || regURL != "" {
		t.Fatalf("unexpected override endpoints: auth=%q token=%q reg=%q", authURL, tokenURL, regURL)
	}
	if metadataHits.Load() != before {
		t.Fatal("metadata endpoint should not be fetched when both endpoint overrides are present")
	}

	fallbackSrv := httptest.NewServer(http.NotFoundHandler())
	defer fallbackSrv.Close()
	authURL, tokenURL, regURL, err = mcp.DiscoverOAuthEndpoints(context.Background(), fallbackSrv.Client(), fallbackSrv.URL+"/mcp", nil)
	if err != nil {
		t.Fatalf("DiscoverOAuthEndpoints fallback: %v", err)
	}
	if authURL != fallbackSrv.URL+"/authorize" || tokenURL != fallbackSrv.URL+"/token" || regURL != "" {
		t.Fatalf("unexpected fallback endpoints: auth=%q token=%q reg=%q", authURL, tokenURL, regURL)
	}
}

func TestOAuthTokenStoreRemoveAndStateMismatch(t *testing.T) {
	dataDir := t.TempDir()
	first := mcp.OAuthToken{AccessToken: "first"}
	second := mcp.OAuthToken{AccessToken: "second"}
	if err := mcp.SaveOAuthToken(dataDir, "https://example.com/one", first); err != nil {
		t.Fatalf("SaveOAuthToken first: %v", err)
	}
	if err := mcp.SaveOAuthToken(dataDir, "https://example.com/two", second); err != nil {
		t.Fatalf("SaveOAuthToken second: %v", err)
	}
	if err := mcp.RemoveOAuthToken(dataDir, "https://example.com/one"); err != nil {
		t.Fatalf("RemoveOAuthToken: %v", err)
	}
	if _, ok := mcp.LoadOAuthToken(dataDir, "https://example.com/one"); ok {
		t.Fatal("expected first token to be removed")
	}
	if got, ok := mcp.LoadOAuthToken(dataDir, "https://example.com/two"); !ok || got.AccessToken != "second" {
		t.Fatalf("expected second token to remain, ok=%v token=%+v", ok, got)
	}

	var tokenEndpointHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenEndpointHits.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	authCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	openURL := func(authURL string) error {
		parsed, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		callback, err := url.Parse(parsed.Query().Get("redirect_uri"))
		if err != nil {
			return err
		}
		q := callback.Query()
		q.Set("code", "auth-code")
		q.Set("state", "wrong-state")
		callback.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(authCtx, http.MethodGet, callback.String(), nil)
		if err != nil {
			return err
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			return fmt.Errorf("expected state mismatch status 400, got %d", resp.StatusCode)
		}
		return nil
	}

	_, err := mcp.AuthenticateOAuth(authCtx, dataDir, "remote", mcp.ServerConfig{URL: srv.URL + "/mcp"}, srv.Client(), openURL, nil)
	if err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected state mismatch error, got %v", err)
	}
	if tokenEndpointHits.Load() != 0 {
		t.Fatal("token endpoint must not be called after a state mismatch")
	}
	if _, ok := mcp.LoadOAuthToken(dataDir, srv.URL+"/mcp"); ok {
		t.Fatal("state mismatch must not persist a token")
	}
}

func TestOAuthFlowTransportBearerAndRefresh(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("PXS_HOME", dataDir)

	var (
		mu                sync.Mutex
		serverURL         string
		redirectURI       string
		codeChallenge     string
		sawRegistration   bool
		refreshCount      int
		lastAuthorization string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"authorization_endpoint":%q,"token_endpoint":%q,"registration_endpoint":%q}`, serverURL+"/authorize", serverURL+"/token", serverURL+"/register")
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var payload struct {
			ClientName              string   `json:"client_name"`
			RedirectURIs            []string `json:"redirect_uris"`
			GrantTypes              []string `json:"grant_types"`
			ResponseTypes           []string `json:"response_types"`
			TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if payload.ClientName != "pxs" || payload.TokenEndpointAuthMethod != "none" || len(payload.RedirectURIs) != 1 {
			http.Error(w, fmt.Sprintf("unexpected registration payload: %+v", payload), http.StatusBadRequest)
			return
		}
		callback, err := url.Parse(payload.RedirectURIs[0])
		if err != nil || callback.Scheme != "http" || callback.Path != "/callback" || !strings.HasPrefix(callback.Host, "127.0.0.1:") {
			http.Error(w, "unexpected callback URL", http.StatusBadRequest)
			return
		}
		joinedGrants := strings.Join(payload.GrantTypes, ",")
		joinedResponses := strings.Join(payload.ResponseTypes, ",")
		if joinedGrants != "authorization_code,refresh_token" || joinedResponses != "code" {
			http.Error(w, "unexpected grant or response types", http.StatusBadRequest)
			return
		}
		mu.Lock()
		sawRegistration = true
		redirectURI = payload.RedirectURIs[0]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"client_id":"dynamic-client"}`)
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("response_type") != "code" || q.Get("client_id") != "dynamic-client" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" {
			http.Error(w, "unexpected authorization query: "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		mu.Lock()
		codeChallenge = q.Get("code_challenge")
		wantRedirect := redirectURI
		mu.Unlock()
		if q.Get("redirect_uri") != wantRedirect {
			http.Error(w, "redirect_uri mismatch", http.StatusBadRequest)
			return
		}
		callback, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		callbackQuery := callback.Query()
		callbackQuery.Set("code", "auth-code-123")
		callbackQuery.Set("state", q.Get("state"))
		callback.RawQuery = callbackQuery.Encode()
		http.Redirect(w, r, callback.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			mu.Lock()
			wantRedirect := redirectURI
			wantChallenge := codeChallenge
			mu.Unlock()
			verifierHash := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			verifierChallenge := base64.RawURLEncoding.EncodeToString(verifierHash[:])
			if r.Form.Get("code") != "auth-code-123" || r.Form.Get("client_id") != "dynamic-client" || r.Form.Get("redirect_uri") != wantRedirect || verifierChallenge != wantChallenge {
				http.Error(w, "authorization-code exchange validation failed", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"access_token":"initial_access","refresh_token":"refresh_1","token_type":"Bearer","expires_in":3600}`)
		case "refresh_token":
			if r.Form.Get("refresh_token") != "refresh_1" || r.Form.Get("client_id") != "dynamic-client" {
				http.Error(w, "refresh-token exchange validation failed", http.StatusBadRequest)
				return
			}
			mu.Lock()
			refreshCount++
			mu.Unlock()
			fmt.Fprint(w, `{"access_token":"refreshed_access","refresh_token":"refresh_2","token_type":"Bearer","expires_in":3600}`)
		default:
			http.Error(w, "unsupported grant_type", http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		lastAuthorization = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, req.ID)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	serverURL = srv.URL

	authCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	openURL := func(authURL string) error {
		req, err := http.NewRequestWithContext(authCtx, http.MethodGet, authURL, nil)
		if err != nil {
			return err
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("browser simulation status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if !bytes.Contains(body, []byte("Authentication complete. You may close this tab.")) {
			return errors.New("callback response did not contain completion HTML")
		}
		return nil
	}

	server := mcp.ServerConfig{URL: srv.URL + "/mcp"}
	var out bytes.Buffer
	tok, err := mcp.AuthenticateOAuth(authCtx, dataDir, "remote", server, srv.Client(), openURL, &out)
	if err != nil {
		t.Fatalf("AuthenticateOAuth: %v\noutput:\n%s", err, out.String())
	}
	if tok.AccessToken != "initial_access" || tok.RefreshToken != "refresh_1" || tok.ClientID != "dynamic-client" || tok.TokenURL != srv.URL+"/token" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	mu.Lock()
	if !sawRegistration {
		mu.Unlock()
		t.Fatal("expected dynamic client registration")
	}
	mu.Unlock()

	saved, ok := mcp.LoadOAuthToken(dataDir, server.URL)
	if !ok || saved.AccessToken != "initial_access" {
		t.Fatalf("expected saved initial token, ok=%v token=%+v", ok, saved)
	}
	st, err := os.Stat(filepath.Join(dataDir, "mcp_oauth.json"))
	if err != nil {
		t.Fatalf("stat OAuth token store: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected token store mode 0600, got %o", perm)
		}
	}

	transport := mcp.NewHTTPTransport(server, srv.Client())
	if _, err := transport.Call(context.Background(), "initialize", map[string]any{}); err != nil {
		t.Fatalf("HTTP transport initialize with bearer token: %v", err)
	}
	mu.Lock()
	gotAuthorization := lastAuthorization
	mu.Unlock()
	if gotAuthorization != "Bearer initial_access" {
		t.Fatalf("expected initial bearer token on MCP request, got %q", gotAuthorization)
	}
	mu.Lock()
	if refreshCount != 0 {
		mu.Unlock()
		t.Fatal("unexpired token should not have been refreshed")
	}
	mu.Unlock()

	saved.ExpiresAt = time.Now().Add(-time.Minute)
	if err := mcp.SaveOAuthToken(dataDir, server.URL, saved); err != nil {
		t.Fatalf("SaveOAuthToken expired fixture: %v", err)
	}
	mu.Lock()
	lastAuthorization = ""
	mu.Unlock()
	if _, err := transport.Call(context.Background(), "initialize", map[string]any{}); err != nil {
		t.Fatalf("HTTP transport initialize after refresh: %v", err)
	}
	mu.Lock()
	gotAuthorization = lastAuthorization
	gotRefreshCount := refreshCount
	mu.Unlock()
	if gotRefreshCount != 1 {
		t.Fatalf("expected one refresh-token exchange, got %d", gotRefreshCount)
	}
	if gotAuthorization != "Bearer refreshed_access" {
		t.Fatalf("expected refreshed bearer token on MCP request, got %q", gotAuthorization)
	}
	saved, ok = mcp.LoadOAuthToken(dataDir, server.URL)
	if !ok || saved.AccessToken != "refreshed_access" || saved.RefreshToken != "refresh_2" {
		t.Fatalf("expected refreshed token to be persisted, ok=%v token=%+v", ok, saved)
	}
}

func TestHTTPTransportPreservesConfiguredAuthorizationHeader(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("PXS_HOME", dataDir)

	var gotAuthorization atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization.Store(r.Header.Get("Authorization"))
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, req.ID)
	}))
	defer srv.Close()

	serverURL := srv.URL + "/mcp"
	if err := mcp.SaveOAuthToken(dataDir, serverURL, mcp.OAuthToken{AccessToken: "stored_token"}); err != nil {
		t.Fatalf("SaveOAuthToken: %v", err)
	}
	transport := mcp.NewHTTPTransport(mcp.ServerConfig{
		URL:     serverURL,
		Headers: map[string]string{"Authorization": "Bearer configured_token"},
	}, srv.Client())
	if _, err := transport.Call(context.Background(), "initialize", map[string]any{}); err != nil {
		t.Fatalf("transport call: %v", err)
	}
	if got := gotAuthorization.Load(); got != "Bearer configured_token" {
		t.Fatalf("configured Authorization header should win, got %v", got)
	}
}

func TestMCPResourcesPromptsAndImageBlocks(t *testing.T) {
	var sawPromptInput atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				URI       string         `json:"uri"`
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05"}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"picture","description":"Return an image"}]}}`, req.ID)
		case "resources/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resources":[{"uri":"mem://notes","name":"notes","description":"Shared notes","mimeType":"text/plain"}]}}`, req.ID)
		case "prompts/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[{"name":"review","description":"Review input"}]}}`, req.ID)
		case "resources/read":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"contents":[{"uri":%q,"mimeType":"text/plain","text":"resource text"}]}}`, req.ID, req.Params.URI)
		case "prompts/get":
			if req.Params.Name == "review" && req.Params.Arguments["input"] == "audit this" {
				sawPromptInput.Store(true)
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"messages":[{"role":"user","content":{"type":"text","text":"prompt text"}}]}}`, req.ID)
		case "tools/call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"see image"},{"type":"image","mimeType":"image/png","data":"aGVsbG8="}]}}`, req.ID)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	t.Setenv("PXS_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(fmt.Sprintf(`{"mcpServers":{"docs":{"url":%q}}}`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()
	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 3 {
		t.Fatalf("expected one MCP tool plus two resource helper tools, got %d", n)
	}

	resources := mgr.ListResources()
	if len(resources) != 1 || resources[0].Server != "docs" || resources[0].URI != "mem://notes" || resources[0].MimeType != "text/plain" {
		t.Fatalf("unexpected resources: %+v", resources)
	}
	prompts := mgr.ListPrompts()
	if len(prompts) != 1 || prompts[0].Server != "docs" || prompts[0].Name != "review" {
		t.Fatalf("unexpected prompts: %+v", prompts)
	}
	body, err := mgr.ReadResource(context.Background(), "docs", "mem://notes")
	if err != nil || body != "resource text" {
		t.Fatalf("ReadResource body=%q err=%v", body, err)
	}
	prompt, err := mgr.GetPrompt(context.Background(), "docs", "review", "audit this")
	if err != nil || prompt != "prompt text" {
		t.Fatalf("GetPrompt body=%q err=%v", prompt, err)
	}
	if !sawPromptInput.Load() {
		t.Fatal("expected prompts/get arguments to include input")
	}

	for _, name := range []string{"ListMCPResources", "ReadMCPResource"} {
		if _, ok := reg.Lookup(name); !ok {
			t.Fatalf("expected %s registered in extra index registry", name)
		}
	}
	readTool, _ := reg.Lookup("ReadMCPResource")
	readRes := readTool.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"server":"docs","uri":"mem://notes"}`))
	if readRes.IsError || readRes.Output != "resource text" {
		t.Fatalf("unexpected ReadMCPResource result: %+v", readRes)
	}

	picture, ok := reg.Lookup("mcp__docs__picture")
	if !ok {
		t.Fatal("expected picture tool registered")
	}
	res := picture.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{}`))
	if res.IsError || len(res.Blocks) != 1 {
		t.Fatalf("expected one image block, got %+v", res)
	}
	img := res.Blocks[0]
	if img.Type != "image" || img.MediaType != "image/png" || img.Data != "aGVsbG8=" {
		t.Fatalf("unexpected image block: %+v", img)
	}
}

func TestStdioReconnectAfterClosedPipe(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", t.TempDir())
	t.Setenv("GO_WANT_MCP_HELPER", "1")

	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(fmt.Sprintf(`{
		"mcpServers": {
			"helper": {"command": %q, "args": ["-test.run=TestHelperMCPStdioProcess"]}
		}
	}`, os.Args[0])), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()
	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 2 {
		t.Fatalf("expected 2 stdio MCP tools connected, got %d", n)
	}
	echoTool, ok := reg.Lookup("mcp__helper__echo")
	if !ok {
		t.Fatal("expected echo tool")
	}
	first := echoTool.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"msg":"kill"}`))
	if first.IsError || first.Output != "stdio:kill" {
		t.Fatalf("unexpected first output before helper exit: %+v", first)
	}

	// The helper exits after replying to "kill". The next call should transparently
	// respawn it, re-run initialize, and retry the original tools/call once.
	second := echoTool.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"msg":"after restart"}`))
	if second.IsError || second.Output != "stdio:after restart" {
		t.Fatalf("expected reconnect retry to succeed, got %+v", second)
	}
}

// TestHelperMCPStdioProcess acts as an isolated stdio MCP server when GO_WANT_MCP_HELPER=1.
func TestHelperMCPStdioProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil || req.ID == nil {
			continue
		}
		switch req.Method {
		case "initialize":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2024-11-05"}}`+"\n", *req.ID)
		case "tools/list":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"echo","description":"Echo text"},{"name":"fail","description":"Return an error"}]}}`+"\n", *req.ID)
		case "resources/list":
			if os.Getenv("MCP_HELPER_RESOURCES") == "1" {
				fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"resources":[{"uri":"file:///tmp/helper.txt","name":"helper.txt","description":"Helper resource","mimeType":"text/plain"}]}}`+"\n", *req.ID)
			} else {
				fmt.Printf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"method not found"}}`+"\n", *req.ID)
			}
		case "prompts/list":
			if os.Getenv("MCP_HELPER_RESOURCES") == "1" {
				fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"prompts":[{"name":"summarize","description":"Summarize input"}]}}`+"\n", *req.ID)
			} else {
				fmt.Printf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"method not found"}}`+"\n", *req.ID)
			}
		case "resources/read":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"contents":[{"uri":"file:///tmp/helper.txt","mimeType":"text/plain","text":"helper resource body"}]}}`+"\n", *req.ID)
		case "prompts/get":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"messages":[{"role":"user","content":{"type":"text","text":"prompt body"}}]}}`+"\n", *req.ID)
		case "tools/call":
			if req.Params.Name == "fail" {
				fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"isError":true,"content":[{"type":"text","text":"boom"}]}}`+"\n", *req.ID)
				continue
			}
			msg, _ := req.Params.Arguments["msg"].(string)
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"stdio:%s"}]}}`+"\n", *req.ID, msg)
			if msg == "kill" {
				os.Exit(3)
			}
		}
	}
	os.Exit(0)
}
