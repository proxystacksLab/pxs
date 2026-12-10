package compact_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/compact"
	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/store"
)

func TestFormatCompactSummaryStripsAnalysisAndExtractsSummary(t *testing.T) {
	raw := "<analysis>\n1. Checked prompts.go and subagent.go\n2. User banned external dispatch\n</analysis>\n\n<summary>\n## Primary Goal & User Intent\nOptimize kernel prompts while preserving KV cache.\n\n## Current State & Immediate Next Steps\nRun unit tests.\n</summary>"
	got := compact.FormatCompactSummary(raw)
	if strings.Contains(got, "<analysis>") || strings.Contains(got, "Checked prompts.go") {
		t.Fatalf("expected <analysis> scratchpad to be stripped, got:\n%s", got)
	}
	if strings.Contains(got, "<summary>") || !strings.Contains(got, "## Primary Goal & User Intent") {
		t.Fatalf("expected inner <summary> content cleanly unwrapped, got:\n%s", got)
	}

	// Plain fallback without XML tags must remain untouched
	plain := "## Primary Goal\nContinue work"
	if compact.FormatCompactSummary(plain) != plain {
		t.Fatalf("expected plain summary fallback preserved, got %q", compact.FormatCompactSummary(plain))
	}
}

func TestEstimateTokensASCIIAndCJK(t *testing.T) {
	ascii := []ir.Message{ir.NewUserText("1", strings.Repeat("abcd", 20))}
	cjk := []ir.Message{ir.NewUserText("2", strings.Repeat("中文", 20))}

	asciiToks := compact.EstimateTokens(ascii)
	cjkToks := compact.EstimateTokens(cjk)
	if asciiToks < 20 || asciiToks > 40 {
		t.Fatalf("unexpected ASCII token estimate: %d", asciiToks)
	}
	if cjkToks <= asciiToks {
		t.Fatalf("expected CJK token estimate (%d) > ASCII (%d)", cjkToks, asciiToks)
	}
}

func TestSliceActiveMessagesRespectsCompactBoundary(t *testing.T) {
	entries := []store.Entry{
		{ID: "e1", Kind: ir.EntryMessage, Message: ptrMsg(ir.NewUserText("m1", "old message"))},
		{ID: "e2", Kind: ir.EntryCompactBoundary, Summary: "## Primary Goal\nRefactor CLI"},
		{ID: "e3", Kind: ir.EntryMessage, Message: ptrMsg(ir.NewUserText("m2", "recent message"))},
	}

	msgs := compact.SliceActiveMessages(entries)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (summary + recent), got %d", len(msgs))
	}
	if !msgs[0].IsMeta || !strings.Contains(msgs[0].PlainText(), "Refactor CLI") {
		t.Fatalf("expected compact summary first, got %+v", msgs[0])
	}
	if msgs[1].PlainText() != "recent message" {
		t.Fatalf("expected post-boundary message second, got %q", msgs[1].PlainText())
	}
}

func TestApplyResultBudgetOffloadsLargeToolOutputToBlob(t *testing.T) {
	dataDir := t.TempDir()
	dag, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	p := compact.NewPipeline(dag, nil)

	lines := make([]string, 1500)
	for i := range lines {
		lines[i] = fmt.Sprintf("log-line-%04d: verbose compilation artifact line padding text here", i+1)
	}
	big := strings.Join(lines, "\n")
	if len(big) <= compact.MaxSingleToolResultBytes {
		t.Fatalf("test fixture too small: %d bytes", len(big))
	}

	in := []ir.Message{{
		ID:      "u1",
		Role:    ir.RoleUser,
		Content: []ir.ContentBlock{ir.ToolResult("tu_big", big, false)},
	}}
	out := p.ApplyResultBudget(in)
	preview := out[0].Content[0].ResultText()
	if len(preview) >= compact.MaxSingleToolResultBytes {
		t.Fatalf("expected offloaded preview < %d bytes, got %d", compact.MaxSingleToolResultBytes, len(preview))
	}
	if !strings.Contains(preview, "log-line-0001") || !strings.Contains(preview, "log-line-1500") {
		t.Fatalf("expected head+tail 20 lines preserved, got:\n%s", preview)
	}
	if !strings.Contains(preview, "blobs"+string(filepath.Separator)) {
		t.Fatalf("expected blob file path reference in preview, got:\n%s", preview)
	}
	// Verify blob file was written cleanly
	blobStart := strings.Index(preview, dataDir)
	if blobStart < 0 {
		t.Fatalf("could not locate dataDir %q in %q", dataDir, preview)
	}
	blobEnd := strings.Index(preview[blobStart:], ".txt")
	if blobEnd < 0 {
		t.Fatalf("could not locate .txt extension in %q", preview[blobStart:])
	}
	blobPath := preview[blobStart : blobStart+blobEnd+4]
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("expected blob on disk at %s: %v", blobPath, err)
	}
}

