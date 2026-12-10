package tui

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
)

func newExtraCommandTestSession(t *testing.T, configure func(cfg *config.Config, workDir string)) (*engine.SessionEngine, *config.Config, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PXS_HOME", filepath.Join(home, ".pxs"))

	workDir := t.TempDir()
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if configure != nil {
		configure(cfg, workDir)
	}
	se, err := engine.NewSessionEngine(cfg, engine.Options{Title: "extra command test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = se.Close() })
	return se, cfg, workDir
}

func joinPlainLines(lines []string) string {
	return StripANSI(strings.Join(lines, "\n"))
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestExtraSlashCommandsAppearInAutocomplete(t *testing.T) {
	for _, command := range []string{
		"/status", "/config", "/permissions", "/hooks", "/agents",
		"/add-dir", "/export", "/output-style", "/statusline", "/logout",
	} {
		query := strings.TrimPrefix(command, "/")
		items := FilterSlashCommands(query)
		found := false
		for _, item := range items {
			if item.Value == command && item.Description != "" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s missing from slash autocomplete: %+v", command, items)
		}
		meta, hasArg := findSlashCmd(command, nil)
		if meta.Name != command {
			t.Fatalf("findSlashCmd(%s) = %+v, hasArg=%v", command, meta, hasArg)
		}
	}
}

func TestStatusSlashLinesReportSessionRuntimeState(t *testing.T) {
	extraDir := t.TempDir()
	se, cfg, workDir := newExtraCommandTestSession(t, func(cfg *config.Config, _ string) {
		cfg.AdditionalDirs = []string{extraDir}
		cfg.Slots.Fast = "fast-model"
		cfg.Slots.Main = "main-model"
		cfg.Slots.Plan = "plan-model"
		cfg.ReasoningEffort = "high"
		cfg.Sandbox = true
		cfg.PermissionMode = config.PermAutoEdit
	})
	_ = cfg

	out := joinPlainLines(statusSlashLines(se))
	for _, want := range []string{
		"Version", "Session", workDir, extraDir, "auto-edit",
		"fast-model", "main-model", "plan-model", "high", "Sandbox         : on",
		"MCP servers     : (none connected)", "Last balance    : unknown",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("/status output missing %q:\n%s", want, out)
		}
	}
}

func TestConfigSlashLinesMaskSecretsAndListSettingsFiles(t *testing.T) {
	secret := "sk-testsecret123456"
	token := "super-token-secret"
	var projectSettings string
	var customSettings string
	se, _, workDir := newExtraCommandTestSession(t, func(cfg *config.Config, workDir string) {
		cfg.APIKey = secret
		cfg.Env = map[string]string{"API_TOKEN": token, "PLAIN_VALUE": "visible"}
		cfg.OutputStyle = "explanatory"
		cfg.StatusLine = &config.StatusLineConfig{Type: "command", Command: "printf status", Padding: 1}
		projectSettings = filepath.Join(workDir, ".pxs", "settings.json")
		customSettings = filepath.Join(workDir, "custom-settings.json")
		if err := os.MkdirAll(filepath.Dir(projectSettings), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(projectSettings, []byte(`{"env":{"PLAIN_VALUE":"visible"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customSettings, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg.SettingsPaths = []string{customSettings}
	})
	_ = workDir

	out := joinPlainLines(configDumpLines(se))
	if strings.Contains(out, secret) || strings.Contains(out, token) {
		t.Fatalf("/config leaked a secret:\n%s", out)
	}
	for _, want := range []string{
		`"api_key": "sk-***3456"`,
		`"output_style": "explanatory"`,
		`"type": "command"`,
		`"PLAIN_VALUE": "visible"`,
		filepath.Base(projectSettings),
		filepath.Base(customSettings),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("/config output missing %q:\n%s", want, out)
		}
	}
}

func TestPermissionsSlashLinesListAndAddSessionRules(t *testing.T) {
	se, _, _ := newExtraCommandTestSession(t, nil)

	out := joinPlainLines(permissionsSlashLines(se, "allow Bash(go test:*)"))
	if !strings.Contains(out, "Added session allow rule: Bash(go test:*)") {
		t.Fatalf("unexpected allow output: %s", out)
	}
	out = joinPlainLines(permissionsSlashLines(se, "deny Bash(rm -rf:*)"))
	if !strings.Contains(out, "Added session deny rule: Bash(rm -rf:*)") {
		t.Fatalf("unexpected deny output: %s", out)
	}
	out = joinPlainLines(permissionsSlashLines(se, "ask Edit(src/**)"))
	if strings.Contains(out, "Usage:") {
		t.Fatalf("unexpected ask output: %s", out)
	}

	allow, ask, deny := se.Policy.Rules()
	if !containsString(allow, "Bash(go test:*)") || !containsString(deny, "Bash(rm -rf:*)") {
		t.Fatalf("session allow/deny rules not recorded: allow=%v deny=%v", allow, deny)
	}
	if len(ask) > 0 && !containsString(ask, "Edit(src/**)") {
		t.Fatalf("ask rule mismatch: %v", ask)
	}

	listed := joinPlainLines(permissionsSlashLines(se, ""))
	for _, want := range []string{"allow:", "ask:", "deny:", "Bash(go test:*)", "Bash(rm -rf:*)"} {
		if !strings.Contains(listed, want) {
			t.Fatalf("/permissions list missing %q:\n%s", want, listed)
		}
	}
	if got := joinPlainLines(permissionsSlashLines(se, "allow")); !strings.Contains(got, "Usage: /permissions") {
		t.Fatalf("missing-rule usage output = %q", got)
	}
}

func TestHooksSlashLinesSummarizeHookCounts(t *testing.T) {
	se, _, _ := newExtraCommandTestSession(t, func(_ *config.Config, workDir string) {
		settingsDir := filepath.Join(workDir, ".pxs")
		if err := os.MkdirAll(settingsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		settings := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"echo prompt"}]}],"SessionEnd":[{"hooks":[{"type":"command","command":"echo end"}]}]}}`
		if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(settings), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	out := joinPlainLines(hooksSlashLines(se))
	if !strings.Contains(out, "UserPromptSubmit") || !strings.Contains(out, "1 command(s)") {
		t.Fatalf("/hooks output missing UserPromptSubmit count:\n%s", out)
	}
	if !strings.Contains(out, "SessionEnd") {
		t.Fatalf("/hooks output missing SessionEnd count:\n%s", out)
	}
}

func TestAgentsSlashLinesListBuiltinsAndCustomAgents(t *testing.T) {
	se, _, _ := newExtraCommandTestSession(t, func(_ *config.Config, workDir string) {
		agentsDir := filepath.Join(workDir, ".pxs", "agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		agent := "---\nname: reviewer\ndescription: Careful review agent\ntools: Read, Grep\nmodel: opus\n---\nReview carefully."
		if err := os.WriteFile(filepath.Join(agentsDir, "reviewer.md"), []byte(agent), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	out := joinPlainLines(agentsSlashLines(se))
	for _, want := range []string{"Explore", "Plan", "Fork", "reviewer", "Careful review agent", "Read, Grep", "opus", "reviewer.md"} {
		if !strings.Contains(out, want) {
			t.Fatalf("/agents output missing %q:\n%s", want, out)
		}
	}
}

func TestAddDirSlashLinesUsesSessionEngineWorkDirAPI(t *testing.T) {
	extraDir := t.TempDir()
	se, cfg, _ := newExtraCommandTestSession(t, nil)
	out := joinPlainLines(addDirSlashLines(se, extraDir))
	if !strings.Contains(out, "Additional working directory added") {
		t.Fatalf("unexpected /add-dir output: %s", out)
	}
	if !containsString(cfg.AdditionalDirs, extraDir) {
		t.Fatalf("cfg.AdditionalDirs does not contain %s: %v", extraDir, cfg.AdditionalDirs)
	}
	if !containsString(se.Policy.WorkDirs(), extraDir) {
		t.Fatalf("policy work dirs do not contain %s: %v", extraDir, se.Policy.WorkDirs())
	}
	if got := joinPlainLines(addDirSlashLines(se, "")); !strings.Contains(got, "Usage: /add-dir") {
		t.Fatalf("empty /add-dir output = %q", got)
	}
}

func TestOutputStyleSlashLinesListAndSetSessionStyle(t *testing.T) {
	se, cfg, _ := newExtraCommandTestSession(t, func(_ *config.Config, workDir string) {
		stylesDir := filepath.Join(workDir, ".pxs", "output-styles")
		if err := os.MkdirAll(stylesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		style := "---\nname: concise\ndescription: Short answers\n---\nBe concise."
		if err := os.WriteFile(filepath.Join(stylesDir, "concise.md"), []byte(style), 0o644); err != nil {
			t.Fatal(err)
		}
	})

	listed := joinPlainLines(outputStyleSlashLines(se, ""))
	for _, want := range []string{"default", "explanatory", "learning", "concise", "Short answers"} {
		if !strings.Contains(listed, want) {
			t.Fatalf("/output-style list missing %q:\n%s", want, listed)
		}
	}
	out := joinPlainLines(outputStyleSlashLines(se, "CONCISE"))
	if !strings.Contains(out, "Output style set to concise") || cfg.OutputStyle != "concise" {
		t.Fatalf("/output-style did not set canonical concise style: out=%q cfg=%q", out, cfg.OutputStyle)
	}
}

func TestStatuslineSlashLinesShowSetAndDisableSessionCommand(t *testing.T) {
	se, cfg, _ := newExtraCommandTestSession(t, nil)
	if out := joinPlainLines(statuslineSlashLines(se, "")); !strings.Contains(out, "default") {
		t.Fatalf("default /statusline output = %q", out)
	}
	out := joinPlainLines(statuslineSlashLines(se, "printf ready"))
	if !strings.Contains(out, "printf ready") {
		t.Fatalf("set /statusline output = %q", out)
	}
	if cfg.StatusLine == nil || cfg.StatusLine.Type != "command" || cfg.StatusLine.Command != "printf ready" {
		t.Fatalf("unexpected status line config: %+v", cfg.StatusLine)
	}
	out = joinPlainLines(statuslineSlashLines(se, "off"))
	if !strings.Contains(out, "disabled") || cfg.StatusLine != nil {
		t.Fatalf("/statusline off output=%q cfg=%+v", out, cfg.StatusLine)
	}
}

func TestExportConversationMarkdownIncludesRolesAndToolSummaries(t *testing.T) {
	se, _, workDir := newExtraCommandTestSession(t, nil)
	user := ir.NewUserText("u1", "please inspect foo.go")
	assistant := ir.Message{
		ID:   "a1",
		Role: ir.RoleAssistant,
		Content: []ir.ContentBlock{
			ir.TextBlock("I will read the file."),
			ir.ToolUse("tu1", "Read", json.RawMessage(`{"file_path":"foo.go"}`)),
		},
		CreatedAt: time.Now().UTC(),
	}
	toolResult := ir.Message{
		ID:        "u2",
		Role:      ir.RoleUser,
		Content:   []ir.ContentBlock{ir.ToolResult("tu1", "file contents", false)},
		CreatedAt: time.Now().UTC(),
	}
	for _, msg := range []ir.Message{user, assistant, toolResult} {
		if _, err := se.Store.Append(se.SessionID(), store.Entry{Kind: ir.EntryMessage, Message: &msg}); err != nil {
			t.Fatal(err)
		}
	}

	outPath, err := exportConversationMarkdown(se, "analysis export.md")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(outPath) != filepath.Clean(workDir) {
		t.Fatalf("relative export path should resolve in workdir: %s (workdir %s)", outPath, workDir)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, want := range []string{"## User", "please inspect foo.go", "## Assistant", "I will read the file.", "**Tool call:** `Read(foo.go)`", "**Tool result (completed):**"} {
		if !strings.Contains(doc, want) {
			t.Fatalf("export missing %q:\n%s", want, doc)
		}
	}

	defaultPath, err := exportConversationMarkdown(se, "")
	if err != nil {
		t.Fatal(err)
	}
	wantBase := "pxs-export-" + se.SessionID() + ".md"
	if filepath.Base(defaultPath) != wantBase {
		t.Fatalf("default export base = %q, want %q", filepath.Base(defaultPath), wantBase)
	}
}

func TestLogoutSlashLinesRemoveCredentials(t *testing.T) {
	se, cfg, _ := newExtraCommandTestSession(t, nil)
	if err := config.SaveCredentials(cfg.DataDir, config.Credentials{APIKey: "sk-logout-test", BaseURL: cfg.BaseURL}); err != nil {
		t.Fatal(err)
	}
	credPath := filepath.Join(cfg.DataDir, "credentials.json")
	if _, err := os.Stat(credPath); err != nil {
		t.Fatalf("credential fixture missing: %v", err)
	}
	out := joinPlainLines(logoutSlashLines(se))
	if !strings.Contains(out, "/login") {
		t.Fatalf("/logout output should mention /login: %s", out)
	}
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("credentials still exist after /logout: err=%v", err)
	}
}

func TestExtraCommandsDispatchThroughTTYHandler(t *testing.T) {
	se, _, _ := newExtraCommandTestSession(t, nil)
	var buf bytes.Buffer
	renderer := NewInlineRenderer(&buf, 100, 24)
	if quit := handleSlashCommandTTY(se, "/status", renderer, nil, nil, 0, nil); quit {
		t.Fatal("/status should not quit")
	}
	if quit := handleSlashCommandTTY(se, "/agents", renderer, nil, nil, 0, nil); quit {
		t.Fatal("/agents should not quit")
	}
	out := StripANSI(buf.String())
	if !strings.Contains(out, "Session") || !strings.Contains(out, "Subagents:") {
		t.Fatalf("TTY dispatch output missing /status or /agents:\n%s", out)
	}
}
