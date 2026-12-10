package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
)

func TestParseCLIExtraFlags(t *testing.T) {
	base := t.TempDir()
	addDir1 := filepath.Join(base, "extra-one")
	addDir2 := filepath.Join(base, "extra-two")
	relativeAddDir := filepath.Join(base, "relative-extra")
	for _, dir := range []string{addDir1, addDir2, relativeAddDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mcpPath1 := filepath.Join(base, "mcp-one.json")
	mcpPath2 := filepath.Join(base, "mcp-two.json")
	if err := os.WriteFile(mcpPath1, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpPath2, []byte(`{"mcpServers":{"x":{"url":"http://example.com"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settingsPath1 := filepath.Join(base, "settings-one.json")
	settingsPath2 := filepath.Join(base, "settings-two.json")
	if err := os.WriteFile(settingsPath1, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath2, []byte(`{"model":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionID := "123e4567-e89b-42d3-a456-426614174000"
	cfg := &config.Config{Slots: config.SlotModels{Main: "main-model"}}
	opts, err := parseCLIArgs(cfg, []string{
		"--add-dir", addDir1,
		"--add-dir", addDir2,
		"--mcp-config", mcpPath1,
		"--mcp-config", mcpPath2,
		"--settings", settingsPath1,
		"--settings", settingsPath2,
		"--fallback-model", "fallback-model",
		"--verbose",
		"--session-id", sessionID,
		"--permission-prompt-tool", "mcp__permissions__decide",
	})
	if err != nil {
		t.Fatalf("parseCLIArgs extra flags failed: %v", err)
	}
	if len(cfg.AdditionalDirs) != 2 || cfg.AdditionalDirs[0] != addDir1 || cfg.AdditionalDirs[1] != addDir2 {
		t.Fatalf("unexpected AdditionalDirs: %+v", cfg.AdditionalDirs)
	}
	if len(cfg.MCPConfigPaths) != 2 || cfg.MCPConfigPaths[0] != mcpPath1 || cfg.MCPConfigPaths[1] != mcpPath2 {
		t.Fatalf("unexpected MCPConfigPaths: %+v", cfg.MCPConfigPaths)
	}
	if len(cfg.SettingsPaths) != 2 || cfg.SettingsPaths[0] != settingsPath1 || cfg.SettingsPaths[1] != settingsPath2 {
		t.Fatalf("unexpected SettingsPaths: %+v", cfg.SettingsPaths)
	}
	if cfg.FallbackModel != "fallback-model" || !cfg.Verbose || cfg.SessionIDOverride != sessionID || cfg.PermissionPromptTool != "mcp__permissions__decide" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if opts.sawPrintFlag {
		t.Fatal("no -p flag was supplied")
	}

	relativeCfg := &config.Config{Slots: config.SlotModels{Main: "main-model"}}
	if _, err := parseCLIArgs(relativeCfg, []string{"--cwd", base, "--add-dir", "relative-extra"}); err != nil {
		t.Fatalf("relative --add-dir parse failed: %v", err)
	}
	if len(relativeCfg.AdditionalDirs) != 1 || relativeCfg.AdditionalDirs[0] != relativeAddDir {
		t.Fatalf("relative --add-dir did not resolve against --cwd: %+v", relativeCfg.AdditionalDirs)
	}
}

func TestParseCLIExtraFlagErrors(t *testing.T) {
	base := t.TempDir()
	filePath := filepath.Join(base, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalidJSON := filepath.Join(base, "invalid.json")
	if err := os.WriteFile(invalidJSON, []byte(`{bad json`), 0o600); err != nil {
		t.Fatal(err)
	}
	validUUID := "123e4567-e89b-42d3-a456-426614174000"

	cases := []struct {
		name string
		args []string
	}{
		{"add dir missing", []string{"--add-dir", filepath.Join(base, "missing")}},
		{"add dir file", []string{"--add-dir", filePath}},
		{"mcp config missing", []string{"--mcp-config", filepath.Join(base, "missing.json")}},
		{"mcp config invalid", []string{"--mcp-config", invalidJSON}},
		{"mcp config directory", []string{"--mcp-config", base}},
		{"fallback equals main", []string{"--fallback-model", "main-model"}},
		{"session id malformed", []string{"--session-id", "not-a-uuid"}},
		{"session id with resume", []string{"--session-id", validUUID, "--resume", "existing"}},
		{"session id with continue", []string{"--session-id", validUUID, "--continue"}},
		{"permission tool malformed", []string{"--permission-prompt-tool", "permissions-decide"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Slots: config.SlotModels{Main: "main-model"}}
			if _, err := parseCLIArgs(cfg, tc.args); err == nil {
				t.Fatalf("expected parse error for %s", tc.name)
			}
		})
	}
}

func TestConfigCommandRoundTrip(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	pxsHome := filepath.Join(homeDir, ".pxs")
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", pxsHome)

	if err := os.MkdirAll(pxsHome, 0o700); err != nil {
		t.Fatal(err)
	}
	userSettings := filepath.Join(pxsHome, "settings.json")
	if err := os.WriteFile(userSettings, []byte(`{"unknown":{"keep":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}

	if code := runConfig(cfg, []string{"set", "permissions.defaultMode", "auto-edit"}); code != 0 {
		t.Fatalf("config set permissions.defaultMode exited %d", code)
	}
	var out string
	out = captureStdout(t, func() {
		if code := runConfig(cfg, []string{"get", "permissions.defaultMode"}); code != 0 {
			t.Fatalf("config get permissions.defaultMode exited %d", code)
		}
	})
	if strings.TrimSpace(out) != "auto-edit" {
		t.Fatalf("unexpected permissions.defaultMode value %q", out)
	}

	for _, kv := range [][2]string{
		{"env.FOO", "bar"},
		{"model", "claude-test"},
		{"outputStyle", "explanatory"},
		{"permissions.allow", `["Read"]`},
	} {
		if code := runConfig(cfg, []string{"set", kv[0], kv[1]}); code != 0 {
			t.Fatalf("config set %s exited %d", kv[0], code)
		}
	}
	out = captureStdout(t, func() {
		if code := runConfig(cfg, []string{"get", "permissions.allow"}); code != 0 {
			t.Fatalf("config get permissions.allow exited %d", code)
		}
	})
	if strings.TrimSpace(out) != `["Read"]` {
		t.Fatalf("JSON value was not preserved, got %q", out)
	}

	out = captureStdout(t, func() {
		if code := runConfig(cfg, []string{"list"}); code != 0 {
			t.Fatalf("config list exited %d", code)
		}
	})
	for _, want := range []string{"permissions.defaultMode=auto-edit", "env.FOO=bar", "model=claude-test", "outputStyle=explanatory", "unknown.keep=true"} {
		if !strings.Contains(out, want) {
			t.Fatalf("config list missing %q:\n%s", want, out)
		}
	}

	raw, err := os.ReadFile(userSettings)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	unknown, ok := doc["unknown"].(map[string]any)
	if !ok || unknown["keep"] != true {
		t.Fatalf("unknown keys were not preserved: %s", raw)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(userSettings); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("user settings should be 0600, mode=%v err=%v", st.Mode().Perm(), err)
		}
	}

	if code := runConfig(cfg, []string{"unset", "env.FOO"}); code != 0 {
		t.Fatalf("config unset env.FOO exited %d", code)
	}
	if code := runConfig(cfg, []string{"get", "env.FOO"}); code == 0 {
		t.Fatal("get unset env.FOO should fail")
	}
	if code := runConfig(cfg, []string{"unset", "env.FOO"}); code == 0 {
		t.Fatal("unset missing env.FOO should fail")
	}

	if code := runConfig(cfg, []string{"set", "project.only", "true", "--scope", "project"}); code != 0 {
		t.Fatalf("project config set exited %d", code)
	}
	projectSettings := filepath.Join(workDir, ".pxs", "settings.json")
	if _, err := os.Stat(projectSettings); err != nil {
		t.Fatalf("project settings not written: %v", err)
	}
	out = captureStdout(t, func() {
		if code := runConfig(cfg, []string{"get", "project.only", "--scope=project"}); code != 0 {
			t.Fatalf("project config get exited %d", code)
		}
	})
	if strings.TrimSpace(out) != "true" {
		t.Fatalf("unexpected project value %q", out)
	}
	if code := runConfig(cfg, []string{"list", "--scope", "invalid"}); code == 0 {
		t.Fatal("invalid scope should fail")
	}
}

func TestLogoutRemovesSavedCredentials(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	pxsHome := filepath.Join(homeDir, ".pxs")
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", pxsHome)

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveCredentials(cfg.DataDir, config.Credentials{APIKey: "sk-logout-test"}); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if code := runLogout(cfg); code != 0 {
			t.Fatalf("logout exited %d", code)
		}
	})
	if !strings.Contains(out, "removed") {
		t.Fatalf("unexpected logout output %q", out)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "credentials.json")); !os.IsNotExist(err) {
		t.Fatalf("credentials.json still exists or unexpected stat error: %v", err)
	}
}

func buildUpdateArchiveForTest(t *testing.T, binary []byte) (string, []byte) {
	t.Helper()
	osName := updateGOOS
	arch := updateGOARCH
	version := "9.9.9"
	if osName == "windows" {
		name := "pxs_" + version + "_" + osName + "_" + arch + ".zip"
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("pxs.exe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(binary); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return name, buf.Bytes()
	}

	name := "pxs_" + version + "_" + osName + "_" + arch + ".tar.gz"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "pxs", Mode: 0o755, Size: int64(len(binary))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return name, buf.Bytes()
}

func TestUpdateCheckAndInstallAgainstFakeGitHub(t *testing.T) {
	newBinary := []byte("fake new pxs binary")
	archiveName, archive := buildUpdateArchiveForTest(t, newBinary)
	sum := sha256.Sum256(archive)
	checksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRelease := func() {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"tag_name":"v9.9.9","assets":[{"name":"checksums.txt","browser_download_url":%q},{"name":%q,"browser_download_url":%q}]}`,
				srv.URL+"/download/checksums.txt", archiveName, srv.URL+"/download/"+archiveName)
		}
		switch r.URL.Path {
		case "/repos/test/repo/releases/latest", "/repos/test/repo/releases/tags/v9.9.9":
			writeRelease()
		case "/download/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/download/" + archiveName:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("PXS_REPO", "test/repo")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	tmp := t.TempDir()
	exeName := "pxs"
	if updateGOOS == "windows" {
		exeName = "pxs.exe"
	}
	exePath := filepath.Join(tmp, exeName)
	if err := os.WriteFile(exePath, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	oldAPIBase := updateGitHubAPIBaseURL
	oldExecutablePath := updateExecutablePath
	oldClient := updateHTTPClient
	defer func() {
		updateGitHubAPIBaseURL = oldAPIBase
		updateExecutablePath = oldExecutablePath
		updateHTTPClient = oldClient
	}()
	updateGitHubAPIBaseURL = srv.URL
	updateExecutablePath = func() (string, error) { return exePath, nil }
	updateHTTPClient = srv.Client()

	out := captureStdout(t, func() {
		if code := runUpdate(nil, []string{"--check"}); code != 0 {
			t.Fatalf("update --check exited %d", code)
		}
	})
	if !strings.Contains(out, "Update available") || !strings.Contains(out, "9.9.9") {
		t.Fatalf("unexpected update --check output %q", out)
	}
	out = captureStdout(t, func() {
		if code := runUpdate(nil, []string{"--check", "--version", "9.9.9"}); code != 0 {
			t.Fatalf("update --check --version exited %d", code)
		}
	})
	if !strings.Contains(out, "Update available") {
		t.Fatalf("unexpected tagged update --check output %q", out)
	}
	current, err := os.ReadFile(exePath)
	if err != nil || string(current) != "old binary" {
		t.Fatalf("--check modified executable: data=%q err=%v", string(current), err)
	}

	out = captureStdout(t, func() {
		if code := runUpdate(nil, nil); code != 0 {
			t.Fatalf("update install exited %d", code)
		}
	})
	if !strings.Contains(out, "Updated pxs to 9.9.9") {
		t.Fatalf("unexpected update output %q", out)
	}
	updated, err := os.ReadFile(exePath)
	if err != nil || !bytes.Equal(updated, newBinary) {
		t.Fatalf("updated executable mismatch: data=%q err=%v", string(updated), err)
	}
}

func TestCompletionScriptsContainSubcommandsAndFlags(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		script, err := completionScript(shell)
		if err != nil {
			t.Fatalf("completionScript(%s): %v", shell, err)
		}
		for _, want := range []string{"login", "logout", "config", "update", "completion", "--add-dir", "--mcp-config", "--permission-prompt-tool"} {
			if !strings.Contains(script, want) {
				t.Fatalf("%s completion missing %q", shell, want)
			}
		}
	}
	if _, err := completionScript("tcsh"); err == nil {
		t.Fatal("unknown shell should fail")
	}
}

func TestPermissionPromptDecisionParsing(t *testing.T) {
	cases := []struct {
		text string
		want ir.ApprovalDecision
	}{
		{`{"behavior":"allow"}`, ir.ApprovalAllowOnce},
		{`{"behavior":"allow","message":"safe read"}`, ir.ApprovalAllowOnce},
		{`{"behavior":"deny","message":"unsafe"}`, ir.ApprovalDeny},
		{`{"behavior":"ask"}`, ir.ApprovalDeny},
		{`not json`, ir.ApprovalDeny},
		{`{}`, ir.ApprovalDeny},
	}
	for _, tc := range cases {
		if got := permissionPromptDecisionFromText(tc.text); got != tc.want {
			t.Fatalf("permissionPromptDecisionFromText(%q)=%v, want %v", tc.text, got, tc.want)
		}
	}
}
