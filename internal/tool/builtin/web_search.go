package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type WebSearchTool struct {
	GatewayBaseURL    string
	APIKey            string
	HTTPClient        *http.Client
	SearchURLOverride string
}

type webSearchResult struct {
	Title   string
	URL     string
	Snippet string
}

func (WebSearchTool) Name() string { return "WebSearch" }
func (WebSearchTool) Description() string {
	return "Search the web and return a numbered Markdown list of results. Supports Brave, Tavily, a configured search gateway, and a DuckDuckGo HTML fallback. Read-only."
}
func (WebSearchTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Search query"},
			"max_results": {"type": "integer", "description": "Maximum number of results (default 8, max 15)"},
			"allowed_domains": {"type": "array", "items": {"type": "string"}, "description": "Only include results from these domains"},
			"blocked_domains": {"type": "array", "items": {"type": "string"}, "description": "Exclude results from these domains"}
		},
		"required": ["query"]
	}`)
}
func (WebSearchTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (WebSearchTool) IsMutating(json.RawMessage) bool                      { return false }
func (WebSearchTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (WebSearchTool) Summarize(input json.RawMessage) string {
	var a struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("WebSearch(%s)", a.Query)
}

func (t WebSearchTool) Execute(ctx context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Query          string   `json:"query"`
		MaxResults     int      `json:"max_results"`
		AllowedDomains []string `json:"allowed_domains"`
		BlockedDomains []string `json:"blocked_domains"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Query) == "" {
		return tool.Result{Output: "Error: query is required", IsError: true}
	}
	a.Query = strings.TrimSpace(a.Query)
	if a.MaxResults <= 0 {
		a.MaxResults = 8
	}
	if a.MaxResults > 15 {
		a.MaxResults = 15
	}

	results, backend, err := t.search(ctx, a.Query, a.MaxResults, a.AllowedDomains, a.BlockedDomains)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Error searching the web: %v", err), IsError: true}
	}
	results = filterWebSearchResults(results, a.AllowedDomains, a.BlockedDomains, a.MaxResults)
	if len(results) == 0 {
		return tool.Result{Output: fmt.Sprintf("No results found for %q.", a.Query)}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Search results for %q (%s):\n\n", a.Query, backend)
	for i, r := range results {
		title := strings.TrimSpace(r.Title)
		if title == "" {
			title = r.URL
		}
		fmt.Fprintf(&sb, "%d. [%s](%s)\n", i+1, title, r.URL)
		if snippet := strings.TrimSpace(r.Snippet); snippet != "" {
			fmt.Fprintf(&sb, "   %s\n", snippet)
		}
	}
	return tool.Result{Output: strings.TrimRight(sb.String(), "\n")}
}

func (t WebSearchTool) search(ctx context.Context, query string, maxResults int, allowed, blocked []string) ([]webSearchResult, string, error) {
	client := t.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if endpoint := strings.TrimSpace(t.SearchURLOverride); endpoint != "" {
		results, err := searchOverride(ctx, client, endpoint, query, maxResults, allowed, blocked, t.APIKey)
		return results, "configured search endpoint", err
	}
	if key := strings.TrimSpace(os.Getenv("BRAVE_SEARCH_API_KEY")); key != "" {
		results, err := searchBrave(ctx, client, key, query, maxResults)
		return results, "Brave", err
	}
	if key := strings.TrimSpace(os.Getenv("TAVILY_API_KEY")); key != "" {
		results, err := searchTavily(ctx, client, key, query, maxResults, allowed, blocked)
		return results, "Tavily", err
	}
	if base := strings.TrimSpace(t.GatewayBaseURL); base != "" && strings.TrimSpace(t.APIKey) != "" && os.Getenv("PXS_GATEWAY_SEARCH") == "1" {
		if results, err := searchOverride(ctx, client, gatewaySearchURL(base), query, maxResults, allowed, blocked, t.APIKey); err == nil && len(results) > 0 {
			return results, "search gateway", nil
		}
	}
	results, err := searchDuckDuckGo(ctx, client, query)
	return results, "DuckDuckGo", err
}

func gatewaySearchURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, "/search") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/search"
	}
	return base + "/v1/search"
}

