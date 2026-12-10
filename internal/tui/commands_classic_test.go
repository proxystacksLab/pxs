package tui

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/store"
)

type staticRoundTripper func(*http.Request) (*http.Response, error)

func (f staticRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPasteChipShortAndMultilineExpansion(t *testing.T) {
	ed := NewEditor(nil)

	// 1. Short 1-3 line paste (< 200 runes) stays inline without collapsing.
	ed.PasteText("line one\r\nline two\rline three")
	if got := ed.Text(); got != "line one\nline two\nline three" {
		t.Fatalf("short 3-line paste should stay inline, got %q", got)
	}
	if got := ed.ExpandedText(); got != "line one\nline two\nline three" {
		t.Fatalf("short paste ExpandedText mismatch: %q", got)
	}

	ed.Clear()

	// 2. 6-line paste collapses into [Pasted text #1 +6 lines] and preserves exact content.
	ed.InsertText("Please fix: ")
	sixLines := "func broken() {\r\n\ta := 1\n\tb := 2\n\tc := a + b\n\tprintln(c)\n}"
	wantSix := strings.ReplaceAll(sixLines, "\r\n", "\n")
	ed.PasteText(sixLines)
	if got := ed.Text(); got != "Please fix: [Pasted text #1 +6 lines]" {
		t.Fatalf("expected chip #1 in editor buffer, got %q", got)
	}
	if got := ed.ExpandedText(); got != "Please fix: "+wantSix {
		t.Fatalf("ExpandedText did not restore 6-line paste:\ngot:  %q\nwant: %q", got, "Please fix: "+wantSix)
	}

	// 3. 2-line paste with >= 200 runes also collapses into #2, and single-pass replacement
	// will not recursively corrupt literal text inside #1 even if #1 had chip-like text.
	ed.InsertText(" and compare with ")
	longTwoLine := strings.Repeat("x", 110) + "\n" + strings.Repeat("y", 110)
	ed.PasteText(longTwoLine)
	if got := ed.Text(); got != "Please fix: [Pasted text #1 +6 lines] and compare with [Pasted text #2 +2 lines]" {
		t.Fatalf("expected chips #1 and #2 in editor buffer, got %q", got)
	}
	wantCombined := "Please fix: " + wantSix + " and compare with " + longTwoLine
	if got := ed.ExpandedText(); got != wantCombined {
		t.Fatalf("multi-chip ExpandedText mismatch:\ngot:  %q\nwant: %q", got, wantCombined)
	}

	// 4. Clear() resets pastedChunks and nextPasteID back to #1.
	ed.Clear()
	if !ed.IsEmpty() || ed.ExpandedText() != "" {
		t.Fatalf("expected empty editor after Clear(), got %q", ed.ExpandedText())
	}
	fourLines := "alpha\nbeta\ngamma\ndelta"
	ed.PasteText(fourLines)
	if got := ed.Text(); got != "[Pasted text #1 +4 lines]" {
		t.Fatalf("expected paste counter reset to #1 after Clear(), got %q", got)
	}
	if got := ed.ExpandedText(); got != fourLines {
		t.Fatalf("expected expanded 4-line paste after Clear(), got %q", got)
	}
}

func TestThemeSwitchPalettesAndSlashPersistence(t *testing.T) {
	t.Cleanup(func() {
		ApplyTheme("dark")
	})

	// TrueColor checks
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM_PROGRAM", "ghostty")

	if !ApplyTheme("dark") || CurrentTheme() != "dark" {
		t.Fatalf("ApplyTheme(dark) failed, current=%q", CurrentTheme())
	}
	darkText := ColText
	darkGreen := ColGreen
	darkRed := ColRed

	if !ApplyTheme("LIGHT") || CurrentTheme() != "light" {
		t.Fatalf("ApplyTheme(LIGHT) failed, current=%q", CurrentTheme())
	}
	if ColText != "\x1b[38;2;24;24;27m" {
		t.Fatalf("expected light TrueColor ColText \\x1b[38;2;24;24;27m, got %q", ColText)
	}
	if ColText == darkText {
		t.Fatal("light theme ColText must differ from dark theme ColText")
	}

	if !ApplyTheme("daltonized") || CurrentTheme() != "daltonized" {
		t.Fatalf("ApplyTheme(daltonized) failed, current=%q", CurrentTheme())
	}
	if ColGreen == darkGreen || ColRed == darkRed || ColGreen == ColRed {
		t.Fatalf("daltonized palette should replace red/green with distinct blue/orange: green=%q red=%q", ColGreen, ColRed)
	}

	// Invalid theme must return false and preserve current theme & colors.
	prevColText := ColText
	if ApplyTheme("neon-pink") {
		t.Fatal("ApplyTheme(neon-pink) must return false")
	}
	if CurrentTheme() != "daltonized" || ColText != prevColText {
		t.Fatalf("invalid theme mutated state: theme=%q col=%q", CurrentTheme(), ColText)
	}

	// 256-color fallback checks
	t.Setenv("COLORTERM", "")
	if !ApplyTheme("light") || ColText != "\x1b[30m" {
		t.Fatalf("expected light 256-color ColText \\x1b[30m, got %q", ColText)
	}
	if !ApplyTheme("daltonized") || ColGreen == ColRed {
		t.Fatalf("expected distinct 256-color daltonized palette, green=%q red=%q", ColGreen, ColRed)
	}

	// /theme slash command persistence & interactive modal picker
	se, cfg, _ := newExtraCommandTestSession(t, nil)
	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 100, 24)

	if quit := handleSlashCommandTTY(se, "/theme", renderer, nil, nil, 0, nil); quit {
		t.Fatal("/theme should not quit")
	}
	if !strings.Contains(StripANSI(buf.String()), "Current theme: daltonized") {
		t.Fatalf("expected current theme summary when keyCh is nil, got %q", StripANSI(buf.String()))
	}

	buf.Reset()
	if quit := handleSlashCommandTTY(se, "/theme light", renderer, nil, nil, 0, nil); quit {
		t.Fatal("/theme light should not quit")
	}
	if CurrentTheme() != "light" || cfg.Theme != "light" {
		t.Fatalf("expected theme persisted to light, current=%q cfg=%q", CurrentTheme(), cfg.Theme)
	}
	rawCfg, err := os.ReadFile(filepath.Join(cfg.DataDir, "config.json"))
	if err != nil {
		t.Fatalf("expected config.json saved by /theme: %v", err)
	}
	var saved struct {
		Theme string `json:"theme"`
	}
	if err := json.Unmarshal(rawCfg, &saved); err != nil || saved.Theme != "light" {
		t.Fatalf("expected saved theme 'light' in config.json, err=%v got=%+v", err, saved)
	}

	// Interactive selector modal via keyCh: Down, Down -> daltonized, Enter
	keyCh := make(chan KeyEvent, 4)
	keyCh <- KeyEvent{Kind: KeyDown}
	keyCh <- KeyEvent{Kind: KeyDown}
	keyCh <- KeyEvent{Kind: KeyEnter}
	buf.Reset()
	if quit := handleSlashCommandTTY(se, "/theme", renderer, keyCh, nil, 0, nil); quit {
		t.Fatal("/theme modal should not quit")
	}
	if CurrentTheme() != "daltonized" || cfg.Theme != "daltonized" {
		t.Fatalf("expected modal selection to switch theme to daltonized, got %q (cfg=%q)", CurrentTheme(), cfg.Theme)
	}

	// Non-TTY /theme invalid and valid
	if quit := handleNonTTYSlash(se, "/theme unknown-theme"); quit || CurrentTheme() != "daltonized" {
		t.Fatalf("invalid non-TTY /theme should keep daltonized, got %q", CurrentTheme())
	}
	if quit := handleNonTTYSlash(se, "/theme dark"); quit || CurrentTheme() != "dark" {
		t.Fatalf("expected non-TTY /theme dark to set dark, got %q", CurrentTheme())
	}
}

