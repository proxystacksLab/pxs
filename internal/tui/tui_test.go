package tui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/pkg/shell"
)

func TestANSIWidthTruncateWrapAndPadBetween(t *testing.T) {
	styled := ColCoral + "hello 世界" + ColReset
	if got := StripANSI(styled); got != "hello 世界" {
		t.Fatalf("StripANSI got %q", got)
	}
	if w := VisibleWidth(styled); w != 10 {
		t.Fatalf("expected visible width 10, got %d", w)
	}
	if got := ExpandTabs("a\tb", 4); got != "a   b" {
		t.Fatalf("ExpandTabs got %q", got)
	}
	if w := VisibleWidth("╭─ ⏺ ⎿ ❯ ✻ ─╮"); w != 13 {
		t.Fatalf("expected glyph width 13, got %d", w)
	}
	trunc := TruncateANSI(styled, 8, "…")
	if VisibleWidth(trunc) > 8 {
		t.Fatalf("TruncateANSI exceeded 8 cols: %d (%q)", VisibleWidth(trunc), trunc)
	}
	if !strings.Contains(trunc, ColReset) {
		t.Fatalf("expected ColReset in truncated ANSI string %q", trunc)
	}
	wrapped := WrapANSI(ColGreen+"alpha beta gamma delta"+ColReset, 10)
	if len(wrapped) < 2 {
		t.Fatalf("expected >=2 wrapped lines, got %v", wrapped)
	}
	for _, wl := range wrapped {
		if VisibleWidth(wl) > 10 {
			t.Fatalf("wrapped line exceeded width 10: %d (%q)", VisibleWidth(wl), wl)
		}
	}
	bar := PadBetween(ColGreen+"left"+ColReset, ColAmber+"right"+ColReset, 20)
	if VisibleWidth(bar) != 20 {
		t.Fatalf("expected PadBetween width 20, got %d (%q)", VisibleWidth(bar), bar)
	}
	glimmer := RenderGlimmerText("Thinking…", 2, ColCoral, ColCoralShimmer)
	if StripANSI(glimmer) != "Thinking…" {
		t.Fatalf("RenderGlimmerText altered text: %q", StripANSI(glimmer))
	}
}

func TestInputParserSequencesPasteAndEscTimeout(t *testing.T) {
	var p InputParser
	t0 := time.Now()

	evs := p.Feed([]byte("\x1b[Z\x1b[A\x1b[B你"), t0)
	if len(evs) != 4 || evs[0].Kind != KeyShiftTab || evs[1].Kind != KeyUp || evs[2].Kind != KeyDown || evs[3].Rune != '你' {
		t.Fatalf("unexpected key events: %+v", evs)
	}

	evs = p.Feed([]byte("\x1b[200~line1\r\nline2"), t0)
	if len(evs) != 0 {
		t.Fatalf("expected paste to buffer until end marker, got %+v", evs)
	}
	evs = p.Feed([]byte("\x1b[201~"), t0)
	if len(evs) != 1 || evs[0].Kind != KeyPaste || evs[0].Text != "line1\nline2" {
		t.Fatalf("unexpected paste event: %+v", evs)
	}

	evs = p.Feed([]byte{0x1b}, t0)
	if len(evs) != 0 || !p.PendingEscTimeout() {
		t.Fatalf("expected pending esc timeout, got evs=%+v", evs)
	}
	if fl := p.FlushTimeout(t0.Add(5 * time.Millisecond)); len(fl) != 0 {
		t.Fatalf("flushed too early: %+v", fl)
	}
	if fl := p.FlushTimeout(t0.Add(30 * time.Millisecond)); len(fl) != 1 || fl[0].Kind != KeyEscape {
		t.Fatalf("expected KeyEscape on timeout, got %+v", fl)
	}

	evs = p.Feed([]byte("\x1b\r\x1b[13;2u\x1a"), t0)
	if len(evs) != 3 || evs[0].Kind != KeyNewline || evs[1].Kind != KeyNewline || evs[2].Kind != KeyCtrlZ {
		t.Fatalf("expected two KeyNewline + KeyCtrlZ events, got %+v", evs)
	}
}

func TestEditorMultiLineBackslashHistoryAndCompletions(t *testing.T) {
	ed := NewEditor([]string{"first prompt", "second prompt"})

	ed.InsertText("line1\\")
	if !ed.TrailingBackslashNewline() {
		t.Fatal("expected TrailingBackslashNewline to trigger")
	}
	ed.InsertText("line2")
	if ed.Text() != "line1\nline2" {
		t.Fatalf("expected multiline text, got %q", ed.Text())
	}

	ed.MoveUp()
	if r, _ := ed.Cursor(); r != 0 {
		t.Fatalf("expected cursor row 0, got %d", r)
	}
	ed.Clear()

	ed.MoveUp()
	if ed.Text() != "second prompt" {
		t.Fatalf("expected second prompt from history, got %q", ed.Text())
	}
	ed.MoveUp()
	if ed.Text() != "first prompt" {
		t.Fatalf("expected first prompt from history, got %q", ed.Text())
	}
	ed.MoveDown()
	ed.MoveDown()
	if ed.Text() != "" {
		t.Fatalf("expected empty draft restored, got %q", ed.Text())
	}

	ed.SetText("/com")
	if q, ok := ed.SlashQuery(); !ok || q != "com" {
		t.Fatalf("expected slash query 'com', got %q (%v)", q, ok)
	}

	ed.SetText("check @internal/conf")
	q, start, ok := ed.AtMentionQuery()
	if !ok || q != "internal/conf" || start != 6 {
		t.Fatalf("unexpected @mention query: q=%q start=%d ok=%v", q, start, ok)
	}
	ed.ReplaceAtMention(start, "internal/config/config.go")
	if ed.Text() != "check @internal/config/config.go " {
		t.Fatalf("unexpected text after ReplaceAtMention: %q", ed.Text())
	}
}

