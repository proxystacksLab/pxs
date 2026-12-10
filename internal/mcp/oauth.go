package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// OAuthConfig configures OAuth authentication for a remote HTTP MCP server.
type OAuthConfig struct {
	ClientID string   `json:"client_id,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	AuthURL  string   `json:"auth_url,omitempty"`
	TokenURL string   `json:"token_url,omitempty"`
}

// OAuthToken is the persisted token material for one remote MCP server.
type OAuthToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
	TokenURL     string    `json:"token_url,omitempty"`
}

var oauthTokenStoreMu sync.Mutex

func oauthTokenStorePath(dataDir string) (string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", errors.New("OAuth token data directory is empty")
	}
	return filepath.Join(dataDir, "mcp_oauth.json"), nil
}

func loadOAuthTokenStore(dataDir string) (map[string]OAuthToken, error) {
	path, err := oauthTokenStorePath(dataDir)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]OAuthToken), nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return make(map[string]OAuthToken), nil
	}
	store := make(map[string]OAuthToken)
	if err := json.Unmarshal(raw, &store); err != nil {
		return nil, fmt.Errorf("parse OAuth token store %s: %w", path, err)
	}
	if store == nil {
		store = make(map[string]OAuthToken)
	}
	return store, nil
}

func saveOAuthTokenStore(dataDir string, store map[string]OAuthToken) error {
	path, err := oauthTokenStorePath(dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteFile(path, raw, 0o600)
}

// SaveOAuthToken persists tok under key in the shared MCP OAuth token store.
func SaveOAuthToken(dataDir, key string, tok OAuthToken) error {
	oauthTokenStoreMu.Lock()
	defer oauthTokenStoreMu.Unlock()

	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("OAuth token key must be non-empty")
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return errors.New("OAuth access token must be non-empty")
	}
	store, err := loadOAuthTokenStore(dataDir)
	if err != nil {
		return err
	}
	store[key] = tok
	return saveOAuthTokenStore(dataDir, store)
}

// LoadOAuthToken loads the token stored under key.
func LoadOAuthToken(dataDir, key string) (OAuthToken, bool) {
	oauthTokenStoreMu.Lock()
	defer oauthTokenStoreMu.Unlock()

	store, err := loadOAuthTokenStore(dataDir)
	if err != nil {
		return OAuthToken{}, false
	}
	tok, ok := store[key]
	return tok, ok
}

// RemoveOAuthToken deletes the token stored under key. Missing keys are ignored.
func RemoveOAuthToken(dataDir, key string) error {
	oauthTokenStoreMu.Lock()
	defer oauthTokenStoreMu.Unlock()

	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("OAuth token key must be non-empty")
	}
	store, err := loadOAuthTokenStore(dataDir)
	if err != nil {
		return err
	}
	if _, ok := store[key]; !ok {
		return nil
	}
	delete(store, key)
	return saveOAuthTokenStore(dataDir, store)
}

// GeneratePKCE creates an RFC 7636 S256 code verifier and challenge.
func GeneratePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func oauthContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func oauthHTTPClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

type oauthAuthorizationServerMetadata struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RegistrationEndpoint  string `json:"registration_endpoint"`
}

// DiscoverOAuthEndpoints resolves OAuth endpoints using explicit configuration
// first, then RFC 8414 authorization-server metadata, then conventional fallback paths.
func DiscoverOAuthEndpoints(ctx context.Context, client *http.Client, mcpServerURL string, override *OAuthConfig) (authURL, tokenURL, regURL string, err error) {
	u, err := url.Parse(strings.TrimSpace(mcpServerURL))
	if err != nil {
		return "", "", "", fmt.Errorf("parse MCP server URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", "", fmt.Errorf("MCP server URL must use http or https: %q", mcpServerURL)
	}
	if u.Host == "" {
		return "", "", "", fmt.Errorf("MCP server URL is missing a host: %q", mcpServerURL)
	}

	if override != nil {
		authURL = strings.TrimSpace(override.AuthURL)
		tokenURL = strings.TrimSpace(override.TokenURL)
	}
	if authURL != "" && tokenURL != "" {
		return authURL, tokenURL, "", nil
	}

	origin := (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	metadataURL := origin + "/.well-known/oauth-authorization-server"
	ctx = oauthContext(ctx)
	client = oauthHTTPClient(client)

	var metadata oauthAuthorizationServerMetadata
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err == nil {
		req.Header.Set("Accept", "application/json")
		if resp, doErr := client.Do(req); doErr == nil {
			func() {
				defer resp.Body.Close()
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
					return
				}
				_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&metadata)
			}()
		}
	}

	if authURL == "" {
		authURL = strings.TrimSpace(metadata.AuthorizationEndpoint)
	}
	if tokenURL == "" {
		tokenURL = strings.TrimSpace(metadata.TokenEndpoint)
	}
	regURL = strings.TrimSpace(metadata.RegistrationEndpoint)
	if authURL == "" {
		authURL = origin + "/authorize"
	}
	if tokenURL == "" {
		tokenURL = origin + "/token"
	}
	return authURL, tokenURL, regURL, nil
}

func randomURLSafeString(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func defaultOpenURL(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "linux":
		cmd = exec.Command("xdg-open", target)
	default:
		return fmt.Errorf("opening a browser is not supported on %s", runtime.GOOS)
	}
	return cmd.Start()
}

type oauthRegistrationResponse struct {
	ClientID string `json:"client_id"`
}

func registerOAuthClient(ctx context.Context, client *http.Client, regURL, callbackURL string) (string, error) {
	payload := map[string]any{
		"client_name":                "pxs",
		"redirect_uris":              []string{callbackURL},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, regURL, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("dynamic client registration: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("dynamic client registration failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out oauthRegistrationResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil {
		return "", fmt.Errorf("decode dynamic client registration response: %w", err)
	}
	if strings.TrimSpace(out.ClientID) == "" {
		return "", errors.New("dynamic client registration response did not include client_id")
	}
	return strings.TrimSpace(out.ClientID), nil
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
}

func postOAuthTokenForm(ctx context.Context, client *http.Client, tokenURL string, form url.Values) (oauthTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthTokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return oauthTokenResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return oauthTokenResponse{}, fmt.Errorf("OAuth token endpoint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out oauthTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&out); err != nil {
		return oauthTokenResponse{}, fmt.Errorf("decode OAuth token response: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return oauthTokenResponse{}, errors.New("OAuth token response did not include access_token")
	}
	return out, nil
}

func expiresAtFromNow(expiresIn int64) time.Time {
	if expiresIn <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(expiresIn) * time.Second)
}

type oauthCallbackResult struct {
	code string
	err  error
}

// AuthenticateOAuth runs the browser-based OAuth authorization-code flow with PKCE.
func AuthenticateOAuth(ctx context.Context, dataDir, serverName string, srv ServerConfig, httpClient *http.Client, openURL func(string) error, out io.Writer) (*OAuthToken, error) {
	ctx = oauthContext(ctx)
	httpClient = oauthHTTPClient(httpClient)
	if out == nil {
		out = io.Discard
	}
	serverURL := strings.TrimSpace(srv.URL)
	if serverURL == "" {
		return nil, errors.New("OAuth authentication requires a remote MCP server URL")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind OAuth loopback listener: %w", err)
	}
	callbackURL := "http://" + listener.Addr().String() + "/callback"

	state, err := randomURLSafeString(32)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	var override *OAuthConfig
	if srv.OAuth != nil {
		cp := *srv.OAuth
		override = &cp
	}
	authEndpoint, tokenEndpoint, regEndpoint, err := DiscoverOAuthEndpoints(ctx, httpClient, serverURL, override)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	clientID := ""
	scopes := []string(nil)
	if srv.OAuth != nil {
		clientID = strings.TrimSpace(srv.OAuth.ClientID)
		scopes = append(scopes, srv.OAuth.Scopes...)
	}
	if clientID == "" {
		if regEndpoint != "" {
			clientID, err = registerOAuthClient(ctx, httpClient, regEndpoint, callbackURL)
			if err != nil {
				_ = listener.Close()
				return nil, err
			}
		} else {
			clientID = "pxs-cli"
		}
	}

	resultCh := make(chan oauthCallbackResult, 1)
	sendResult := func(res oauthCallbackResult) {
		select {
		case resultCh <- res:
		default:
		}
	}
	callbackServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/callback" {
				http.NotFound(w, r)
				return
			}
			q := r.URL.Query()
			if oauthErr := q.Get("error"); oauthErr != "" {
				desc := q.Get("error_description")
				http.Error(w, "OAuth authorization failed: "+oauthErr+" "+desc, http.StatusBadRequest)
				if desc != "" {
					oauthErr += ": " + desc
				}
				sendResult(oauthCallbackResult{err: fmt.Errorf("OAuth authorization failed: %s", oauthErr)})
				return
			}
			if q.Get("state") != state {
				http.Error(w, "OAuth state mismatch", http.StatusBadRequest)
				sendResult(oauthCallbackResult{err: errors.New("OAuth callback state mismatch")})
				return
			}
			code := q.Get("code")
			if code == "" {
				http.Error(w, "OAuth callback is missing code", http.StatusBadRequest)
				sendResult(oauthCallbackResult{err: errors.New("OAuth callback is missing authorization code")})
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Authentication complete</title></head><body><p>Authentication complete. You may close this tab.</p></body></html>`)
			sendResult(oauthCallbackResult{code: code})
		}),
	}
	serveErrCh := make(chan error, 1)
	go func() {
		serveErr := callbackServer.Serve(listener)
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		serveErrCh <- serveErr
	}()
	serverDone := make(chan struct{})
	defer close(serverDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = callbackServer.Close()
		case <-serverDone:
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = callbackServer.Shutdown(shutdownCtx)
	}()

	authURL, err := url.Parse(authEndpoint)
	if err != nil {
		return nil, fmt.Errorf("parse OAuth authorization endpoint: %w", err)
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", callbackURL)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	authURL.RawQuery = q.Encode()

	displayName := serverName
	if strings.TrimSpace(displayName) == "" {
		displayName = serverURL
	}
	fmt.Fprintf(out, "Opening browser to authenticate MCP server %q.\nIf the browser does not open, visit:\n%s\n", displayName, authURL.String())
	if openURL == nil {
		openURL = defaultOpenURL
	}
	if err := openURL(authURL.String()); err != nil {
		fmt.Fprintf(out, "Warning: could not open browser automatically: %v\n", err)
	}

	var code string
	select {
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}
		code = res.code
	case serveErr := <-serveErrCh:
		if serveErr != nil {
			return nil, fmt.Errorf("OAuth loopback listener: %w", serveErr)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("OAuth loopback listener closed before callback")
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", callbackURL)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	tokenResp, err := postOAuthTokenForm(ctx, httpClient, tokenEndpoint, form)
	if err != nil {
		return nil, err
	}

	tok := OAuthToken{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		TokenType:    tokenResp.TokenType,
		ExpiresAt:    expiresAtFromNow(tokenResp.ExpiresIn),
		ClientID:     clientID,
		TokenURL:     tokenEndpoint,
	}
	if err := SaveOAuthToken(dataDir, serverURL, tok); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "Authenticated MCP server %q.\n", displayName)
	return &tok, nil
}

