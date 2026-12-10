package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var (
	Version = "0.1.0"
	Commit  = "dev"
)

const (
	DefaultGatewayBaseURL = "https://proxystacks.com"
	AppDirName            = ".pxs"
)

type PermissionMode string

const (
	PermDefault  PermissionMode = "default"
	PermAutoEdit PermissionMode = "auto-edit"
	PermPlanOnly PermissionMode = "plan"
	PermYolo     PermissionMode = "yolo"
)

// NormalizePermissionMode maps canonical names and user-friendly aliases (like "bypass")
// onto supported PermissionMode constants.
func NormalizePermissionMode(s string) (PermissionMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "default":
		return PermDefault, true
	case "auto-edit", "autoedit", "accept-edits", "acceptedits":
		return PermAutoEdit, true
	case "plan", "plan-only":
		return PermPlanOnly, true
	case "bypass", "bypass-permissions", "bypasspermissions", "yolo":
		return PermYolo, true
	default:
		return PermissionMode(s), false
	}
}

func NormalizeEffort(s string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(s))
	switch v {
	case "", "auto":
		return "", true
	case "off", "none", "disable", "disabled":
		return "off", true
	case "low", "medium", "high", "max":
		return v, true
	default:
		return "", false
	}
}

// SlotModels maps the 3-slot mental model (Haiku / Sonnet / Opus)
// onto ProxyStacks's multi-provider model catalog.
type SlotModels struct {
	Fast string `json:"fast"` // Subagent search, compaction, title gen
	Main string `json:"main"` // Primary code reading/editing loop
	Plan string `json:"plan"` // Architecture planning & hard debugging
}

var BuiltinPresets = map[string]SlotModels{
	"hybrid": {
		Fast: "deepseek-v4.1-flash",
		Main: "claude-sonnet-4-6",
		Plan: "claude-opus-4-6",
	},
	"flagship": {
		Fast: "claude-haiku-4-5-20251001",
		Main: "claude-sonnet-4-6",
		Plan: "claude-opus-4-7",
	},
	"codex-hybrid": {
		Fast: "deepseek-v4.1-flash",
		Main: "gpt-5.2-codex",
		Plan: "gpt-5.3-codex",
	},
	"turbo-cn": {
		Fast: "deepseek-v4.1-flash",
		Main: "qwen3-coder-plus",
		Plan: "deepseek-v4",
	},
}

type Credentials struct {
	APIKey      string `json:"api_key"`
	BaseURL     string `json:"base_url,omitempty"`
	AccountID   string `json:"account_id,omitempty"`
	ReferralUID string `json:"referral_uid,omitempty"`
}

type StatusLineConfig struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Padding int    `json:"padding,omitempty"`
}