func TestCtrlGRVKeysHistoryExternalEditorAndClipboardHelpers(t *testing.T) {
	var p InputParser
	evs := p.Feed([]byte{7, 18, 22}, time.Now())
	if len(evs) != 3 || evs[0].Kind != KeyCtrlG || evs[1].Kind != KeyCtrlR || evs[2].Kind != KeyCtrlV {
		t.Fatalf("expected Ctrl+G/Ctrl+R/Ctrl+V key events, got %+v", evs)
	}

	ed := NewEditor([]string{"first prompt", "second prompt"})
	history := ed.History()
	history[0] = "mutated"
	if ed.History()[0] != "first prompt" {
		t.Fatal("Editor.History must return a defensive copy")
	}
	items := historyPopupItems(ed.History())
	if len(items) != 2 || items[0].Value != "second prompt" || items[1].Value != "first prompt" {
		t.Fatalf("history picker should be newest-first: %+v", items)
	}

	if runtime.GOOS != "windows" {
		script := filepath.Join(t.TempDir(), "editor.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'edited buffer\\nline2' > \"$1\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("VISUAL", "")
		t.Setenv("EDITOR", script)
		edited, err := editTextInExternalEditor("draft")
		if err != nil {
			t.Fatalf("external editor helper failed: %v", err)
		}
		if edited != "edited buffer\nline2" {
			t.Fatalf("unexpected edited buffer %q", edited)
		}
	}

	dest := filepath.Join(t.TempDir(), "clipboard", "paste-test.png")
	if writeClipboardImageFile(dest, nil) {
		t.Fatal("empty clipboard PNG should not be accepted")
	}
	png := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	if !writeClipboardImageFile(dest, png) || !fileNonEmpty(dest) {
		t.Fatalf("expected non-empty clipboard PNG at %s", dest)
	}
	raw, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(raw, png) {
		t.Fatalf("clipboard image round-trip mismatch: err=%v bytes=%v", err, raw)
	}
	if got := clipboardImageDestination(filepath.Join(t.TempDir(), "data")); !strings.Contains(got, string(filepath.Separator)+"clipboard"+string(filepath.Separator)+"paste-") || !strings.HasSuffix(got, ".png") {
		t.Fatalf("unexpected clipboard destination %q", got)
	}
	if got := appleScriptQuote(`a"b\c`); got != `"a\"b\\c"` {
		t.Fatalf("unexpected AppleScript quoting %q", got)
	}
}

func TestNewSlashCommandFilteringAndParsingHelpers(t *testing.T) {
	for query, want := range map[string]string{
		"eff":  "/effort",
		"sand": "/sandbox",
		"rew":  "/rewind",
		"cont": "/context",
		"doc":  "/doctor",
		"rev":  "/review",
	} {
		items := FilterSlashCommands(query)
		if len(items) == 0 || items[0].Value != want {
			t.Fatalf("FilterSlashCommands(%q) first item = %+v, want %s", query, items, want)
		}
	}

	if slot, id, ok := parseModelSlotArgs([]string{"fast", "fast-model"}); !ok || slot != "fast" || id != "fast-model" {
		t.Fatalf("unexpected fast slot parse: %q %q %v", slot, id, ok)
	}
	if slot, id, ok := parseModelSlotArgs([]string{"model-with-slash"}); !ok || slot != "main" || id != "model-with-slash" {
		t.Fatalf("unexpected bare model parse: %q %q %v", slot, id, ok)
	}
	if _, _, ok := parseModelSlotArgs([]string{"plan"}); ok {
		t.Fatal("slot without model ID should be invalid")
	}
	if enabled, valid := sandboxSetting(false, ""); !valid || !enabled {
		t.Fatalf("empty /sandbox should toggle off->on, got %t/%t", enabled, valid)
	}
	if enabled, valid := sandboxSetting(true, "off"); !valid || enabled {
		t.Fatalf("/sandbox off should disable, got %t/%t", enabled, valid)
	}
	if _, valid := sandboxSetting(true, "sometimes"); valid {
		t.Fatal("invalid /sandbox value should be rejected")
	}

	checkpoints := []engine.TurnCheckpointInfo{
		{Index: 1, GitTreeHash: "111111111111", Prompt: "older"},
		{Index: 2, GitTreeHash: "222222222222", Prompt: "newer"},
	}
	cpItems := checkpointPopupItems(checkpoints)
	if len(cpItems) != 2 || cpItems[0].Value != "2" || cpItems[1].Value != "1" || cpItems[0].Description != "newer" {
		t.Fatalf("checkpoint picker should be newest-first: %+v", cpItems)
	}
	ctxLines := contextBreakdownLines(engine.ContextStats{
		SystemTokens: 100, ProjectTokens: 200, ToolsTokens: 300, MessageTokens: 400,
		UsedTokens: 1000, WindowTokens: 2000, Percent: 50,
	}, false)
	ctxJoined := strings.Join(ctxLines, "\n")
	if !strings.Contains(ctxJoined, "50%") || !strings.Contains(ctxJoined, "Tool schemas    : 300") || !strings.Contains(ctxJoined, "Messages        : 400") {
		t.Fatalf("unexpected context breakdown output:\n%s", ctxJoined)
	}

	server, prompt, args, ok := splitMCPPromptInvocation(`/mcp__github__create_issue title="Bug report" body=details`)
	if !ok || server != "github" || prompt != "create_issue" || args != `title="Bug report" body=details` {
		t.Fatalf("unexpected MCP invocation parse: %q %q %q %v", server, prompt, args, ok)
	}
	if summary := remoteResourceSummary(mcp.RemoteResource{Server: "fs", Name: "read", URI: "file:///tmp/a", Description: "Read a file"}); summary != "fs:read (file:///tmp/a) — Read a file" {
		t.Fatalf("unexpected remote MCP resource summary %q", summary)
	}
	if summary := remotePromptSummary(mcp.RemotePrompt{Server: "github", Name: "create_issue", Description: "Create an issue"}); summary != "github:create_issue — Create an issue" {
		t.Fatalf("unexpected remote MCP prompt summary %q", summary)
	}
	if _, _, _, ok := splitMCPPromptInvocation("/mcp"); ok {
		t.Fatal("plain /mcp must not be treated as a prompt invocation")
	}

	shellBin, shellArgsFor, _ := shell.Resolve()
	if code := commandExitCode(exec.Command(shellBin, shellArgsFor("exit 7")...).Run()); code != 7 {
		t.Fatalf("expected exit code 7, got %d", code)
	}
	if code := commandExitCode(nil); code != 0 {
		t.Fatalf("expected success exit code 0, got %d", code)
	}

	promptText := buildReviewPrompt(t.TempDir(), "focus on races")
	for _, want := range []string{"rigorous senior code reviewer", "focus on races", "## git status --short", "## git diff HEAD"} {
		if !strings.Contains(promptText, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, promptText)
		}
	}
}

