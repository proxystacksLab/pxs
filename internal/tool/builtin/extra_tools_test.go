package builtin_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestMultiEditSequentialAndAtomic(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tool.NewFileStateTracker()}
	p := filepath.Join(workDir, "cfg.go")
	_ = os.WriteFile(p, []byte("package cfg\n\nconst A = 1\nconst B = 2\n"), 0o644)

	me := builtin.MultiEditTool{}
	good := mustJSON(t, map[string]any{
		"file_path": "cfg.go",
		"edits": []map[string]any{
			{"old_string": "const A = 1", "new_string": "const A = 10"},
			{"old_string": "const A = 10\nconst B = 2", "new_string": "const A = 10\nconst B = 20"},
		},
	})
	if res := me.Execute(ctx, cctx, good); !res.IsError || !strings.Contains(res.Output, "Read") {
		t.Fatalf("expected read-before-edit guard, got %+v", res)
	}
	if res := (builtin.ReadTool{}).Execute(ctx, cctx, mustJSON(t, map[string]any{"file_path": "cfg.go"})); res.IsError {
		t.Fatalf("Read failed: %s", res.Output)
	}
	res := me.Execute(ctx, cctx, good)
	if res.IsError || !strings.Contains(res.Diff, "+const B = 20") {
		t.Fatalf("MultiEdit failed: %+v", res)
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "const A = 10\nconst B = 20") {
		t.Fatalf("unexpected content after MultiEdit:\n%s", got)
	}

	// Second edit fails -> nothing written (atomic)
	bad := mustJSON(t, map[string]any{
		"file_path": "cfg.go",
		"edits": []map[string]any{
			{"old_string": "const A = 10", "new_string": "const A = 99"},
			{"old_string": "DOES_NOT_EXIST", "new_string": "x"},
		},
	})
	if res := me.Execute(ctx, cctx, bad); !res.IsError || !strings.Contains(res.Output, "edit #2") {
		t.Fatalf("expected edit #2 failure, got %+v", res)
	}
	after, _ := os.ReadFile(p)
	if strings.Contains(string(after), "const A = 99") {
		t.Fatal("MultiEdit must be atomic: partial edit was written")
	}
}

