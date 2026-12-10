package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/tool"
)

const (
	webFetchMaxBodyBytes = 10 << 20
	webFetchMaxMarkdown  = 100_000
	webFetchRawPreview   = 30_000
	webFetchCacheTTL     = 15 * time.Minute
)

type webCacheEntry struct {
	content string
	at      time.Time
}

var (
	webCacheMu sync.Mutex
	webCache   = make(map[string]webCacheEntry)
)

// WebFetchTool fetches a URL, converts HTML to Markdown, and answers a prompt about it
// using the fast model (via Summarizer) — mirroring the WebFetch tool.
type WebFetchTool struct {
	Summarizer func(ctx context.Context, content, prompt string) (string, error)
	Client     *http.Client
}

func (WebFetchTool) Name() string { return "WebFetch" }
func (WebFetchTool) Description() string {
	return "Fetch a URL (HTML is converted to Markdown) and answer a prompt about its content using a fast model. " +
		"Read-only. HTTP is upgraded to HTTPS, cross-host redirects are reported instead of followed, and results are cached for 15 minutes. " +
		"For GitHub resources prefer the gh CLI via Bash."
}
func (WebFetchTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"url": {"type": "string", "format": "uri", "description": "Fully-formed URL to fetch"},
			"prompt": {"type": "string", "description": "What information to extract from the page"}
		},
		"required": ["url", "prompt"]
	}`)
}
func (WebFetchTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (WebFetchTool) IsMutating(json.RawMessage) bool                      { return false }
func (WebFetchTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (WebFetchTool) Summarize(input json.RawMessage) string {
	var a struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("WebFetch(%s)", a.URL)
}

func (t WebFetchTool) Execute(ctx context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		URL    string `json:"url"`
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.URL) == "" {
		return tool.Result{Output: "Error: url is required", IsError: true}
	}
	u, err := normalizeFetchURL(a.URL)
	if err != nil {
		return tool.Result{Output: "Error: " + err.Error(), IsError: true}
	}
	key := u.String()

	content, cached := webCacheGet(key)
	if !cached {
		fetched, redirectTo, ferr := fetchURL(ctx, t.Client, u)
		if ferr != nil {
			return tool.Result{Output: fmt.Sprintf("Error fetching %s: %v", key, ferr), IsError: true}
		}
		if redirectTo != "" {
			return tool.Result{Output: fmt.Sprintf(
				"REDIRECT DETECTED: The URL redirects to a different host.\n\nOriginal URL: %s\nRedirect URL: %s\n\nTo fetch the redirected content, call WebFetch again with url=%q.",
				key, redirectTo, redirectTo)}
		}
		content = fetched
		webCachePut(key, content)
	}

	if strings.TrimSpace(a.Prompt) != "" && t.Summarizer != nil {
		ans, serr := t.Summarizer(ctx, content, a.Prompt)
		if serr == nil && strings.TrimSpace(ans) != "" {
			return tool.Result{Output: strings.TrimSpace(ans)}
		}
	}

	preview := truncateUTF8(content, webFetchRawPreview)
	if len(preview) < len(content) {
		preview += fmt.Sprintf("\n\n... [%d more characters truncated]", len(content)-len(preview))
	}
	return tool.Result{Output: fmt.Sprintf("Fetched %s (%d characters of Markdown)\n\n%s", key, len(content), preview)}
}

func normalizeFetchURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (only http/https)", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("URL has no host")
	}
	if scheme == "http" && !isLoopbackHost(u.Hostname()) {
		u.Scheme = "https"
	}
	u.Fragment = ""
	return u, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sameSiteHost(a, b string) bool {
	return strings.TrimPrefix(strings.ToLower(a), "www.") == strings.TrimPrefix(strings.ToLower(b), "www.")
}

func fetchURL(ctx context.Context, client *http.Client, u *url.URL) (string, string, error) {
	c := http.Client{Timeout: 30 * time.Second}
	if client != nil {
		c.Transport = client.Transport
		if client.Timeout > 0 {
			c.Timeout = client.Timeout
		}
	}
	origHost := u.Host
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !sameSiteHost(req.URL.Host, origHost) {
			return http.ErrUseLastResponse
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; pxs/"+config.Version+"; +https://proxystacks.com)")
	req.Header.Set("Accept", "text/markdown, text/html;q=0.9, text/plain;q=0.8, */*;q=0.5")

	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := resp.Header.Get("Location"); loc != "" {
			if target, perr := resp.Request.URL.Parse(loc); perr == nil {
				return "", target.String(), nil
			}
			return "", loc, nil
		}
	}
	if resp.StatusCode >= 400 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, webFetchMaxBodyBytes))
	if err != nil {
		return "", "", err
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	body := string(raw)

	var content string
	switch {
	case strings.Contains(ct, "html") || (ct == "" && looksLikeHTML(body)):
		content = HTMLToMarkdown(body)
	case strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || strings.Contains(ct, "xml") ||
		strings.Contains(ct, "javascript") || strings.Contains(ct, "yaml") || ct == "":
		content = body
	default:
		return "", "", fmt.Errorf("unsupported content type %q", ct)
	}
	if !utf8.ValidString(content) {
		content = strings.ToValidUTF8(content, "\uFFFD")
	}
	if len(content) > webFetchMaxMarkdown {
		content = truncateUTF8(content, webFetchMaxMarkdown) + "\n\n... [content truncated]"
	}
	return content, "", nil
}

func looksLikeHTML(s string) bool {
	head := strings.ToLower(s)
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html")
}

func webCacheGet(key string) (string, bool) {
	webCacheMu.Lock()
	defer webCacheMu.Unlock()
	now := time.Now()
	for k, e := range webCache {
		if now.Sub(e.at) > webFetchCacheTTL {
			delete(webCache, k)
		}
	}
	e, ok := webCache[key]
	return e.content, ok
}

func webCachePut(key, content string) {
	webCacheMu.Lock()
	webCache[key] = webCacheEntry{content: content, at: time.Now()}
	webCacheMu.Unlock()
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

var (
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	reDropBlocks  = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<script\b.*?</script>`),
		regexp.MustCompile(`(?is)<style\b.*?</style>`),
		regexp.MustCompile(`(?is)<noscript\b.*?</noscript>`),
		regexp.MustCompile(`(?is)<svg\b.*?</svg>`),
		regexp.MustCompile(`(?is)<template\b.*?</template>`),
		regexp.MustCompile(`(?is)<iframe\b.*?</iframe>`),
	}
	reTitle    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reHead     = regexp.MustCompile(`(?is)<head\b.*?</head>`)
	rePre      = regexp.MustCompile(`(?is)<pre\b[^>]*>(.*?)</pre>`)
	reHeadings = func() []*regexp.Regexp {
		var out []*regexp.Regexp
		for i := 1; i <= 6; i++ {
			out = append(out, regexp.MustCompile(fmt.Sprintf(`(?is)<h%d\b[^>]*>(.*?)</h%d>`, i, i)))
		}
		return out
	}()
	reAnchor = regexp.MustCompile(`(?is)<a\b[^>]*?href\s*=\s*["']([^"']*)["'][^>]*>(.*?)</a>`)
	reCode   = regexp.MustCompile(`(?is)<code\b[^>]*>(.*?)</code>`)
	reStrong = regexp.MustCompile(`(?is)<(?:strong|b)\b[^>]*>(.*?)</(?:strong|b)>`)
	reEm     = regexp.MustCompile(`(?is)<(?:em|i)\b[^>]*>(.*?)</(?:em|i)>`)
	reLI     = regexp.MustCompile(`(?i)<li\b[^>]*>`)
	reBR     = regexp.MustCompile(`(?i)<br\s*/?>`)
	reCell   = regexp.MustCompile(`(?i)</t[dh]>`)
	reBlock  = regexp.MustCompile(`(?i)</?(?:p|div|section|article|ul|ol|table|thead|tbody|tr|blockquote|header|footer|nav|main|aside|figure|figcaption|dl|dt|dd|hr|form|li)\b[^>]*>`)
	reTag    = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces = regexp.MustCompile(`[ \t\f\v\x{00a0}]+`)
	reManyNL = regexp.MustCompile(`\n{3,}`)
)