func TestMarkdownStreamerHangingIndentAndInlineDiff(t *testing.T) {
	md := NewMarkdownStreamer(80)
	if out := md.Feed("\n\n\n"); len(out) != 0 {
		t.Fatalf("expected leading blank lines stripped, got %v", out)
	}
	out := md.Feed("First line\n- item `code`\n```go\nfunc f() {}\n```\npartial")
	out = append(out, md.Flush()...)

	plainLines := make([]string, len(out))
	for i, l := range out {
		plainLines[i] = StripANSI(l)
	}
	if !strings.HasPrefix(plainLines[0], "⏺ First line") {
		t.Fatalf("expected first line to start with '⏺ ', got %q", plainLines[0])
	}
	if !strings.HasPrefix(plainLines[1], "  • item code") {
		t.Fatalf("expected second line 2-space hanging indent, got %q", plainLines[1])
	}
	joined := strings.Join(plainLines, "\n")
	if !strings.Contains(joined, "  ╭─ go") || !strings.Contains(joined, "  partial") {
		t.Fatalf("unexpected markdown hanging layout:\n%s", joined)
	}

	diff := "--- a/math.go\n+++ b/math.go\n@@ -1,3 +1,3 @@\n package demo\n-func Add(a, b int) int { return a - b }\n+func Add(a, b int) int { return a + b }\n"
	lines, add, rem := FormatInlineDiff(diff, 80)
	if add != 1 || rem != 1 {
		t.Fatalf("expected +1/-1, got +%d/-%d", add, rem)
	}
	plain := StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "2 -  func Add") || !strings.Contains(plain, "2 +  func Add") {
		t.Fatalf("unexpected inline diff lines:\n%s", plain)
	}
}