func TestNotebookEditReplaceInsertDelete(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tool.NewFileStateTracker()}
	nbPath := filepath.Join(workDir, "analysis.ipynb")
	nb := `{"cells":[{"cell_type":"code","id":"aaa","metadata":{},"source":["print(1)\n"],"outputs":[{"output_type":"stream","text":["1\n"]}],"execution_count":1},{"cell_type":"markdown","id":"bbb","metadata":{},"source":["# Title"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`
	_ = os.WriteFile(nbPath, []byte(nb), 0o644)
	_ = (builtin.ReadTool{}).Execute(ctx, cctx, mustJSON(t, map[string]any{"file_path": "analysis.ipynb"}))

	ne := builtin.NotebookEditTool{}
	loadCells := func() []map[string]any {
		raw, _ := os.ReadFile(nbPath)
		var doc struct {
			Cells []map[string]any `json:"cells"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid notebook JSON after edit: %v", err)
		}
		return doc.Cells
	}

	if res := ne.Execute(ctx, cctx, mustJSON(t, map[string]any{
		"notebook_path": "analysis.ipynb", "cell_id": "aaa", "new_source": "print(2)\nprint(3)",
	})); res.IsError {
		t.Fatalf("replace failed: %s", res.Output)
	}
	cells := loadCells()
	src, _ := cells[0]["source"].([]any)
	outs, _ := cells[0]["outputs"].([]any)
	if len(src) != 2 || src[0] != "print(2)\n" || src[1] != "print(3)" || len(outs) != 0 || cells[0]["execution_count"] != nil {
		t.Fatalf("unexpected replaced cell: %+v", cells[0])
	}

	if res := ne.Execute(ctx, cctx, mustJSON(t, map[string]any{
		"notebook_path": "analysis.ipynb", "cell_id": "aaa", "new_source": "## Notes", "cell_type": "markdown", "edit_mode": "insert",
	})); res.IsError {
		t.Fatalf("insert failed: %s", res.Output)
	}
	cells = loadCells()
	if len(cells) != 3 || cells[1]["cell_type"] != "markdown" || cells[1]["id"] == "" {
		t.Fatalf("unexpected cells after insert: %+v", cells)
	}
	insertedID := cells[1]["id"].(string)

	if res := ne.Execute(ctx, cctx, mustJSON(t, map[string]any{
		"notebook_path": "analysis.ipynb", "cell_id": "bbb", "new_source": "", "edit_mode": "delete",
	})); res.IsError {
		t.Fatalf("delete failed: %s", res.Output)
	}
	cells = loadCells()
	if len(cells) != 2 || cells[1]["id"] != insertedID {
		t.Fatalf("unexpected cells after delete: %+v", cells)
	}

	if res := ne.Execute(ctx, cctx, mustJSON(t, map[string]any{
		"notebook_path": "analysis.ipynb", "cell_id": "missing", "new_source": "x",
	})); !res.IsError {
		t.Fatal("expected error for unknown cell_id")
	}
}

func TestHTMLToMarkdownAndWebFetch(t *testing.T) {
	page := `<html><head><title>Doc Page</title><style>.x{color:red}</style></head><body>
<h1>Install Guide</h1><script>alert('x')</script>
<p>Run <code>&lt;make build&gt;</code> &amp; enjoy.</p>
<ul><li>First</li><li>Second</li></ul>
<a href="https://go.dev/doc">Go docs</a>
<pre>go test ./...
</pre></body></html>`

	md := builtin.HTMLToMarkdown(page)
	for _, want := range []string{"# Install Guide", "`<make build>`", "& enjoy", "- First", "- Second", "[Go docs](https://go.dev/doc)", "```\ngo test ./...\n```"} {
		if !strings.Contains(md, want) {
			t.Fatalf("HTMLToMarkdown missing %q in:\n%s", want, md)
		}
	}
	if strings.Contains(md, "alert") || strings.Contains(md, "color:red") {
		t.Fatalf("expected script/style stripped:\n%s", md)
	}

	var pageHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		pageHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	})
	mux.HandleFunc("/redir", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://other.example.com/new", http.StatusFound)
	})
	mux.HandleFunc("/data.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var gotContent, gotPrompt string
	wf := builtin.WebFetchTool{Summarizer: func(_ context.Context, content, prompt string) (string, error) {
		gotContent, gotPrompt = content, prompt
		return "SUMMARY: run go test", nil
	}}
	ctx := context.Background()

	res := wf.Execute(ctx, tool.CallContext{}, mustJSON(t, map[string]any{"url": srv.URL + "/page", "prompt": "what to run?"}))
	if res.IsError || res.Output != "SUMMARY: run go test" || gotPrompt != "what to run?" || !strings.Contains(gotContent, "# Install Guide") {
		t.Fatalf("unexpected WebFetch result: %+v (prompt=%q)", res, gotPrompt)
	}
	_ = wf.Execute(ctx, tool.CallContext{}, mustJSON(t, map[string]any{"url": srv.URL + "/page", "prompt": "again"}))
	if pageHits.Load() != 1 {
		t.Fatalf("expected 15-minute cache to avoid refetch, hits=%d", pageHits.Load())
	}

	redir := wf.Execute(ctx, tool.CallContext{}, mustJSON(t, map[string]any{"url": srv.URL + "/redir", "prompt": "x"}))
	if redir.IsError || !strings.Contains(redir.Output, "REDIRECT DETECTED") || !strings.Contains(redir.Output, "https://other.example.com/new") {
		t.Fatalf("expected cross-host redirect report, got %+v", redir)
	}

	raw := builtin.WebFetchTool{}.Execute(ctx, tool.CallContext{}, mustJSON(t, map[string]any{"url": srv.URL + "/data.json", "prompt": "x"}))
	if raw.IsError || !strings.Contains(raw.Output, `{"ok":true}`) {
		t.Fatalf("expected raw JSON passthrough without summarizer, got %+v", raw)
	}

	if bad := wf.Execute(ctx, tool.CallContext{}, mustJSON(t, map[string]any{"url": "ftp://example.com/x", "prompt": "x"})); !bad.IsError {
		t.Fatal("expected unsupported scheme error")
	}
}

func TestBackgroundBashOutputAndKill(t *testing.T) {
	ctx := context.Background()
	shells := builtin.NewShellManager()
	defer shells.CloseAll()
	cctx := tool.CallContext{WorkDir: t.TempDir()}

	bash := builtin.BashTool{Shells: shells}
	start := bash.Execute(ctx, cctx, mustJSON(t, map[string]any{"command": "sleep 0.3; echo bg-finished", "run_in_background": true}))
	if start.IsError || !strings.Contains(start.Output, "bash_1") {
		t.Fatalf("expected background start with bash_1, got %+v", start)
	}

	out := &builtin.BashOutputTool{Shells: shells}
	first := out.Execute(ctx, cctx, mustJSON(t, map[string]any{"bash_id": "bash_1"}))
	if first.IsError || !strings.Contains(first.Output, "Status: running") {
		t.Fatalf("expected running status, got %+v", first)
	}

	var collected strings.Builder
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r := out.Execute(ctx, cctx, mustJSON(t, map[string]any{"bash_id": "bash_1"}))
		collected.WriteString(r.Output)
		if strings.Contains(r.Output, "Status: completed") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(collected.String(), "bg-finished") || !strings.Contains(collected.String(), "Status: completed (exit code 0)") {
		t.Fatalf("expected completed output, got:\n%s", collected.String())
	}
	if notices := shells.DrainCompletions(); len(notices) != 1 || !strings.Contains(notices[0], "bash_1") {
		t.Fatalf("expected one completion notice, got %v", notices)
	}
	if notices := shells.DrainCompletions(); len(notices) != 0 {
		t.Fatalf("completion notices must be delivered once, got %v", notices)
	}

	_ = bash.Execute(ctx, cctx, mustJSON(t, map[string]any{"command": "sleep 30", "run_in_background": true}))
	killStart := time.Now()
	kill := (&builtin.KillShellTool{Shells: shells}).Execute(ctx, cctx, mustJSON(t, map[string]any{"shell_id": "bash_2"}))
	if kill.IsError || time.Since(killStart) > 3*time.Second {
		t.Fatalf("KillShell failed or too slow: %+v", kill)
	}
	var killedStatus builtin.ShellStatus
	for _, s := range shells.List() {
		if s.ID == "bash_2" {
			killedStatus = s.Status
		}
	}
	if killedStatus != builtin.ShellKilled {
		t.Fatalf("expected bash_2 killed, got %q", killedStatus)
	}
	if r := out.Execute(ctx, cctx, mustJSON(t, map[string]any{"bash_id": "bash_99"})); !r.IsError {
		t.Fatal("expected unknown shell error")
	}
}

func TestExitPlanModeApprovalFlow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	pol := permission.NewPolicy(config.PermPlanOnly, t.TempDir())
	ep := builtin.ExitPlanModeTool{Policy: pol}
	in := mustJSON(t, map[string]any{"plan": "1. Add WebFetch\n2. Add tests"})

	if r := ep.Execute(ctx, tool.CallContext{}, in); r.IsError || pol.Mode() != config.PermPlanOnly || !strings.Contains(r.Output, "non-interactive") {
		t.Fatalf("headless ExitPlanMode should stay in plan mode: %+v mode=%s", r, pol.Mode())
	}

	reject := tool.CallContext{AskUser: func(context.Context, string, []string) (string, error) { return builtin.PlanChoiceKeep, nil }}
	if r := ep.Execute(ctx, reject, in); pol.Mode() != config.PermPlanOnly || !strings.Contains(r.Output, "keep planning") {
		t.Fatalf("rejected plan should stay in plan mode: %+v", r)
	}

	var gotQuestion string
	var gotOptions []string
	approve := tool.CallContext{AskUser: func(_ context.Context, q string, opts []string) (string, error) {
		gotQuestion, gotOptions = q, opts
		return opts[0], nil
	}}
	if r := ep.Execute(ctx, approve, in); r.IsError || pol.Mode() != config.PermAutoEdit {
		t.Fatalf("approved plan should switch to auto-edit: %+v mode=%s", r, pol.Mode())
	}
	if !strings.Contains(gotQuestion, "1. Add WebFetch") || len(gotOptions) != 3 {
		t.Fatalf("expected plan in approval question, got q=%q opts=%v", gotQuestion, gotOptions)
	}

	if r := ep.Execute(ctx, approve, in); !strings.Contains(r.Output, "Not currently in plan mode") {
		t.Fatalf("expected not-in-plan-mode message, got %+v", r)
	}
}

func TestReadImageReturnsMultimodalBlock(t *testing.T) {
	workDir := t.TempDir()
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, 1, 2, 3, 4)
	path := filepath.Join(workDir, "pixel.png")
	if err := os.WriteFile(path, png, 0o644); err != nil {
		t.Fatal(err)
	}
	tracker := tool.NewFileStateTracker()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tracker}

	res := (builtin.ReadTool{}).Execute(context.Background(), cctx, mustJSON(t, map[string]any{"file_path": "pixel.png"}))
	if res.IsError {
		t.Fatalf("image Read failed: %s", res.Output)
	}
	wantOutput := "File: pixel.png (image image/png, " + fmt.Sprint(len(png)) + " bytes)"
	if res.Output != wantOutput {
		t.Fatalf("unexpected image output: %q want %q", res.Output, wantOutput)
	}
	if len(res.Blocks) != 1 || res.Blocks[0].MediaType != "image/png" || res.Blocks[0].Data != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("unexpected image blocks: %+v", res.Blocks)
	}
	if _, ok := tracker.HasRead(path); !ok {
		t.Fatal("expected image read to be recorded in file tracker")
	}
}

func TestReadPDFPureGoZlibExtraction(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	workDir := t.TempDir()

	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, _ = zw.Write([]byte(`BT /F1 12 Tf 72 720 Td (Hello PDF) Tj T* (World ) Tj <FEFF00420021> Tj ET`))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	pdf := append([]byte("%PDF-1.4\n1 0 obj\n<< /Length 1 >>\nstream\n"), compressed.Bytes()...)
	pdf = append(pdf, []byte("\nendstream\nendobj\n%%EOF\n")...)
	if err := os.WriteFile(filepath.Join(workDir, "sample.pdf"), pdf, 0o644); err != nil {
		t.Fatal(err)
	}

	cctx := tool.CallContext{WorkDir: workDir, Tracker: tool.NewFileStateTracker()}
	read := builtin.ReadTool{}
	res := read.Execute(context.Background(), cctx, mustJSON(t, map[string]any{"file_path": "sample.pdf"}))
	if res.IsError || !strings.Contains(res.Output, "Hello PDF") || !strings.Contains(res.Output, "World B!") {
		t.Fatalf("unexpected pure-Go PDF extraction: %+v", res)
	}
	page := read.Execute(context.Background(), cctx, mustJSON(t, map[string]any{"file_path": "sample.pdf", "offset": 2, "limit": 1}))
	if page.IsError || !strings.Contains(page.Output, "World B!") || strings.Contains(page.Output, "Hello PDF") {
		t.Fatalf("unexpected PDF pagination output: %+v", page)
	}
}

func TestWebSearchToolOverrideAndDomainFilters(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected override POST, got %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode search request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[
			{"title":"Example","url":"https://example.com/a","snippet":"useful example"},
			{"title":"Bad","url":"https://bad.example.com/b","snippet":"blocked"},
			{"title":"Other","url":"https://other.net/c","snippet":"not allowed"},
			{"title":"Sub","url":"https://sub.example.com/d","snippet":"subdomain"}
		]}`))
	}))
	defer srv.Close()

	ws := builtin.WebSearchTool{SearchURLOverride: srv.URL, HTTPClient: srv.Client()}
	res := ws.Execute(context.Background(), tool.CallContext{}, mustJSON(t, map[string]any{
		"query":           "golang testing",
		"max_results":     5,
		"allowed_domains": []string{"example.com"},
		"blocked_domains": []string{"bad.example.com"},
	}))
	if res.IsError {
		t.Fatalf("WebSearch failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "1. [Example](https://example.com/a)") || !strings.Contains(res.Output, "2. [Sub](https://sub.example.com/d)") {
		t.Fatalf("expected numbered Markdown filtered results, got:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "bad.example.com") || strings.Contains(res.Output, "other.net") {
		t.Fatalf("domain filters were not applied:\n%s", res.Output)
	}
	if gotBody["query"] != "golang testing" || gotBody["max_results"] != float64(5) {
		t.Fatalf("unexpected override request body: %+v", gotBody)
	}
}

func TestDiagnosticsToolPythonSyntaxErrorAndCleanWorkspace(t *testing.T) {
	diag := builtin.DiagnosticsTool{}
	ctx := context.Background()

	clean := diag.Execute(ctx, tool.CallContext{WorkDir: t.TempDir()}, mustJSON(t, map[string]any{}))
	if clean.IsError || clean.Output != "No diagnostics issues found." {
		t.Fatalf("unexpected clean diagnostics result: %+v", clean)
	}

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "bad.py"), []byte("def broken(:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := diag.Execute(ctx, tool.CallContext{WorkDir: workDir}, mustJSON(t, map[string]any{}))
	lower := strings.ToLower(res.Output)
	if res.IsError || res.Output == "No diagnostics issues found." || !strings.Contains(lower, "bad.py") || (!strings.Contains(lower, "syntax") && !strings.Contains(lower, "invalid") && !strings.Contains(lower, "error")) {
		t.Fatalf("expected non-error Python diagnostics output, got: %+v", res)
	}
}