func TestMicroCompactPreservesRecentAndToolUsePairing(t *testing.T) {
	var msgs []ir.Message
	longBody := strings.Repeat("verbose output payload ", 40) // >600 bytes
	for i := 0; i < compact.KeepRecentToolMessages+3; i++ {
		id := fmt.Sprintf("tu_%d", i)
		msgs = append(msgs, ir.Message{
			ID:      fmt.Sprintf("a_%d", i),
			Role:    ir.RoleAssistant,
			Content: []ir.ContentBlock{ir.ToolUse(id, "Read", []byte(`{"file_path":"a.go"}`))},
		})
		isErr := i == 0 // oldest error output should also be preserved
		msgs = append(msgs, ir.Message{
			ID:      fmt.Sprintf("u_%d", i),
			Role:    ir.RoleUser,
			Content: []ir.ContentBlock{ir.ToolResult(id, longBody, isErr)},
		})
	}

	out := compact.MicroCompact(msgs)
	// i==0 is error -> kept intact
	if out[1].Content[0].ResultText() != longBody {
		t.Fatal("expected error tool_result to be preserved even when stale")
	}
	// i==1 (index 3) and i==2 (index 5) are stale non-error >600B -> cleared while keeping ToolUseID paired
	for _, idx := range []int{3, 5} {
		b := out[idx].Content[0]
		if !strings.Contains(b.ResultText(), "cleared by microcompact") {
			t.Fatalf("expected msg[%d] to be microcompacted, got %q", idx, b.ResultText())
		}
		if b.ToolUseID == "" {
			t.Fatalf("expected ToolUseID preserved on msg[%d]", idx)
		}
	}
	// Most recent 6 tool messages must remain intact
	if out[len(out)-1].Content[0].ResultText() != longBody {
		t.Fatal("expected recent tool_result payloads preserved")
	}
}