func TestCondensedLogoComposerAndToolSummary(t *testing.T) {
	workDir := t.TempDir()
	dataDir := t.TempDir()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "UI Test"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. CondensedLogo must be borderless (no outer box) with 3-line Pix cyber-fox mascot
	welcome := StripANSI(strings.Join(RenderWelcomeBox(se, 100), "\n"))
	if strings.Contains(welcome, "╭") || !strings.Contains(welcome, "ProxyStacks Code") ||
		!strings.Contains(welcome, "█▄   ▄█") || !strings.Contains(welcome, "▐█▛███▜█▌") || !strings.Contains(welcome, "▜▛▀▀▀▜▛") {
		t.Fatalf("unexpected CondensedLogo welcome:\n%s", welcome)
	}

	// 2. Composer uses full-width horizontal rules (no │ side walls) & hides "default mode"
	ed := NewEditor(nil)
	left, right := RenderStatusTexts(se, true, false, false, "")
	if strings.Contains(StripANSI(left), "default mode") || !strings.Contains(StripANSI(left), "? for shortcuts") {
		t.Fatalf("expected '? for shortcuts' in default idle footer, got %q", StripANSI(left))
	}
	compLines, curRow, curCol := RenderComposer(ed, config.PermDefault, 90, false, 0, false, "", nil, 0, nil, left, right)
	compPlain := StripANSI(strings.Join(compLines, "\n"))
	if strings.Contains(compPlain, "│ ❯") || strings.Contains(compPlain, "╭") {
		t.Fatalf("composer should not have side walls or rounded corners:\n%s", compPlain)
	}
	if curRow != 1 || curCol != 2 {
		t.Fatalf("expected cursor at row=1 col=2, got row=%d col=%d", curRow, curCol)
	}

	// 3. ToolEnd summary strips workspace prefix and counts Read lines
	ev := ir.EngineEvent{
		Type:        ir.EventToolEnd,
		ToolName:    "Read",
		ToolSummary: "Read(" + workDir + "/go.mod)",
		ToolOutput:  "File: go.mod (lines 1-3 of 3)\n     1\tmodule demo\n     2\t\n     3\tgo 1.26\n",
	}
	toolPlain := StripANSI(strings.Join(FormatToolEndCommit(ev, workDir, 90), "\n"))
	if !strings.Contains(toolPlain, "⏺ Read(go.mod)") || !strings.Contains(toolPlain, "⎿  Read 3 lines") {
		t.Fatalf("unexpected ToolEnd output:\n%s", toolPlain)
	}

	// 4. Bypass slash command and Shift+Tab cycle to bypass permissions
	byItems := FilterSlashCommands("by")
	if len(byItems) == 0 || byItems[0].Value != "/bypass" {
		t.Fatalf("expected /bypass in FilterSlashCommands(\"by\"), got %+v", byItems)
	}
	se.Policy.CycleMode()
	se.Policy.CycleMode()
	if got := se.Policy.CycleMode(); got != config.PermYolo {
		t.Fatalf("expected 3rd CycleMode() to reach PermYolo, got %q", got)
	}
	bypassLeft, _ := RenderStatusTexts(se, true, false, false, "")
	if !strings.Contains(StripANSI(bypassLeft), "⏵⏵ bypass permissions on") {
		t.Fatalf("expected bypass status banner, got %q", StripANSI(bypassLeft))
	}
}

func TestInlineRendererCursorUpAndCommit(t *testing.T) {
	var buf bytes.Buffer
	r := NewInlineRenderer(&buf, 80, 24)

	r.Render([]string{"────────", "❯ hi", "────────"}, 1, 4, true)
	out1 := buf.String()
	if !strings.Contains(out1, "\x1b[?2026h") || !strings.Contains(out1, "\x1b[1A") || !strings.Contains(out1, "\x1b[4C") {
		t.Fatalf("expected sync output + 1A + 4C in first render, got %q", out1)
	}

	buf.Reset()
	r.Commit("committed line")
	out2 := buf.String()
	if !strings.Contains(out2, "\r\x1b[1A\x1b[Jcommitted line\x1b[0m\r\n") {
		t.Fatalf("expected exact clear + commit sequence, got %q", out2)
	}
}

