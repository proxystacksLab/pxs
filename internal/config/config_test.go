package config

import (
	"os"
	"path/filepath"
	"testing"
)

func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"PROXYSTACKS_BASE_URL",
		"PXS_BASE_URL",
		"ANTHROPIC_BASE_URL",
		"OPENAI_BASE_URL",
		"PROXYSTACKS_API_KEY",
		"PXS_API_KEY",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_API_KEY",
		"PXS_PRESET",
		"PXS_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL",
		"PXS_SANDBOX",
		"PXS_EFFORT",
		"PXS_REASONING_EFFORT",
	} {
		t.Setenv(k, "")
	}
}

func writeTestConfigAndCreds(t *testing.T, dir, configJSON, credsJSON string) {
	t.Helper()
	if configJSON != "" {
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if credsJSON != "" {
		if err := os.WriteFile(filepath.Join(dir, "credentials.json"), []byte(credsJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUserHomeDirPrecedence(t *testing.T) {
	shellHome := t.TempDir()
	profileHome := t.TempDir()
	pxsHome := t.TempDir()
	t.Setenv("HOME", shellHome)
	t.Setenv("USERPROFILE", profileHome)
	t.Setenv("PXS_HOME", pxsHome)

	home, err := UserHomeDir()
	if err != nil || home != shellHome {
		t.Fatalf("expected HOME %q to take precedence over USERPROFILE, got %q err=%v", shellHome, home, err)
	}
	dataDir, err := HomeDataDir()
	if err != nil || dataDir != pxsHome {
		t.Fatalf("expected PXS_HOME data dir %q, got %q err=%v", pxsHome, dataDir, err)
	}

	t.Setenv("PXS_HOME", "")
	dataDir, err = HomeDataDir()
	wantDataDir := filepath.Join(shellHome, AppDirName)
	if err != nil || dataDir != wantDataDir {
		t.Fatalf("expected HOME-derived data dir %q, got %q err=%v", wantDataDir, dataDir, err)
	}

	t.Setenv("HOME", "")
	wantHome, wantErr := os.UserHomeDir()
	home, err = UserHomeDir()
	if home != wantHome || (err == nil) != (wantErr == nil) {
		t.Fatalf("expected empty HOME to fall back to os.UserHomeDir (%q, err=%v), got (%q, err=%v)", wantHome, wantErr, home, err)
	}
}

func TestCredentialsNotClobberedByAmbientThirdPartyEnv(t *testing.T) {
	clearProviderEnv(t)
	homeDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)

	writeTestConfigAndCreds(
		t,
		homeDir,
		`{"base_url": "https://gateway.example.com/v1", "wire_protocol": "openai"}`,
		`{"api_key": "cred-key-123", "base_url": "https://gateway.example.com/v1"}`,
	)

	t.Setenv("OPENAI_API_KEY", "sk-other-openai-key")
	t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.APIKey != "cred-key-123" {
		t.Fatalf("expected APIKey %q, got %q", "cred-key-123", cfg.APIKey)
	}
	if cfg.BaseURL != "https://gateway.example.com/v1" {
		t.Fatalf("expected BaseURL %q, got %q", "https://gateway.example.com/v1", cfg.BaseURL)
	}
}

func TestExplicitProxyStacksEnvOverridesCredentials(t *testing.T) {
	clearProviderEnv(t)
	homeDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)

	writeTestConfigAndCreds(
		t,
		homeDir,
		`{"base_url": "https://gateway.example.com/v1", "wire_protocol": "openai"}`,
		`{"api_key": "cred-key-123", "base_url": "https://gateway.example.com/v1"}`,
	)

	t.Setenv("PROXYSTACKS_API_KEY", "ps-override")
	t.Setenv("PROXYSTACKS_BASE_URL", "https://override.example.com/")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.APIKey != "ps-override" {
		t.Fatalf("expected APIKey %q, got %q", "ps-override", cfg.APIKey)
	}
	if cfg.BaseURL != "https://override.example.com" {
		t.Fatalf("expected BaseURL %q, got %q", "https://override.example.com", cfg.BaseURL)
	}
}

func TestAmbientEnvFallbackWhenNoCredentials(t *testing.T) {
	clearProviderEnv(t)
	homeDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)
	t.Setenv("OPENAI_API_KEY", "sk-fallback")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.APIKey != "sk-fallback" {
		t.Fatalf("expected fallback APIKey %q, got %q", "sk-fallback", cfg.APIKey)
	}
}

func TestNormalizeEffort(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"auto", "", true},
		{"off", "off", true},
		{"none", "off", true},
		{"disable", "off", true},
		{"disabled", "off", true},
		{"low", "low", true},
		{"MEDIUM", "medium", true},
		{" high ", "high", true},
		{"max", "max", true},
		{"ultra", "", false},
	}
	for _, tt := range tests {
		got, ok := NormalizeEffort(tt.in)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("NormalizeEffort(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestSandboxAndEffortEnvOverrides(t *testing.T) {
	clearProviderEnv(t)
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)
	t.Setenv("PXS_SANDBOX", "true")
	t.Setenv("PXS_EFFORT", "MAX")

	cfg, err := Load(workDir)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.Sandbox {
		t.Fatal("expected PXS_SANDBOX=true to enable sandbox")
	}
	if cfg.ReasoningEffort != "max" {
		t.Fatalf("expected normalized effort max, got %q", cfg.ReasoningEffort)
	}
}

func TestReasoningEffortAliasEnv(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("PXS_HOME", t.TempDir())
	t.Setenv("PXS_REASONING_EFFORT", "disabled")

	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.ReasoningEffort != "off" {
		t.Fatalf("expected PXS_REASONING_EFFORT disabled to normalize to off, got %q", cfg.ReasoningEffort)
	}
}

func TestSettingsFilesLoadSandboxAndEffort(t *testing.T) {
	clearProviderEnv(t)
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)

	if err := os.WriteFile(filepath.Join(homeDir, "settings.json"), []byte(`{"sandbox": false, "reasoning_effort": "low"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	projectSettingsDir := filepath.Join(workDir, ".pxs")
	if err := os.MkdirAll(projectSettingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectSettingsDir, "settings.json"), []byte(`{"sandbox": {"enabled": true}, "reasoning_effort": "medium"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectSettingsDir, "settings.local.json"), []byte(`{"sandbox": false}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(workDir)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Sandbox {
		t.Fatal("expected local project settings.json sandbox=false to override project and user settings")
	}
	if cfg.ReasoningEffort != "medium" {
		t.Fatalf("expected project settings effort medium, got %q", cfg.ReasoningEffort)
	}
}

func TestInvalidSettingsEffortFallsBackToEmpty(t *testing.T) {
	clearProviderEnv(t)
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("PXS_HOME", homeDir)

	projectSettingsDir := filepath.Join(workDir, ".pxs")
	if err := os.MkdirAll(projectSettingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectSettingsDir, "settings.json"), []byte(`{"reasoning_effort": "ultra"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(workDir)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.ReasoningEffort != "" {
		t.Fatalf("expected invalid effort to fall back to empty, got %q", cfg.ReasoningEffort)
	}
}

func TestRemoveCredentials(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	dataDir := t.TempDir()
	t.Setenv("PXS_HOME", dataDir)

	if err := RemoveCredentials(); err != nil {
		t.Fatalf("RemoveCredentials with no file should be nil, got %v", err)
	}
	if err := SaveCredentials(dataDir, Credentials{APIKey: "sk-test"}); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	credPath := filepath.Join(dataDir, "credentials.json")
	if _, err := os.Stat(credPath); err != nil {
		t.Fatalf("expected credentials file at %s: %v", credPath, err)
	}
	if err := RemoveCredentials(); err != nil {
		t.Fatalf("RemoveCredentials: %v", err)
	}
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("expected credentials file to be removed, stat err=%v", err)
	}
	if err := RemoveCredentials(); err != nil {
		t.Fatalf("RemoveCredentials after removal should remain nil, got %v", err)
	}
}