func stripTags(s string) string { return reTag.ReplaceAllString(s, "") }

func cleanInline(s string) string {
	s = strings.ReplaceAll(stripTags(s), "\n", " ")
	return strings.TrimSpace(reSpaces.ReplaceAllString(s, " "))
}

// HTMLToMarkdown converts HTML into compact, readable Markdown using only the Go standard library.
func HTMLToMarkdown(src string) string {
	s := reHTMLComment.ReplaceAllString(src, "")
	title := ""
	if m := reTitle.FindStringSubmatch(s); m != nil {
		title = html.UnescapeString(cleanInline(m[1]))
	}
	s = reHead.ReplaceAllString(s, "")
	for _, re := range reDropBlocks {
		s = re.ReplaceAllString(s, "")
	}

	var blocks []string
	s = rePre.ReplaceAllStringFunc(s, func(m string) string {
		inner := rePre.FindStringSubmatch(m)[1]
		code := html.UnescapeString(stripTags(inner))
		blocks = append(blocks, "```\n"+strings.Trim(code, "\n")+"\n```")
		return fmt.Sprintf("\n\x00PXSBLOCK%d\x00\n", len(blocks)-1)
	})

	for i, re := range reHeadings {
		prefix := strings.Repeat("#", i+1)
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			inner := cleanInline(re.FindStringSubmatch(m)[1])
			if inner == "" {
				return "\n"
			}
			return "\n\n" + prefix + " " + inner + "\n\n"
		})
	}
	s = reAnchor.ReplaceAllStringFunc(s, func(m string) string {
		sub := reAnchor.FindStringSubmatch(m)
		text := cleanInline(sub[2])
		href := strings.TrimSpace(html.UnescapeString(sub[1]))
		if text == "" {
			return ""
		}
		lower := strings.ToLower(href)
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(lower, "javascript:") {
			return text
		}
		return "[" + text + "](" + href + ")"
	})
	s = reCode.ReplaceAllStringFunc(s, func(m string) string {
		return "`" + cleanInline(reCode.FindStringSubmatch(m)[1]) + "`"
	})
	s = reStrong.ReplaceAllStringFunc(s, func(m string) string {
		inner := cleanInline(reStrong.FindStringSubmatch(m)[1])
		if inner == "" {
			return ""
		}
		return "**" + inner + "**"
	})
	s = reEm.ReplaceAllStringFunc(s, func(m string) string {
		inner := cleanInline(reEm.FindStringSubmatch(m)[1])
		if inner == "" {
			return ""
		}
		return "*" + inner + "*"
	})
	s = reLI.ReplaceAllString(s, "\n- ")
	s = reBR.ReplaceAllString(s, "\n")
	s = reCell.ReplaceAllString(s, " | ")
	s = reBlock.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(strings.ToLower(m), "<li") {
			return m
		}
		return "\n"
	})
	s = stripTags(s)
	s = html.UnescapeString(s)

	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(reSpaces.ReplaceAllString(line, " "))
	}
	s = strings.Join(lines, "\n")
	s = reManyNL.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)

	for i, b := range blocks {
		s = strings.Replace(s, fmt.Sprintf("\x00PXSBLOCK%d\x00", i), b, 1)
	}
	if title != "" && !strings.Contains(s, title) {
		s = "Title: " + title + "\n\n" + s
	}
	return s
}