func TestCustomSlashCommandsAutocompleteAndExpand(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	cmdDir := filepath.Join(workDir, ".pxs", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "audit.md"), []byte("---\ndescription: Audit recent changes\n---\nPlease audit: $ARGUMENTS"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "CustomCmd"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()

	items := FilterSlashCommandsWithCustom("aud", customSlashCommands(se))
	if len(items) != 1 || items[0].Value != "/audit" || items[0].Description != "Audit recent changes" {
		t.Fatalf("unexpected custom command autocomplete items: %+v", items)
	}

	name, expanded, ok := resolveCustomSlashPrompt(se, "/audit internal/mcp")
	if !ok || name != "/audit" || expanded != "Please audit: internal/mcp" {
		t.Fatalf("unexpected custom command resolution: ok=%v name=%q expanded=%q", ok, name, expanded)
	}
}

func TestNonTTYModelEffortSandboxContextAndRewindCommands(t *testing.T) {
	workDir := t.TempDir()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "SlashState"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()

	if quit := handleNonTTYSlash(se, "/model fast fast-model-x"); quit {
		t.Fatal("/model should not quit")
	}
	if cfg.Slots.Fast != "fast-model-x" {
		t.Fatalf("expected fast slot override, got %q", cfg.Slots.Fast)
	}
	if quit := handleNonTTYSlash(se, "/model plan plan-model-x"); quit {
		t.Fatal("/model plan should not quit")
	}
	if cfg.Slots.Plan != "plan-model-x" {
		t.Fatalf("expected plan slot override, got %q", cfg.Slots.Plan)
	}
	if quit := handleNonTTYSlash(se, "/model main-model-x"); quit {
		t.Fatal("/model bare should not quit")
	}
	if cfg.Slots.Main != "main-model-x" {
		t.Fatalf("expected main slot override, got %q", cfg.Slots.Main)
	}

	_ = handleNonTTYSlash(se, "/effort high")
	if cfg.ReasoningEffort != "high" {
		t.Fatalf("expected high effort, got %q", cfg.ReasoningEffort)
	}
	_ = handleNonTTYSlash(se, "/effort auto")
	if cfg.ReasoningEffort != "" {
		t.Fatalf("auto effort should normalize to provider default empty string, got %q", cfg.ReasoningEffort)
	}

	cfg.Sandbox = false
	_ = handleNonTTYSlash(se, "/sandbox on")
	if !cfg.Sandbox {
		t.Fatal("expected /sandbox on to enable sandbox")
	}
	_ = handleNonTTYSlash(se, "/sandbox off")
	if cfg.Sandbox {
		t.Fatal("expected /sandbox off to disable sandbox")
	}
	if quit := handleNonTTYSlash(se, "/vim on"); quit {
		t.Fatal("/vim should not quit in non-TTY mode")
	}

	// These should be safe on a brand-new session: no checkpoints and a zeroed
	// context breakdown rather than a panic or unexpected quit.
	if quit := handleNonTTYSlash(se, "/rewind"); quit {
		t.Fatal("/rewind should not quit")
	}
	if quit := handleNonTTYSlash(se, "/context"); quit {
		t.Fatal("/context should not quit")
	}
}

func TestLowBalanceWarningSlashMCPShareAndAskUserModal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			_, _ = w.Write([]byte(`{"balance_usd":0.22,"topup_url":"https://proxystacks.com/topup"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	workDir := t.TempDir()
	dataDir := t.TempDir()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-bal"

	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "Balance & Share"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()

	// Trigger balance fetch and wait briefly for background update
	se.Router.FetchBalanceAsync(t.Context(), func(float64) {})
	for i := 0; i < 40 && se.Router.LastBalanceUSD() == nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	_, right := RenderStatusTexts(se, true, false, false, "")
	plainRight := StripANSI(right)
	if !strings.Contains(plainRight, "Bal $0.22 (low)") || !strings.Contains(plainRight, "https://proxystacks.com/topup") {
		t.Fatalf("expected low-balance warning + topup_url in status bar, got %q", plainRight)
	}

	if items := FilterSlashCommands("sh"); len(items) == 0 || items[0].Value != "/share" {
		t.Fatalf("expected /share in FilterSlashCommands(\"sh\"), got %+v", items)
	}
	if items := FilterSlashCommands("mc"); len(items) == 0 || items[0].Value != "/mcp" {
		t.Fatalf("expected /mcp in FilterSlashCommands(\"mc\"), got %+v", items)
	}

	var buf bytes.Buffer
	r := NewInlineRenderer(&buf, 80, 24)
	if quit := handleSlashCommandTTY(se, "/mcp", r, nil, nil, 0, nil); quit {
		t.Fatal("/mcp should not quit")
	}
	if quit := handleSlashCommandTTY(se, "/share", r, nil, nil, 0, nil); quit {
		t.Fatal("/share should not quit")
	}
	if !strings.Contains(buf.String(), "No MCP servers connected") {
		t.Fatalf("expected /mcp status output, got %q", buf.String())
	}

	modalChoice := StripANSI(strings.Join(RenderAskUserModal("Pick mode", []string{"fast", "thorough"}, 1, "", 80), "\n"))
	if !strings.Contains(modalChoice, "Question: Pick mode") || !strings.Contains(modalChoice, "❯ thorough") {
		t.Fatalf("unexpected AskUser choice modal:\n%s", modalChoice)
	}
	modalFree := StripANSI(strings.Join(RenderAskUserModal("Enter port", nil, 0, "8080", 80), "\n"))
	if !strings.Contains(modalFree, "Enter port") || !strings.Contains(modalFree, "❯ 8080") {
		t.Fatalf("unexpected AskUser freeform modal:\n%s", modalFree)
	}
}

func TestPlanModalMemoryAndBackgroundShellCommands(t *testing.T) {
	plan := "Ready to code? Here is the plan:\n\n1. Add WebFetch\n2. Add tests"
	modal := StripANSI(strings.Join(RenderAskUserModal(plan, []string{"Yes", "No"}, 0, "", 80), "\n"))
	for _, want := range []string{"Question: Ready to code?", "1. Add WebFetch", "2. Add tests", "❯ Yes"} {
		if !strings.Contains(modal, want) {
			t.Fatalf("plan modal missing %q:\n%s", want, modal)
		}
	}
	if strings.Index(modal, "1. Add WebFetch") > strings.Index(modal, "❯ Yes") {
		t.Fatalf("plan body should render above options:\n%s", modal)
	}

	if !isMemoryShortcut("# use tabs") || isMemoryShortcut("## heading") || isMemoryShortcut("#") || !isInitCommand("/init") || isInitCommand("/initx") {
		t.Fatal("unexpected memory/init shortcut detection")
	}
	if items := FilterSlashCommands("in"); len(items) == 0 || items[0].Value != "/init" {
		t.Fatalf("expected /init first for prefix 'in', got %+v", items)
	}

	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	workDir := t.TempDir()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "Memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer se.Close()
	if _, err := se.AddMemory("Prefer table-driven tests"); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	r := NewInlineRenderer(&buf, 100, 24)
	_ = handleSlashCommandTTY(se, "/memory", r, nil, nil, 0, nil)
	_ = handleSlashCommandTTY(se, "/bashes", r, nil, nil, 0, nil)
	out := StripANSI(buf.String())
	if !strings.Contains(out, "AGENTS.md") || !strings.Contains(out, "No background shells") {
		t.Fatalf("unexpected /memory or /bashes output:\n%s", out)
	}
}

func feedVimInsertText(t *testing.T, ed *Editor, text string) {
	t.Helper()
	for _, r := range text {
		handled, submit := ed.HandleVimKey(KeyEvent{Kind: KeyRune, Rune: r})
		if handled || submit {
			t.Fatalf("rune %q unexpectedly consumed in INSERT mode (handled=%v submit=%v)", r, handled, submit)
		}
		ed.InsertRune(r)
	}
}

func pressVimRune(t *testing.T, ed *Editor, r rune) {
	t.Helper()
	handled, submit := ed.HandleVimKey(KeyEvent{Kind: KeyRune, Rune: r})
	if !handled || submit {
		t.Fatalf("NORMAL-mode rune %q handling = (%v, %v), want (true, false)", r, handled, submit)
	}
}

func enterVimNormalForTest(t *testing.T, ed *Editor) {
	t.Helper()
	handled, submit := ed.HandleVimKey(KeyEvent{Kind: KeyEscape})
	if !handled || submit || !ed.IsVimNormal() {
		t.Fatalf("Esc did not enter NORMAL mode (handled=%v submit=%v normal=%v)", handled, submit, ed.IsVimNormal())
	}
}

func newVimNormalEditor(t *testing.T, text string) *Editor {
	t.Helper()
	ed := NewEditor(nil)
	ed.SetText(text)
	ed.SetVimEnabled(true)
	enterVimNormalForTest(t, ed)
	return ed
}

func TestVimModeTransitionsBadgeSubmitAndClear(t *testing.T) {
	ed := NewEditor(nil)
	if handled, submit := ed.HandleVimKey(KeyEvent{Kind: KeyRune, Rune: 'x'}); handled || submit {
		t.Fatal("vim keys must pass through when Vim mode is disabled")
	}
	if got := ed.VimStatusBadge(); got != "" {
		t.Fatalf("disabled Vim badge = %q", got)
	}

	ed.SetVimEnabled(true)
	if !ed.VimEnabled() || ed.IsVimNormal() || ed.VimStatusBadge() != "INSERT" {
		t.Fatalf("expected enabled INSERT mode, got enabled=%v normal=%v badge=%q", ed.VimEnabled(), ed.IsVimNormal(), ed.VimStatusBadge())
	}
	feedVimInsertText(t, ed, "hello")
	enterVimNormalForTest(t, ed)
	if ed.VimStatusBadge() != "NORMAL" {
		t.Fatalf("expected NORMAL badge, got %q", ed.VimStatusBadge())
	}
	if row, col := ed.Cursor(); row != 0 || col != 4 {
		t.Fatalf("Esc should step left onto the final character, got row=%d col=%d", row, col)
	}

	pressVimRune(t, ed, 'z')
	if ed.Text() != "hello" {
		t.Fatalf("unmapped NORMAL-mode rune mutated text to %q", ed.Text())
	}
	handled, submit := ed.HandleVimKey(KeyEvent{Kind: KeyEnter})
	if !handled || !submit {
		t.Fatalf("NORMAL-mode Enter = (%v, %v), want (true, true)", handled, submit)
	}

	ed.Clear()
	if ed.IsVimNormal() || ed.VimStatusBadge() != "INSERT" {
		t.Fatalf("Clear should reset each prompt to INSERT mode, normal=%v badge=%q", ed.IsVimNormal(), ed.VimStatusBadge())
	}
	ed.SetVimEnabled(false)
	if ed.VimEnabled() || ed.VimStatusBadge() != "" {
		t.Fatal("SetVimEnabled(false) should disable Vim state and badge")
	}
}

func TestVimNormalMotions(t *testing.T) {
	ed := newVimNormalEditor(t, "one two\n  three four\nlast")

	pressVimRune(t, ed, 'g')
	pressVimRune(t, ed, 'g')
	if row, col := ed.Cursor(); row != 0 || col != 0 {
		t.Fatalf("gg cursor = row %d col %d, want 0/0", row, col)
	}
	pressVimRune(t, ed, 'e')
	if _, col := ed.Cursor(); col != 2 {
		t.Fatalf("e should move to end of 'one' at col 2, got %d", col)
	}
	pressVimRune(t, ed, 'w')
	if _, col := ed.Cursor(); col != 4 {
		t.Fatalf("w should move to start of 'two' at col 4, got %d", col)
	}
	pressVimRune(t, ed, 'b')
	if _, col := ed.Cursor(); col != 0 {
		t.Fatalf("b should return to col 0, got %d", col)
	}
	pressVimRune(t, ed, 'l')
	if _, col := ed.Cursor(); col != 1 {
		t.Fatalf("l should move to col 1, got %d", col)
	}
	pressVimRune(t, ed, 'h')
	if _, col := ed.Cursor(); col != 0 {
		t.Fatalf("h should move back to col 0, got %d", col)
	}
	pressVimRune(t, ed, '$')
	if _, col := ed.Cursor(); col != len([]rune("one two")) {
		t.Fatalf("$ should move to line end, got col %d", col)
	}
	pressVimRune(t, ed, '0')
	if _, col := ed.Cursor(); col != 0 {
		t.Fatalf("0 should move home, got col %d", col)
	}
	pressVimRune(t, ed, 'j')
	if row, _ := ed.Cursor(); row != 1 {
		t.Fatalf("j should move to row 1, got %d", row)
	}
	pressVimRune(t, ed, '^')
	if _, col := ed.Cursor(); col != 2 {
		t.Fatalf("^ should move to first non-space col 2, got %d", col)
	}
	pressVimRune(t, ed, 'j')
	if row, _ := ed.Cursor(); row != 2 {
		t.Fatalf("j should move to row 2, got %d", row)
	}
	pressVimRune(t, ed, 'k')
	if row, _ := ed.Cursor(); row != 1 {
		t.Fatalf("k should move to row 1, got %d", row)
	}
	pressVimRune(t, ed, 'G')
	if row, col := ed.Cursor(); row != 2 || col != len([]rune("last")) {
		t.Fatalf("G should move to last row end, got row=%d col=%d", row, col)
	}
}

func TestVimInsertEntryCommands(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		prepare  func(*testing.T, *Editor)
		key      rune
		typeText string
		want     string
	}{
		{name: "i inserts before cursor", text: "abc", key: 'i', typeText: "X", want: "abXc"},
		{name: "a appends after cursor", text: "abc", key: 'a', typeText: "X", want: "abcX"},
		{name: "I inserts at first non-space", text: "  abc", key: 'I', typeText: "X", want: "  Xabc"},
		{name: "A appends at line end", text: "abc", key: 'A', typeText: "X", want: "abcX"},
		{name: "o opens line below", text: "abc", key: 'o', typeText: "X", want: "abc\nX"},
		{name: "O opens line above", text: "abc", key: 'O', typeText: "X", want: "X\nabc"},
		{
			name: "C changes to line end",
			text: "abcdef",
			prepare: func(t *testing.T, ed *Editor) {
				pressVimRune(t, ed, '0')
				pressVimRune(t, ed, 'l')
				pressVimRune(t, ed, 'l')
			},
			key:      'C',
			typeText: "X",
			want:     "abX",
		},
		{
			name: "s substitutes character",
			text: "abc",
			prepare: func(t *testing.T, ed *Editor) {
				pressVimRune(t, ed, '0')
			},
			key:      's',
			typeText: "X",
			want:     "Xbc",
		},
		{
			name:     "S clears whole line",
			text:     "abc",
			key:      'S',
			typeText: "X",
			want:     "X",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ed := newVimNormalEditor(t, tc.text)
			if tc.prepare != nil {
				tc.prepare(t, ed)
			}
			pressVimRune(t, ed, tc.key)
			if ed.IsVimNormal() {
				t.Fatalf("%c should enter INSERT mode", tc.key)
			}
			feedVimInsertText(t, ed, tc.typeText)
			if ed.Text() != tc.want {
				t.Fatalf("text after %c+insert = %q, want %q", tc.key, ed.Text(), tc.want)
			}
		})
	}
}

func TestVimNormalEditsAndOperators(t *testing.T) {
	t.Run("x and X delete around cursor", func(t *testing.T) {
		ed := newVimNormalEditor(t, "hello")
		pressVimRune(t, ed, '0')
		pressVimRune(t, ed, 'x')
		if ed.Text() != "ello" {
			t.Fatalf("x text = %q, want ello", ed.Text())
		}

		ed = newVimNormalEditor(t, "abc")
		pressVimRune(t, ed, 'X')
		if ed.Text() != "ac" {
			t.Fatalf("X text = %q, want ac", ed.Text())
		}
	})

	t.Run("D kills to end", func(t *testing.T) {
		ed := newVimNormalEditor(t, "abcdef")
		pressVimRune(t, ed, '0')
		pressVimRune(t, ed, 'l')
		pressVimRune(t, ed, 'l')
		pressVimRune(t, ed, 'D')
		if ed.Text() != "ab" {
			t.Fatalf("D text = %q, want ab", ed.Text())
		}
	})

	t.Run("dd deletes current line", func(t *testing.T) {
		ed := newVimNormalEditor(t, "first\nsecond\nthird")
		pressVimRune(t, ed, 'g')
		pressVimRune(t, ed, 'g')
		pressVimRune(t, ed, 'd')
		if ed.Text() != "first\nsecond\nthird" {
			t.Fatal("first d should only arm the delete operator")
		}
		pressVimRune(t, ed, 'd')
		if ed.Text() != "second\nthird" {
			t.Fatalf("dd text = %q, want second\\nthird", ed.Text())
		}
	})

	t.Run("dw deletes word forward", func(t *testing.T) {
		ed := newVimNormalEditor(t, "hello world")
		pressVimRune(t, ed, '0')
		pressVimRune(t, ed, 'd')
		pressVimRune(t, ed, 'w')
		if ed.Text() != "world" {
			t.Fatalf("dw text = %q, want world", ed.Text())
		}
	})

	t.Run("cw changes word and enters insert", func(t *testing.T) {
		ed := newVimNormalEditor(t, "hello world")
		pressVimRune(t, ed, '0')
		pressVimRune(t, ed, 'c')
		pressVimRune(t, ed, 'w')
		if ed.IsVimNormal() {
			t.Fatal("cw should enter INSERT mode")
		}
		if ed.Text() != " world" {
			t.Fatalf("cw text before insert = %q, want leading-space world", ed.Text())
		}
		feedVimInsertText(t, ed, "goodbye")
		if ed.Text() != "goodbye world" {
			t.Fatalf("cw replacement = %q, want goodbye world", ed.Text())
		}
	})

	t.Run("cc clears line and enters insert", func(t *testing.T) {
		ed := newVimNormalEditor(t, "hello\nworld")
		pressVimRune(t, ed, 'c')
		pressVimRune(t, ed, 'c')
		if ed.IsVimNormal() {
			t.Fatal("cc should enter INSERT mode")
		}
		feedVimInsertText(t, ed, "there")
		if ed.Text() != "hello\nthere" {
			t.Fatalf("cc replacement = %q, want hello\\nthere", ed.Text())
		}
	})
}

func TestVimUndoSnapshots(t *testing.T) {
	ed := NewEditor(nil)
	ed.SetVimEnabled(true)
	feedVimInsertText(t, ed, "abc")
	enterVimNormalForTest(t, ed)
	pressVimRune(t, ed, 'u')
	if ed.Text() != "" {
		t.Fatalf("u should undo the complete insert session, got %q", ed.Text())
	}

	ed = newVimNormalEditor(t, "abc")
	pressVimRune(t, ed, '0')
	pressVimRune(t, ed, 'x')
	if ed.Text() != "bc" {
		t.Fatalf("x before undo = %q, want bc", ed.Text())
	}
	pressVimRune(t, ed, 'u')
	if ed.Text() != "abc" {
		t.Fatalf("u should restore x deletion, got %q", ed.Text())
	}
	if row, col := ed.Cursor(); row != 0 || col != 0 {
		t.Fatalf("undo should restore cursor to row=0 col=0, got row=%d col=%d", row, col)
	}

	for i := 0; i < 70; i++ {
		ed.pushUndo()
	}
	if len(ed.undoStack) != 64 {
		t.Fatalf("undo stack should be capped at 64 snapshots, got %d", len(ed.undoStack))
	}
}

func TestVimSlashCommandAndStatusBadgeRendering(t *testing.T) {
	items := FilterSlashCommands("vim")
	if len(items) == 0 || items[0].Value != "/vim" {
		t.Fatalf("expected /vim autocomplete first, got %+v", items)
	}
	if !isVimSlashCommand("/vim on") || isVimSlashCommand("/vimx") {
		t.Fatal("unexpected /vim command detection")
	}

	ed := NewEditor(nil)
	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 80, 24)
	handleVimSlashTTY(ed, renderer, "on")
	if !ed.VimEnabled() || ed.VimStatusBadge() != "INSERT" {
		t.Fatalf("/vim on should enable INSERT mode, enabled=%v badge=%q", ed.VimEnabled(), ed.VimStatusBadge())
	}
	if got := StripANSI(buf.String()); !strings.Contains(got, "Vim modal editing enabled") {
		t.Fatalf("expected /vim confirmation output, got %q", got)
	}

	left := withVimStatusBadge(ed, "? for shortcuts")
	if plain := StripANSI(left); !strings.HasPrefix(plain, "[VIM:INSERT] ? for shortcuts") {
		t.Fatalf("unexpected INSERT status badge %q", plain)
	}
	enterVimNormalForTest(t, ed)
	left = withVimStatusBadge(ed, "")
	if plain := StripANSI(left); plain != "[VIM:NORMAL]" {
		t.Fatalf("unexpected NORMAL status badge %q", plain)
	}
	compLines, _, _ := RenderComposer(ed, config.PermDefault, 90, false, 0, false, "", nil, 0, nil, left, "")
	if plain := StripANSI(strings.Join(compLines, "\n")); !strings.Contains(plain, "[VIM:NORMAL]") {
		t.Fatalf("composer should render Vim status badge:\n%s", plain)
	}

	handleVimSlashTTY(ed, renderer, "off")
	if ed.VimEnabled() {
		t.Fatal("/vim off should disable Vim mode")
	}
	handleVimSlashTTY(ed, renderer, "sometimes")
	if ed.VimEnabled() {
		t.Fatal("invalid /vim argument should not change enabled state")
	}
}