func TestClassicSlashCommandsAutocompleteAndMetadata(t *testing.T) {
	wantArgs := map[string]bool{
		"/btw":             true,
		"/copy":            true,
		"/rename":          true,
		"/fork":            true,
		"/commit":          true,
		"/pr-comments":     true,
		"/security-review": true,
		"/theme":           true,
		"/terminal-setup":  false,
	}

	for cmd, wantHasArg := range wantArgs {
		query := strings.TrimPrefix(cmd, "/")
		items := FilterSlashCommands(query)
		found := false
		for _, it := range items {
			if it.Value == cmd && strings.TrimSpace(it.Description) != "" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s missing from FilterSlashCommands(%q): %+v", cmd, query, items)
		}
		meta, hasArg := findSlashCmd(cmd, nil)
		if meta.Name != cmd || hasArg != wantHasArg {
			t.Fatalf("findSlashCmd(%s) = (%+v, %v), want HasArg=%v", cmd, meta, hasArg, wantHasArg)
		}
	}
}

func TestClassicSlashCommandsCopyAndCodeExtraction(t *testing.T) {
	origWriter := clipboardTextWriter
	var copied string
	clipboardTextWriter = func(text string) error {
		copied = text
		return nil
	}
	t.Cleanup(func() {
		clipboardTextWriter = origWriter
	})

	mdSample := strings.Join([]string{
		"Here is the helper and inline ```not a block``` example:",
		"```go",
		"package demo",
		"",
		"func Add(a, b int) int { return a + b }",
		"```",
		"And run tests with:",
		"~~~sh",
		"go test ./...",
		"~~~",
	}, "\n")

	blocks := extractFencedCodeBlocks(mdSample)
	if len(blocks) != 2 {
		t.Fatalf("expected 2 fenced code blocks, got %d: %#v", len(blocks), blocks)
	}
	if !strings.Contains(blocks[0], "func Add(a, b int) int") || blocks[1] != "go test ./..." {
		t.Fatalf("unexpected extracted blocks: %#v", blocks)
	}

	se, _, _ := newExtraCommandTestSession(t, nil)
	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 100, 24)

	// Empty session -> friendly error
	_ = handleSlashCommandTTY(se, "/copy", renderer, nil, nil, 0, nil)
	if !strings.Contains(StripANSI(buf.String()), "No assistant response") {
		t.Fatalf("expected no-assistant-response error, got %q", StripANSI(buf.String()))
	}

	// Append user + assistant + trailing empty-text tool message to ensure backwards scan skips empty PlainText.
	uMsg := ir.NewUserText("u1", "write Add")
	aMsg := ir.Message{
		ID:        "a1",
		Role:      ir.RoleAssistant,
		Content:   []ir.ContentBlock{ir.TextBlock(mdSample)},
		CreatedAt: time.Now().UTC(),
	}
	emptyAssistant := ir.Message{
		ID:        "a2",
		Role:      ir.RoleAssistant,
		Content:   []ir.ContentBlock{ir.ToolUse("tu1", "Read", json.RawMessage(`{"file_path":"go.mod"}`))},
		CreatedAt: time.Now().UTC(),
	}
	for _, m := range []ir.Message{uMsg, aMsg, emptyAssistant} {
		msgCopy := m
		if _, err := se.Store.Append(se.SessionID(), store.Entry{Kind: ir.EntryMessage, Message: &msgCopy}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. /copy (full assistant response)
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/copy", renderer, nil, nil, 0, nil)
	if copied != mdSample {
		t.Fatalf("/copy full mismatch:\ngot:  %q\nwant: %q", copied, mdSample)
	}
	if out := StripANSI(buf.String()); !strings.Contains(out, "chars") || !strings.Contains(out, "10 lines") {
		t.Fatalf("expected char and line count in /copy output, got %q", out)
	}

	// 2. /copy code -> last code block (#2)
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/copy code", renderer, nil, nil, 0, nil)
	if copied != "go test ./..." {
		t.Fatalf("/copy code expected last block, got %q", copied)
	}
	if out := StripANSI(buf.String()); !strings.Contains(out, "code block #2 of 2") || !strings.Contains(out, "13 chars, 1 lines") {
		t.Fatalf("unexpected /copy code report: %q", out)
	}

	// 3. /copy 1 -> 1st code block
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/copy 1", renderer, nil, nil, 0, nil)
	if !strings.HasPrefix(copied, "package demo\n") {
		t.Fatalf("/copy 1 expected first Go block, got %q", copied)
	}

	// 4. Out-of-range and invalid usage
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/copy 9", renderer, nil, nil, 0, nil)
	if !strings.Contains(StripANSI(buf.String()), "Code block #9 not found") {
		t.Fatalf("expected out-of-range block message, got %q", StripANSI(buf.String()))
	}
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/copy bogus", renderer, nil, nil, 0, nil)
	if !strings.Contains(StripANSI(buf.String()), "Usage: /copy") {
		t.Fatalf("expected /copy usage error, got %q", StripANSI(buf.String()))
	}
}

func TestClassicSlashCommandsRenameAndFork(t *testing.T) {
	se, _, _ := newExtraCommandTestSession(t, nil)
	origID := se.SessionID()

	uMsg := ir.NewUserText("u-fork", "remember this message across fork")
	if _, err := se.Store.Append(origID, store.Entry{Kind: ir.EntryMessage, Message: &uMsg}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 100, 24)

	// Empty /rename -> Usage
	_ = handleSlashCommandTTY(se, "/rename   ", renderer, nil, nil, 0, nil)
	if !strings.Contains(StripANSI(buf.String()), "Usage: /rename <title>") {
		t.Fatalf("expected /rename usage, got %q", StripANSI(buf.String()))
	}

	// /rename sanitizes control sequences and emits OSC 0 title
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/rename Auth\x1b]0;injected\x07   Refactor", renderer, nil, nil, 0, nil)
	rawOut := buf.String()
	const wantOSC = "\x1b]0;pxs — Auth]0;injected Refactor\x07"
	if !strings.Contains(rawOut, wantOSC) {
		t.Fatalf("expected sanitized OSC 0 title %q in raw output %q", wantOSC, rawOut)
	}
	meta, ok := se.Store.GetSession(origID)
	if !ok || meta == nil || meta.Title != "Auth]0;injected Refactor" {
		t.Fatalf("expected persisted renamed session title, ok=%v meta=%+v", ok, meta)
	}

	// /fork switches to a new session ID and prints "Forked session -> <id> (<title>)"
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/fork Experiment Branch", renderer, nil, nil, 0, nil)
	newID := se.SessionID()
	if newID == origID || newID == "" {
		t.Fatalf("expected /fork to switch to new session ID, orig=%q new=%q", origID, newID)
	}
	plainOut := StripANSI(buf.String())
	wantForkLine := "Forked session -> " + newID + " (Experiment Branch)"
	if !strings.Contains(plainOut, wantForkLine) {
		t.Fatalf("expected %q in /fork output, got %q", wantForkLine, plainOut)
	}
	forkMsgs := se.RecentMessages(10)
	if len(forkMsgs) != 1 || forkMsgs[0].PlainText() != "remember this message across fork" {
		t.Fatalf("expected forked session to retain conversation history, got %+v", forkMsgs)
	}
}