func searchOverride(ctx context.Context, client *http.Client, endpoint, query string, maxResults int, allowed, blocked []string, apiKey string) ([]webSearchResult, error) {
	if strings.Contains(endpoint, "{query}") {
		replaced := strings.ReplaceAll(endpoint, "{query}", url.QueryEscape(query))
		return searchGET(ctx, client, replaced, apiKey, "")
	}

	payload := map[string]any{
		"query":           query,
		"max_results":     maxResults,
		"allowed_domains": allowed,
		"blocked_domains": blocked,
	}
	body, _ := json.Marshal(payload)
	if u, parseErr := url.Parse(endpoint); parseErr == nil {
		q := u.Query()
		if q.Get("q") == "" {
			q.Set("q", query)
		}
		if q.Get("count") == "" {
			q.Set("count", fmt.Sprintf("%d", maxResults))
		}
		u.RawQuery = q.Encode()
		endpoint = u.String()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	results, status, err := executeSearchRequest(client, req)
	if err == nil {
		return results, nil
	}
	if status != http.StatusBadRequest && status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		return nil, err
	}

	u, uerr := url.Parse(endpoint)
	if uerr != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", fmt.Sprintf("%d", maxResults))
	u.RawQuery = q.Encode()
	return searchGET(ctx, client, u.String(), apiKey, "")
}

func searchGET(ctx context.Context, client *http.Client, endpoint, bearerKey, braveKey string) ([]webSearchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/html;q=0.8")
	if bearerKey != "" {
		req.Header.Set("Authorization", "Bearer "+bearerKey)
	}
	if braveKey != "" {
		req.Header.Set("X-Subscription-Token", braveKey)
	}
	results, _, err := executeSearchRequest(client, req)
	return results, err
}

func executeSearchRequest(client *http.Client, req *http.Request) ([]webSearchResult, int, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	if resp.StatusCode >= 400 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 240 {
			snippet = snippet[:240] + "..."
		}
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	if looksLikeHTML(string(raw[:minInt(len(raw), 512)])) || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "html") {
		return parseDuckDuckGoHTML(string(raw)), resp.StatusCode, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("search response was neither recognizable JSON nor HTML")
	}
	return parseSearchJSON(raw), resp.StatusCode, nil
}

func searchBrave(ctx context.Context, client *http.Client, key, query string, maxResults int) ([]webSearchResult, error) {
	u, err := url.Parse("https://api.search.brave.com/res/v1/web/search")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", fmt.Sprintf("%d", maxResults))
	u.RawQuery = q.Encode()
	return searchGET(ctx, client, u.String(), "", key)
}

func searchTavily(ctx context.Context, client *http.Client, key, query string, maxResults int, allowed, blocked []string) ([]webSearchResult, error) {
	payload := map[string]any{
		"api_key":         key,
		"query":           query,
		"max_results":     maxResults,
		"include_domains": allowed,
		"exclude_domains": blocked,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	results, _, err := executeSearchRequest(client, req)
	return results, err
}

func searchDuckDuckGo(ctx context.Context, client *http.Client, query string) ([]webSearchResult, error) {
	u := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; pxs/"+config.Version+"; +https://proxystacks.com)")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d from DuckDuckGo", resp.StatusCode)
	}
	return parseDuckDuckGoHTML(string(raw)), nil
}

type flexibleSearchResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Link        string `json:"link"`
	Description string `json:"description"`
	Snippet     string `json:"snippet"`
	Content     string `json:"content"`
	Text        string `json:"text"`
}

