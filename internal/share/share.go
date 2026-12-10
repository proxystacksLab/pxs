package share

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
)

var (
	secretKeyRe   = regexp.MustCompile(`sk-[A-Za-z0-9_-]{10,}`)
	bearerTokenRe = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._-]{10,}`)
)

// RedactSecrets masks API keys and bearer tokens before exporting replay HTML.
func RedactSecrets(s string) string {
	s = secretKeyRe.ReplaceAllString(s, "sk-***REDACTED***")
	s = bearerTokenRe.ReplaceAllString(s, "Bearer ***REDACTED***")
	return s
}

// ExportSessionHTML renders a self-contained dark-mode HTML session replay with ProxyStacks
// savings metrics, writes it to disk, and returns (outPath, htmlDoc, meta, err).
func ExportSessionHTML(cfg *config.Config, dag *store.DAGStore, sessionID, outPath string) (string, string, *store.SessionMeta, error) {
	if dag == nil {
		return "", "", nil, fmt.Errorf("session store is nil")
	}

	var meta *store.SessionMeta
	if sessionID != "" {
		m, ok := dag.GetSession(sessionID)
		if !ok {
			return "", "", nil, fmt.Errorf("session %q not found", sessionID)
		}
		meta = m
	} else {
		list := dag.ListSessions()
		if len(list) == 0 {
			return "", "", nil, fmt.Errorf("no sessions recorded yet")
		}
		meta = list[0]
	}

	entries, err := dag.LoadBranch(meta.ID, "")
	if err != nil {
		return "", "", nil, err
	}

	if outPath == "" {
		shortID := meta.ID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		outPath = filepath.Join(cfg.WorkDir, fmt.Sprintf("pxs-replay-%s.html", shortID))
	}

	refLink := strings.TrimRight(cfg.BaseURL, "/")
	if refLink == "" {
		refLink = config.DefaultGatewayBaseURL
	}
	if cfg.ReferralUID != "" {
		refLink += "/?ref=" + html.EscapeString(cfg.ReferralUID) + "&utm_source=pxs_share"
	} else {
		refLink += "/?utm_source=pxs_share"
	}

	baseline := meta.TotalCostUSD + meta.SavedCostUSD
	savedPct := 0.0
	if baseline > 0 {
		savedPct = (meta.SavedCostUSD / baseline) * 100.0
	}

	var turnsHTML strings.Builder
	for _, e := range entries {
		if e.Kind == ir.EntryCompactBoundary {
			fmt.Fprintf(&turnsHTML, `<div class="compact-banner">⚡ Context Compacted — Summary Preserved</div>`)
			continue
		}
		if e.Message == nil || e.Message.IsMeta {
			continue
		}
		m := e.Message
		roleClass := "user"
		roleTitle := "Developer"
		if m.Role == ir.RoleAssistant {
			roleClass = "assistant"
			roleTitle = "pxs (" + html.EscapeString(m.Model) + ")"
		}
		fmt.Fprintf(&turnsHTML, `<section class="msg %s"><header>%s</header>`, roleClass, roleTitle)
		for _, b := range m.Content {
			switch b.Type {
			case ir.BlockThinking:
				if b.Thinking != "" {
					fmt.Fprintf(&turnsHTML, `<details class="thinking"><summary>Reasoning trace</summary><pre>%s</pre></details>`, html.EscapeString(RedactSecrets(b.Thinking)))
				}
			case ir.BlockText:
				if b.Text != "" {
					fmt.Fprintf(&turnsHTML, `<div class="prose"><pre>%s</pre></div>`, html.EscapeString(RedactSecrets(b.Text)))
				}
			case ir.BlockToolUse:
				fmt.Fprintf(&turnsHTML, `<div class="tool-call">🔧 <strong>%s</strong> <code>%s</code></div>`,
					html.EscapeString(b.Name), html.EscapeString(clipShare(RedactSecrets(string(b.Input)), 180)))
			case ir.BlockToolResult:
				status := "✓"
				if b.IsError {
					status = "✗"
				}
				fmt.Fprintf(&turnsHTML, `<details class="tool-res"><summary>%s Tool Result</summary><pre>%s</pre></details>`,
					status, html.EscapeString(clipShare(RedactSecrets(b.ResultText()), 1500)))
			}
		}
		turnsHTML.WriteString(`</section>`)
	}

	doc := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s — pxs Session Replay</title>
<style>
  :root { color-scheme: dark; --bg:#0b0f17; --card:#131a26; --border:#243044; --accent:#38bdf8; --green:#34d399; --text:#e2e8f0; --muted:#94a3b8; }
  body { margin:0; font-family: ui-sans-serif, system-ui, -apple-system, sans-serif; background:var(--bg); color:var(--text); line-height:1.55; }
  .wrap { max-width:920px; margin:0 auto; padding:32px 20px 64px; }
  .hero { background:linear-gradient(135deg,#111827,#0f172a); border:1px solid var(--border); border-radius:14px; padding:24px; margin-bottom:24px; display:flex; justify-content:space-between; align-items:center; gap:16px; flex-wrap:wrap; }
  .hero h1 { margin:0 0 6px; font-size:20px; }
  .stats { display:flex; gap:14px; flex-wrap:wrap; font-size:13px; color:var(--muted); }
  .badge-save { background:rgba(52,211,153,0.14); color:var(--green); border:1px solid rgba(52,211,153,0.35); padding:4px 10px; border-radius:999px; font-weight:600; }
  .cta { background:var(--accent); color:#020617; text-decoration:none; font-weight:700; padding:10px 16px; border-radius:8px; font-size:14px; }
  .msg { background:var(--card); border:1px solid var(--border); border-radius:12px; padding:16px 18px; margin-bottom:14px; }
  .msg.user { border-left:3px solid var(--accent); }
  .msg.assistant { border-left:3px solid var(--green); }
  .msg header { font-size:12px; font-weight:700; text-transform:uppercase; letter-spacing:0.04em; color:var(--muted); margin-bottom:8px; }
  pre { white-space:pre-wrap; word-break:break-word; margin:0; font-family:ui-monospace, SFMono-Regular, Menlo, monospace; font-size:13px; }
  .tool-call { margin:8px 0; padding:8px 12px; background:#0d131f; border-radius:8px; font-size:13px; }
  details { margin:8px 0; font-size:12px; color:var(--muted); }
  .compact-banner { text-align:center; padding:8px; color:var(--accent); font-size:12px; margin:12px 0; border-top:1px dashed var(--border); border-bottom:1px dashed var(--border); }
</style>
</head>
<body>
<div class="wrap">
  <div class="hero">
    <div>
      <h1>%s</h1>
      <div class="stats">
        <span>Preset: <strong>%s</strong></span>
        <span>Actual Spend: <strong>$%.4f</strong></span>
        <span class="badge-save">⚡ Saved $%.4f (%.0f%% vs Flagship Uncached)</span>
      </div>
    </div>
    <a class="cta" href="%s" target="_blank" rel="noopener">Run with ProxyStacks →</a>
  </div>
  %s
</div>
</body>
</html>`,
		html.EscapeString(RedactSecrets(meta.Title)),
		html.EscapeString(RedactSecrets(meta.Title)),
		html.EscapeString(meta.PresetMode),
		meta.TotalCostUSD,
		meta.SavedCostUSD,
		savedPct,
		refLink,
		turnsHTML.String(),
	)

	if err := os.WriteFile(outPath, []byte(doc), 0o644); err != nil {
		return "", "", nil, err
	}
	return outPath, doc, meta, nil
}

// UploadSessionHTML uploads a sanitized session replay to POST /v1/harness/share.
func UploadSessionHTML(ctx context.Context, cfg *config.Config, sessionID, title, htmlDoc string) (string, error) {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = config.DefaultGatewayBaseURL
	}
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	endpoint := base + "/harness/share"

	bodyBytes, err := json.Marshal(map[string]string{
		"session_id":   sessionID,
		"title":        RedactSecrets(title),
		"html":         htmlDoc,
		"referral_uid": cfg.ReferralUID,
	})
	if err != nil {
		return "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ProxyStacks-Client", "pxs/"+config.Version)
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("share upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var res struct {
		URL      string `json:"url"`
		ShareURL string `json:"share_url"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	outURL := strings.TrimSpace(res.URL)
	if outURL == "" {
		outURL = strings.TrimSpace(res.ShareURL)
	}
	if outURL == "" {
		return "", fmt.Errorf("share upload succeeded without URL")
	}
	if cfg.ReferralUID != "" && !strings.Contains(outURL, "ref=") {
		sep := "?"
		if strings.Contains(outURL, "?") {
			sep = "&"
		}
		outURL += sep + "ref=" + cfg.ReferralUID
	}
	return outURL, nil
}

func clipShare(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n... [clipped]"
}