func TestCompactIfNeededSafeSplitAndCircuitBreaker(t *testing.T) {
	var failMode atomic.Bool
	var apiHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		if failMode.Load() {
			http.Error(w, `{"error":"internal failure"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmp1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"delta\":{\"content\":\"## Primary Goal\\nContinue work\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"cmp1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	dag, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"

	router := provider.NewRouter(cfg)
	router.SetRetryBaseDelay(1 * time.Millisecond)

	sess, err := dag.CreateSession("/w", "Compact Test", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}

	// Build a branch where recent tail ends on a tool_use -> tool_result pair right around split boundary
	bigText := strings.Repeat("padding text token ", 400)
	addMsg := func(m ir.Message) {
		if _, err := dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &m}); err != nil {
			t.Fatal(err)
		}
	}
	addMsg(ir.NewUserText("u1", "step 1 "+bigText))
	addMsg(ir.Message{ID: "a1", Role: ir.RoleAssistant, Content: []ir.ContentBlock{ir.TextBlock("ack 1")}})
	addMsg(ir.NewUserText("u2", "step 2 "+bigText))
	addMsg(ir.Message{ID: "a2", Role: ir.RoleAssistant, Content: []ir.ContentBlock{ir.TextBlock("ack 2")}})
	addMsg(ir.NewUserText("u3", "step 3"))
	addMsg(ir.Message{ID: "a3", Role: ir.RoleAssistant, Content: []ir.ContentBlock{ir.ToolUse("tu_last", "Read", []byte(`{}`))}})
	addMsg(ir.Message{ID: "u4", Role: ir.RoleUser, Content: []ir.ContentBlock{ir.ToolResult("tu_last", "contents", false)}})

	entries, _ := dag.LoadBranch(sess.ID, "")
	msgs := compact.SliceActiveMessages(entries)

	p := compact.NewPipeline(dag, router)
	compacted, did, err := p.CompactIfNeeded(context.Background(), sess.ID, entries, msgs, 1000, false, nil)
	if err != nil || !did {
		t.Fatalf("expected auto compaction to run, did=%v err=%v", did, err)
	}
	// Verify kept tail never orphans a ToolResult without its preceding ToolUse
	for i, m := range compacted {
		for _, b := range m.Content {
			if b.Type == ir.BlockToolResult {
				if i == 0 || compacted[i-1].Role != ir.RoleAssistant || len(compacted[i-1].ToolUseBlocks()) == 0 {
					t.Fatalf("orphaned ToolResult at compacted[%d]: %+v", i, compacted)
				}
			}
		}
	}

	// Verify 3-failure circuit breaker skips the 4th unforced call
	failMode.Store(true)
	apiHits.Store(0)
	p2 := compact.NewPipeline(dag, router)
	for i := 0; i < compact.MaxConsecutiveFailures; i++ {
		_, _, _ = p2.CompactIfNeeded(context.Background(), sess.ID, entries, msgs, 1000, false, nil)
	}
	if apiHits.Load() != compact.MaxConsecutiveFailures {
		t.Fatalf("expected %d API hits before circuit breaker trips, got %d", compact.MaxConsecutiveFailures, apiHits.Load())
	}
	_, did4, err4 := p2.CompactIfNeeded(context.Background(), sess.ID, entries, msgs, 1000, false, nil)
	if did4 || err4 != nil {
		t.Fatalf("expected 4th unforced compact to short-circuit silently, did=%v err=%v", did4, err4)
	}
	if apiHits.Load() != compact.MaxConsecutiveFailures {
		t.Fatalf("circuit breaker should have prevented 4th HTTP request, hits=%d", apiHits.Load())
	}
}

func ptrMsg(m ir.Message) *ir.Message { return &m }

func TestCompactOnBeforeCompactHookTrigger(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"delta\":{\"content\":\"## Primary Goal\\nkeep going\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	dag, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Default(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	router := provider.NewRouter(cfg)

	sess, _ := dag.CreateSession("/w", "hook", "hybrid", "")
	for i := 0; i < 5; i++ {
		var m ir.Message
		if i%2 == 0 {
			m = ir.NewUserText(fmt.Sprintf("u%d", i), "user turn")
		} else {
			m = ir.Message{ID: fmt.Sprintf("a%d", i), Role: ir.RoleAssistant, Content: []ir.ContentBlock{ir.TextBlock("assistant turn")}}
		}
		_, _ = dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &m})
	}
	entries, _ := dag.LoadBranch(sess.ID, "")
	msgs := compact.SliceActiveMessages(entries)

	p := compact.NewPipeline(dag, router)
	var got []string
	p.OnBeforeCompact = func(_ context.Context, sid, trigger string) { got = append(got, sid+":"+trigger) }
	if _, did, err := p.CompactIfNeeded(context.Background(), sess.ID, entries, msgs, 0, true, nil); err != nil || !did {
		t.Fatalf("expected forced compaction, did=%v err=%v", did, err)
	}
	if len(got) != 1 || got[0] != sess.ID+":manual" {
		t.Fatalf("expected one manual PreCompact trigger, got %v", got)
	}
}