func parseSearchJSON(raw []byte) []webSearchResult {
	var arrayPayload []flexibleSearchResult
	if json.Unmarshal(raw, &arrayPayload) == nil && len(arrayPayload) > 0 {
		return normalizeFlexibleResults(arrayPayload)
	}

	var payload struct {
		Results []flexibleSearchResult `json:"results"`
		Items   []flexibleSearchResult `json:"items"`
		Web     struct {
			Results []flexibleSearchResult `json:"results"`
		} `json:"web"`
		Data struct {
			Results []flexibleSearchResult `json:"results"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	switch {
	case len(payload.Results) > 0:
		return normalizeFlexibleResults(payload.Results)
	case len(payload.Web.Results) > 0:
		return normalizeFlexibleResults(payload.Web.Results)
	case len(payload.Data.Results) > 0:
		return normalizeFlexibleResults(payload.Data.Results)
	default:
		return normalizeFlexibleResults(payload.Items)
	}
}

func normalizeFlexibleResults(in []flexibleSearchResult) []webSearchResult {
	out := make([]webSearchResult, 0, len(in))
	for _, r := range in {
		u := strings.TrimSpace(r.URL)
		if u == "" {
			u = strings.TrimSpace(r.Link)
		}
		if u == "" {
			continue
		}
		snippet := firstNonEmpty(r.Snippet, r.Description, r.Content, r.Text)
		out = append(out, webSearchResult{
			Title:   strings.TrimSpace(r.Title),
			URL:     u,
			Snippet: strings.TrimSpace(snippet),
		})
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

var (
	reDDGAnchor  = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	reDDGAttr    = regexp.MustCompile(`(?is)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	reDDGSnippet = regexp.MustCompile(`(?is)<(?:a|div)\b[^>]*class\s*=\s*["'][^"']*result__snippet[^"']*["'][^>]*>(.*?)</(?:a|div)>`)
)

func parseDuckDuckGoHTML(doc string) []webSearchResult {
	matches := reDDGAnchor.FindAllStringSubmatchIndex(doc, -1)
	results := make([]webSearchResult, 0, len(matches))
	for _, m := range matches {
		attrs := parseHTMLAttrs(doc[m[2]:m[3]])
		className := attrs["class"]
		if !strings.Contains(className, "result__a") {
			continue
		}
		href := unwrapDuckDuckGoURL(attrs["href"])
		if href == "" {
			continue
		}
		title := html.UnescapeString(cleanInline(doc[m[4]:m[5]]))
		end := m[1]
		windowEnd := len(doc)
		if end+1800 < windowEnd {
			windowEnd = end + 1800
		}
		snippet := ""
		if end < windowEnd {
			if sm := reDDGSnippet.FindStringSubmatch(doc[end:windowEnd]); sm != nil {
				snippet = html.UnescapeString(cleanInline(sm[1]))
			}
		}
		results = append(results, webSearchResult{Title: title, URL: href, Snippet: snippet})
	}
	return results
}

func parseHTMLAttrs(src string) map[string]string {
	out := make(map[string]string)
	for _, m := range reDDGAttr.FindAllStringSubmatch(src, -1) {
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		out[strings.ToLower(m[1])] = html.UnescapeString(val)
	}
	return out
}

func unwrapDuckDuckGoURL(raw string) string {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if uddg := u.Query().Get("uddg"); uddg != "" {
		if unescaped, err := url.QueryUnescape(uddg); err == nil {
			uddg = unescaped
		}
		return uddg
	}
	return raw
}

func filterWebSearchResults(results []webSearchResult, allowed, blocked []string, maxResults int) []webSearchResult {
	allowed = normalizeDomainList(allowed)
	blocked = normalizeDomainList(blocked)
	seen := make(map[string]bool)
	out := make([]webSearchResult, 0, len(results))
	for _, r := range results {
		if len(out) >= maxResults {
			break
		}
		u, err := url.Parse(r.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		host := normalizeDomain(u.Hostname())
		if len(allowed) > 0 && !domainListMatches(host, allowed) {
			continue
		}
		if len(blocked) > 0 && domainListMatches(host, blocked) {
			continue
		}
		key := strings.TrimRight(strings.ToLower(r.URL), "/")
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

func normalizeDomainList(domains []string) []string {
	out := make([]string, 0, len(domains))
	for _, d := range domains {
		if normalized := normalizeDomain(d); normalized != "" {
			out = append(out, normalized)
		}
	}
	return out
}

func normalizeDomain(d string) string {
	d = strings.ToLower(strings.TrimSpace(d))
	d = strings.TrimPrefix(d, "http://")
	d = strings.TrimPrefix(d, "https://")
	if idx := strings.IndexByte(d, '/'); idx >= 0 {
		d = d[:idx]
	}
	d = strings.TrimSuffix(d, ".")
	return strings.TrimPrefix(d, "www.")
}

func domainListMatches(host string, domains []string) bool {
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