type Config struct {
	BaseURL         string         `json:"base_url"`
	APIKey          string         `json:"-"`
	WireProtocol    string         `json:"wire_protocol"` // "auto" | "anthropic" | "openai"
	Preset          string         `json:"preset"`        // "hybrid" | "flagship" | "codex-hybrid" | "turbo-cn"
	Slots           SlotModels     `json:"slots"`
	PermissionMode  PermissionMode `json:"permission_mode"`
	AutoCompact     bool           `json:"auto_compact"`
	MaxTurns        int            `json:"max_turns"`
	Sandbox         bool           `json:"sandbox,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	JSONSchema      string         `json:"-"`
	ReferralUID     string         `json:"referral_uid,omitempty"`
	DataDir         string         `json:"-"`
	WorkDir         string         `json:"-"`
	Theme           string         `json:"theme,omitempty"`

	// Per-invocation CLI/settings values (never persisted to config.json; Env may contain secrets).
	AdditionalDirs       []string          `json:"-"`
	FallbackModel        string            `json:"-"`
	Verbose              bool              `json:"-"`
	Debug                bool              `json:"-"`
	DebugFilter          string            `json:"-"`
	SessionIDOverride    string            `json:"-"`
	ForkSession          bool              `json:"-"`
	AgentName            string            `json:"-"`
	SystemPromptOverride string            `json:"-"`
	ToolsWhitelist       []string          `json:"-"`
	ToolsFilterSet       bool              `json:"-"`
	PermissionPromptTool string            `json:"-"`
	MCPConfigPaths       []string          `json:"-"`
	SettingsPaths        []string          `json:"-"`
	OutputStyle          string            `json:"-"`
	StatusLine           *StatusLineConfig `json:"-"`
	Env                  map[string]string `json:"-"`

	AllowedTools       []string `json:"-"`
	DisallowedTools    []string `json:"-"`
	AppendSystemPrompt string   `json:"-"`
}

func UserHomeDir() (string, error) {
	if home := os.Getenv("HOME"); home != "" {
		return home, nil
	}
	return os.UserHomeDir()
}

func HomeDataDir() (string, error) {
	if custom := os.Getenv("PXS_HOME"); custom != "" {
		return custom, nil
	}
	home, err := UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, AppDirName), nil
}

func Default(workDir string) (*Config, error) {
	dataDir, err := HomeDataDir()
	if err != nil {
		return nil, err
	}
	if workDir == "" {
		workDir, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	slots := BuiltinPresets["hybrid"]
	return &Config{
		BaseURL:        DefaultGatewayBaseURL,
		WireProtocol:   "auto",
		Preset:         "hybrid",
		Slots:          slots,
		PermissionMode: PermDefault,
		AutoCompact:    true,
		MaxTurns:       80,
		DataDir:        dataDir,
		WorkDir:        workDir,
	}, nil
}

func Load(workDir string) (*Config, error) {
	cfg, err := Default(workDir)
	if err != nil {
		return nil, err
	}

	hasConfiguredURL := false

	// 1. Load ~/.pxs/config.json if present
	cfgPath := filepath.Join(cfg.DataDir, "config.json")
	if raw, err := os.ReadFile(cfgPath); err == nil {
		var rawMeta struct {
			BaseURL string `json:"base_url"`
			APIKey  string `json:"api_key"`
		}
		if json.Unmarshal(raw, &rawMeta) == nil {
			if strings.TrimSpace(rawMeta.BaseURL) != "" {
				hasConfiguredURL = true
			}
			if strings.TrimSpace(rawMeta.APIKey) != "" {
				cfg.APIKey = strings.TrimSpace(rawMeta.APIKey)
			}
		}
		_ = json.Unmarshal(raw, cfg)
		if p, ok := BuiltinPresets[cfg.Preset]; ok {
			if cfg.Slots.Fast == "" {
				cfg.Slots.Fast = p.Fast
			}
			if cfg.Slots.Main == "" {
				cfg.Slots.Main = p.Main
			}
			if cfg.Slots.Plan == "" {
				cfg.Slots.Plan = p.Plan
			}
		}
	}

	// 2. Load ~/.pxs/credentials.json
	credPath := filepath.Join(cfg.DataDir, "credentials.json")
	if raw, err := os.ReadFile(credPath); err == nil {
		var cred Credentials
		if json.Unmarshal(raw, &cred) == nil {
			if cred.APIKey != "" {
				cfg.APIKey = cred.APIKey
			}
			if cred.BaseURL != "" {
				cfg.BaseURL = cred.BaseURL
				hasConfiguredURL = true
			}
			if cred.ReferralUID != "" {
				cfg.ReferralUID = cred.ReferralUID
			}
		}
	}

	for _, settingsPath := range []string{
		filepath.Join(cfg.DataDir, "settings.json"),
		filepath.Join(cfg.WorkDir, AppDirName, "settings.json"),
		filepath.Join(cfg.WorkDir, AppDirName, "settings.local.json"),
	} {
		sandbox, effort := readSettingsOverrides(settingsPath)
		if sandbox != nil {
			cfg.Sandbox = *sandbox
		}
		if effort != nil {
			cfg.ReasoningEffort = *effort
		}
	}

	// 3. Environment variable overrides:
	// Dedicated ProxyStacks vars always take precedence, while ambient third-party
	// vars (OPENAI_*, ANTHROPIC_*) only act as fallback when pxs has no configured value.
	if v := firstNonEmptyEnv("PROXYSTACKS_BASE_URL", "PXS_BASE_URL"); v != "" {
		cfg.BaseURL = strings.TrimRight(v, "/")
	} else if !hasConfiguredURL {
		if v := firstNonEmptyEnv("ANTHROPIC_BASE_URL", "OPENAI_BASE_URL"); v != "" {
			cfg.BaseURL = strings.TrimRight(v, "/")
		}
	}
	if v := firstNonEmptyEnv("PROXYSTACKS_API_KEY", "PXS_API_KEY"); v != "" {
		cfg.APIKey = v
	} else if cfg.APIKey == "" {
		if v := firstNonEmptyEnv("ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY"); v != "" {
			cfg.APIKey = v
		}
	}
	if v := os.Getenv("PXS_PRESET"); v != "" {
		cfg.ApplyPreset(v)
	}
	if v := os.Getenv("PXS_MODEL"); v != "" {
		cfg.Slots.Main = v
	}
	if v := os.Getenv("ANTHROPIC_DEFAULT_HAIKU_MODEL"); v != "" {
		cfg.Slots.Fast = v
	}
	if v := os.Getenv("ANTHROPIC_DEFAULT_SONNET_MODEL"); v != "" {
		cfg.Slots.Main = v
	}
	if v := os.Getenv("ANTHROPIC_DEFAULT_OPUS_MODEL"); v != "" {
		cfg.Slots.Plan = v
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PXS_SANDBOX"))) {
	case "1", "true":
		cfg.Sandbox = true
	case "0", "false":
		cfg.Sandbox = false
	}
	if v := firstNonEmptyEnv("PXS_EFFORT", "PXS_REASONING_EFFORT"); v != "" {
		cfg.ReasoningEffort = v
	}

	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if norm, ok := NormalizePermissionMode(string(cfg.PermissionMode)); ok {
		cfg.PermissionMode = norm
	} else {
		cfg.PermissionMode = PermDefault
	}
	if cfg.ReasoningEffort != "" {
		if norm, ok := NormalizeEffort(cfg.ReasoningEffort); ok {
			cfg.ReasoningEffort = norm
		} else {
			cfg.ReasoningEffort = ""
		}
	}
	return cfg, nil
}

func (c *Config) ApplyPreset(name string) bool {
	p, ok := BuiltinPresets[name]
	if !ok {
		return false
	}
	c.Preset = name
	c.Slots = p
	return true
}

func (c *Config) Save() error {
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.DataDir, "config.json"), raw, 0o600)
}

func credentialsPath(dataDir string) string {
	return filepath.Join(dataDir, "credentials.json")
}

func SaveCredentials(dataDir string, cred Credentials) error {
	if cred.APIKey == "" {
		return errors.New("api_key cannot be empty")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cred, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(credentialsPath(dataDir), raw, 0o600)
}

// RemoveCredentials deletes the saved login credentials, treating an absent file as success.
func RemoveCredentials() error {
	dataDir, err := HomeDataDir()
	if err != nil {
		return err
	}
	if err := os.Remove(credentialsPath(dataDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func readSettingsOverrides(path string) (*bool, *string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	var payload struct {
		Sandbox         json.RawMessage `json:"sandbox"`
		ReasoningEffort *string         `json:"reasoning_effort"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil, nil
	}

	var sandbox *bool
	if len(payload.Sandbox) > 0 {
		var direct bool
		if json.Unmarshal(payload.Sandbox, &direct) == nil {
			sandbox = &direct
		} else {
			var nested struct {
				Enabled *bool `json:"enabled"`
			}
			if json.Unmarshal(payload.Sandbox, &nested) == nil && nested.Enabled != nil {
				v := *nested.Enabled
				sandbox = &v
			}
		}
	}

	var effort *string
	if payload.ReasoningEffort != nil {
		v := *payload.ReasoningEffort
		effort = &v
	}
	return sandbox, effort
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}