func TestClassicSlashCommandsBtwSideQuestion(t *testing.T) {
	se, _, _ := newExtraCommandTestSession(t, func(cfg *config.Config, _ string) {
		cfg.APIKey = "sk-test-btw"
		cfg.WireProtocol = "anthropic"
		cfg.Slots.Main = "claude-sonnet-4-6"
	})

	// Seed 1 message in session history to verify /btw does not append to history.
	seed := ir.NewUserText("u-seed", "working on slice 4")
	if _, err := se.Store.Append(se.SessionID(), store.Entry{Kind: ir.EntryMessage, Message: &seed}); err != nil {
		t.Fatal(err)
	}

	stubRouter := provider.NewRouter(se.Cfg)
	stubRouter.HTTPClient().Transport = staticRoundTripper(func(req *http.Request) (*http.Response, error) {
		sse := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_btw","model":"claude-sonnet-4-6","usage":{"input_tokens":25}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Side answer without mutating DAG."}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})
	se.Router = stubRouter

	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 100, 24)

	// Empty arg -> Usage: /btw <question>
	_ = handleSlashCommandTTY(se, "/btw", renderer, nil, nil, 0, nil)
	if !strings.Contains(StripANSI(buf.String()), "Usage: /btw <question>") {
		t.Fatalf("expected /btw usage message, got %q", StripANSI(buf.String()))
	}

	// Valid side question -> renders ⎿  btw: <answer> without mutating session history
	buf.Reset()
	_ = handleSlashCommandTTY(se, "/btw quick check?", renderer, nil, nil, 0, nil)
	plain := StripANSI(buf.String())
	if !strings.Contains(plain, "⎿  btw: Side answer without mutating DAG.") {
		t.Fatalf("expected side-note box output, got %q", plain)
	}
	if msgs := se.RecentMessages(10); len(msgs) != 1 || msgs[0].ID != "u-seed" {
		t.Fatalf("/btw must not mutate session history, got %+v", msgs)
	}
}

