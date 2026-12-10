package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
)

func TestStatuslinePayloadShape(t *testing.T) {
	se, cfg, workDir := newExtraCommandTestSession(t, func(cfg *config.Config, _ string) {
		cfg.Slots.Main = "main-model-id"
	})
	payload := buildStatuslinePayload(se, cfg.Slots.Main)
	if payload.SessionID != se.SessionID() || payload.CWD != workDir || payload.Workspace.CurrentDir != workDir {
		t.Fatalf("unexpected statusline payload paths/session: %+v", payload)
	}
	if payload.Model.ID != "main-model-id" {
		t.Fatalf("unexpected model payload: %+v", payload.Model)
	}
	if payload.PermissionMode != string(config.PermDefault) {
		t.Fatalf("unexpected permission mode payload %q", payload.PermissionMode)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"session_id"`, `"cwd"`, `"model"`, `"id"`, `"workspace"`, `"current_dir"`, `"permission_mode"`, `"cost"`, `"total_cost_usd"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("payload JSON missing %s: %s", want, raw)
		}
	}
}

func TestFirstStatuslineOutputLine(t *testing.T) {
	if got := firstStatuslineOutputLine("  first line  \r\nsecond line\n"); got != "first line" {
		t.Fatalf("first line = %q", got)
	}
	ansi := "\x1b[32mgreen\x1b[0m\nignored"
	if got := firstStatuslineOutputLine(ansi); got != "\x1b[32mgreen\x1b[0m" {
		t.Fatalf("ANSI first line = %q", got)
	}
}

func posixShellQuoteForStatuslineTest(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func TestCustomStatuslineExecutionCachingPayloadAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell fixture")
	}
	se, cfg, _ := newExtraCommandTestSession(t, func(cfg *config.Config, _ string) {
		cfg.Slots.Main = "statusline-model"
	})
	resetStatuslineCacheForTest()

	fixtureDir := t.TempDir()
	payloadPath := filepath.Join(fixtureDir, "payload.json")
	countPath := filepath.Join(fixtureDir, "count")
	scriptPath := filepath.Join(fixtureDir, "statusline.sh")
	script := "#!/bin/sh\n" +
		"cat > " + posixShellQuoteForStatuslineTest(payloadPath) + "\n" +
		"echo x >> " + posixShellQuoteForStatuslineTest(countPath) + "\n" +
		"printf '\\033[31mcustom-status\\033[0m\\nsecond line\\n'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg.StatusLine = &config.StatusLineConfig{Type: "command", Command: posixShellQuoteForStatuslineTest(scriptPath)}
	got := cachedCustomStatusLine(se, cfg.Slots.Main)
	if got != "\x1b[31mcustom-status\x1b[0m" {
		t.Fatalf("custom statusline output = %q", got)
	}
	if !strings.Contains(got, "\x1b[31m") || strings.Contains(got, "second line") {
		t.Fatalf("ANSI/multiline stripping mismatch: %q", got)
	}

	rawPayload, err := os.ReadFile(payloadPath)
	if err != nil {
		t.Fatal(err)
	}
	var payload statuslinePayload
	if err := json.Unmarshal(rawPayload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.SessionID != se.SessionID() || payload.Model.ID != "statusline-model" || payload.Workspace.CurrentDir != cfg.WorkDir {
		t.Fatalf("statusline command received wrong payload: %s", rawPayload)
	}

	// A repaint within the one-second cache window must not rerun the command.
	_ = cachedCustomStatusLine(se, cfg.Slots.Main)
	countRaw, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(countRaw), "\n"); lines != 1 {
		t.Fatalf("statusline command ran %d times inside cache window", lines)
	}

	// After the cache expires, the command runs again.
	rewindStatuslineCacheForTest(se, 2*time.Second)
	_ = cachedCustomStatusLine(se, cfg.Slots.Main)
	countRaw, err = os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(countRaw), "\n"); lines != 2 {
		t.Fatalf("statusline command ran %d times after cache rewind", lines)
	}

	left, _ := RenderStatusTexts(se, true, false, false, "")
	if !strings.Contains(left, "custom-status") || strings.Contains(StripANSI(left), "? for shortcuts") {
		t.Fatalf("footer should use custom statusline instead of default left text: %q", left)
	}

	// A later failure silently falls back to the default footer rather than
	// surfacing the command error or displaying indefinitely stale text.
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rewindStatuslineCacheForTest(se, 2*time.Second)
	if got := cachedCustomStatusLine(se, cfg.Slots.Main); got != "" {
		t.Fatalf("failing statusline should silently fall back, got %q", got)
	}
	left, _ = RenderStatusTexts(se, true, false, false, "")
	if !strings.Contains(StripANSI(left), "? for shortcuts") {
		t.Fatalf("footer should fall back to default left text, got %q", StripANSI(left))
	}
}