// RefreshOAuthToken exchanges tok's refresh token for a new access token and persists it.
func RefreshOAuthToken(ctx context.Context, client *http.Client, dataDir, key string, tok OAuthToken) (OAuthToken, error) {
	if strings.TrimSpace(tok.RefreshToken) == "" {
		return OAuthToken{}, errors.New("OAuth token does not include a refresh token")
	}
	ctx = oauthContext(ctx)
	client = oauthHTTPClient(client)
	tokenURL := strings.TrimSpace(tok.TokenURL)
	if tokenURL == "" {
		_, discoveredTokenURL, _, err := DiscoverOAuthEndpoints(ctx, client, key, nil)
		if err != nil {
			return OAuthToken{}, err
		}
		tokenURL = discoveredTokenURL
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", tok.RefreshToken)
	if strings.TrimSpace(tok.ClientID) != "" {
		form.Set("client_id", tok.ClientID)
	}
	tokenResp, err := postOAuthTokenForm(ctx, client, tokenURL, form)
	if err != nil {
		return OAuthToken{}, err
	}

	updated := tok
	updated.AccessToken = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		updated.RefreshToken = tokenResp.RefreshToken
	}
	if tokenResp.TokenType != "" {
		updated.TokenType = tokenResp.TokenType
	}
	updated.ExpiresAt = expiresAtFromNow(tokenResp.ExpiresIn)
	updated.TokenURL = tokenURL
	if err := SaveOAuthToken(dataDir, key, updated); err != nil {
		return OAuthToken{}, err
	}
	return updated, nil
}