func TestClassicSlashCommandsWorkflowPrompts(t *testing.T) {
	origGH := ghOutputRunner
	ghOutputRunner = func(_ string, args ...string) string {
		return "reviewer1: please validate path traversal on line 42 (" + strings.Join(args, " ") + ")"
	}
	t.Cleanup(func() {
		ghOutputRunner = origGH
	})

	repoDir := t.TempDir()
	if _, err := exec.LookPath("git"); err == nil {
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test User")
		fileA := filepath.Join(repoDir, "handler.go")
		if err := os.WriteFile(fileA, []byte("package app\nfunc Handle() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "handler.go")
		runGit("commit", "-m", "feat: add initial handler")

		if err := os.WriteFile(fileA, []byte("package app\nfunc Handle() { /* updated */ }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fileB := filepath.Join(repoDir, "staged.go")
		if err := os.WriteFile(fileB, []byte("package app\nvar Staged = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "staged.go")
	}

	if !isClassicWorkflowCommand("/commit") || !isClassicWorkflowCommand("/pr-comments 42") || !isClassicWorkflowCommand("/security-review auth") || isClassicWorkflowCommand("/theme") {
		t.Fatal("unexpected isClassicWorkflowCommand classification")
	}

	commitPrompt, ok := resolveClassicWorkflowPrompt(repoDir, "/commit conventional commits", "conventional commits")
	if !ok {
		t.Fatal("expected /commit workflow prompt resolution")
	}
	for _, want := range []string{
		"--no-verify",
		"conventional commits",
		"## Current branch",
		"## git status --short",
		"## Recent commits (git log -n 5 --oneline)",
		"## Staged diff (git diff --staged)",
		"## Unstaged diff (git diff)",
	} {
		if !strings.Contains(commitPrompt, want) {
			t.Fatalf("/commit prompt missing %q:\n%s", want, commitPrompt)
		}
	}

	prPrompt, ok := resolveClassicWorkflowPrompt(repoDir, "/pr-comments 128", "128")
	if !ok {
		t.Fatal("expected /pr-comments workflow prompt resolution")
	}
	for _, want := range []string{
		"gh pr view 128 --comments",
		"gh api",
		"please validate path traversal on line 42",
		"## Current branch",
	} {
		if !strings.Contains(prPrompt, want) {
			t.Fatalf("/pr-comments prompt missing %q:\n%s", want, prPrompt)
		}
	}

	secPrompt, ok := resolveClassicWorkflowPrompt(repoDir, "/security-review internal/api", "internal/api")
	if !ok {
		t.Fatal("expected /security-review workflow prompt resolution")
	}
	for _, want := range []string{
		"Injection",
		"SSRF",
		"Path traversal",
		"Authentication/authorization bypass",
		"Hardcoded secrets",
		"Race conditions",
		"Unsafe deserialization",
		"file:line",
		"internal/api",
		"## git status --short",
		"## git diff HEAD",
	} {
		if !strings.Contains(secPrompt, want) {
			t.Fatalf("/security-review prompt missing %q:\n%s", want, secPrompt)
		}
	}
}

func TestClassicSlashCommandsTerminalSetup(t *testing.T) {
	cases := []struct {
		termProgram string
		wantSnippet string
	}{
		{termProgram: "vscode", wantSnippet: "workbench.action.terminal.sendSequence"},
		{termProgram: "Apple_Terminal", wantSnippet: "Use Option as Meta Key"},
		{termProgram: "iTerm.app", wantSnippet: "Send Escape Sequence"},
		{termProgram: "ghostty", wantSnippet: "keybind = shift+enter=text:"},
		{termProgram: "WezTerm", wantSnippet: "wezterm.action.SendString"},
		{termProgram: "kitty", wantSnippet: "map shift+enter send_text"},
		{termProgram: "Alacritty", wantSnippet: "[[keyboard.bindings]]"},
		{termProgram: "", wantSnippet: "generic terminal"},
	}

	for _, tc := range cases {
		joined := strings.Join(terminalSetupLines(tc.termProgram), "\n")
		if !strings.Contains(joined, tc.wantSnippet) {
			t.Fatalf("terminalSetupLines(%q) missing %q:\n%s", tc.termProgram, tc.wantSnippet, joined)
		}
		if !strings.Contains(joined, `\+Enter`) || !strings.Contains(joined, "Alt+Enter") || !strings.Contains(joined, "Ctrl+J") {
			t.Fatalf("terminalSetupLines(%q) missing universal fallback shortcuts:\n%s", tc.termProgram, joined)
		}
	}

	t.Setenv("TERM_PROGRAM", "vscode")
	se, _, _ := newExtraCommandTestSession(t, nil)
	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 100, 24)
	if quit := handleSlashCommandTTY(se, "/terminal-setup", renderer, nil, nil, 0, nil); quit {
		t.Fatal("/terminal-setup should not quit")
	}
	if !strings.Contains(StripANSI(buf.String()), "workbench.action.terminal.sendSequence") {
		t.Fatalf("expected VS Code keybinding instructions from /terminal-setup, got:\n%s", StripANSI(buf.String()))
	}
}
