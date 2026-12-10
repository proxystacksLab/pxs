package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
)

// runConnect implements `pxs connect` — scanning installed developer harnesses
// (Claude Code, OpenCode, Codex CLI), creating timestamped backups, and wiring them
// seamlessly to ProxyStacks's unified multi-model gateway!
func runConnect(cfg *config.Config, args []string) int {
	dryRun := false
	target := "all"

	for _, a := range args {
		switch a {
		case "--dry-run", "-n":
			dryRun = true
		case "claude", "opencode", "codex", "cline", "all":
			target = a
		}
	}

	if cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, "No ProxyStacks API key configured yet. Run `pxs login --key <sk-...>` or set PROXYSTACKS_API_KEY first.")
		return 1
	}

	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Cannot resolve home directory: %v\n", err)
		return 1
	}

	fmt.Printf("\x1b[1;36m⚡ ProxyStacks Ecosystem Connector (preset=%s -> %s)\x1b[0m\n\n", cfg.Preset, cfg.BaseURL)

	connected := 0
	if target == "all" || target == "claude" {
		if err := connectClaudeCode(home, cfg, dryRun); err != nil {
			fmt.Fprintf(os.Stderr, "  \x1b[31m✗ Claude Code:\x1b[0m %v\n", err)
		} else {
			connected++
		}
	}
	if target == "all" || target == "opencode" {
		if err := connectOpenCode(home, cfg, dryRun); err != nil {
			fmt.Fprintf(os.Stderr, "  \x1b[31m✗ OpenCode:\x1b[0m %v\n", err)
		} else {
			connected++
		}
	}
	if target == "all" || target == "codex" {
		if err := connectCodex(home, cfg, dryRun); err != nil {
			fmt.Fprintf(os.Stderr, "  \x1b[31m✗ Codex CLI:\x1b[0m %v\n", err)
		} else {
			connected++
		}
	}
	if target == "all" || target == "cline" {
		if err := connectCline(home, cfg, dryRun); err != nil {
			fmt.Fprintf(os.Stderr, "  \x1b[31m✗ Cline:\x1b[0m %v\n", err)
		} else {
			connected++
		}
	}

	if dryRun {
		fmt.Println("\n(Dry-run complete; no files were modified. Re-run without --dry-run to apply.)")
	} else {
		fmt.Printf("\n\x1b[32m✓ Wired %d coding tool configuration(s) to %s!\x1b[0m\n", connected, cfg.BaseURL)
	}
	return 0
}

func connectClaudeCode(home string, cfg *config.Config, dryRun bool) error {
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	doc := make(map[string]any)
	if raw, err := os.ReadFile(settingsPath); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}

	envMap, _ := doc["env"].(map[string]any)
	if envMap == nil {
		envMap = make(map[string]any)
	}
	envMap["ANTHROPIC_BASE_URL"] = cfg.BaseURL
	envMap["ANTHROPIC_AUTH_TOKEN"] = cfg.APIKey
	envMap["ANTHROPIC_DEFAULT_HAIKU_MODEL"] = cfg.Slots.Fast
	envMap["ANTHROPIC_DEFAULT_SONNET_MODEL"] = cfg.Slots.Main
	envMap["ANTHROPIC_DEFAULT_OPUS_MODEL"] = cfg.Slots.Plan
	doc["env"] = envMap

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Printf("  \x1b[33m• [dry-run] Claude Code\x1b[0m -> %s (Haiku=%s, Sonnet=%s, Opus=%s)\n",
			settingsPath, cfg.Slots.Fast, cfg.Slots.Main, cfg.Slots.Plan)
		return nil
	}
	bak, err := backupAndWrite(settingsPath, append(out, '\n'))
	if err != nil {
		return err
	}
	fmt.Printf("  \x1b[32m✓ Claude Code\x1b[0m  -> %s%s\n", settingsPath, formatBackupNote(bak))
	return nil
}

func connectOpenCode(home string, cfg *config.Config, dryRun bool) error {
	ocPath := filepath.Join(home, ".config", "opencode", "opencode.json")
	doc := make(map[string]any)
	if raw, err := os.ReadFile(ocPath); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}

	providers, _ := doc["provider"].(map[string]any)
	if providers == nil {
		providers = make(map[string]any)
	}
	baseV1 := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(baseV1, "/v1") {
		baseV1 += "/v1"
	}
	providers["proxystacks"] = map[string]any{
		"npm":  "@ai-sdk/openai-compatible",
		"name": "ProxyStacks",
		"options": map[string]any{
			"baseURL": baseV1,
			"apiKey":  cfg.APIKey,
		},
		"models": map[string]any{
			cfg.Slots.Main: map[string]any{"name": cfg.Slots.Main},
			cfg.Slots.Fast: map[string]any{"name": cfg.Slots.Fast},
			cfg.Slots.Plan: map[string]any{"name": cfg.Slots.Plan},
		},
	}
	doc["provider"] = providers
	doc["model"] = "proxystacks/" + cfg.Slots.Main
	doc["small_model"] = "proxystacks/" + cfg.Slots.Fast

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Printf("  \x1b[33m• [dry-run] OpenCode\x1b[0m    -> %s (model=proxystacks/%s)\n", ocPath, cfg.Slots.Main)
		return nil
	}
	bak, err := backupAndWrite(ocPath, append(out, '\n'))
	if err != nil {
		return err
	}
	fmt.Printf("  \x1b[32m✓ OpenCode\x1b[0m     -> %s%s\n", ocPath, formatBackupNote(bak))
	return nil
}

func connectCodex(home string, cfg *config.Config, dryRun bool) error {
	codexPath := filepath.Join(home, ".codex", "config.toml")
	baseV1 := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(baseV1, "/v1") {
		baseV1 += "/v1"
	}
	codexModel := cfg.Slots.Main
	if !strings.Contains(codexModel, "gpt") && !strings.Contains(codexModel, "codex") {
		codexModel = "gpt-5.2-codex"
	}

	block := fmt.Sprintf(`# Managed by pxs connect (ProxyStacks)
model = %q
model_provider = "proxystacks"

[model_providers.proxystacks]
name = "ProxyStacks"
base_url = %q
env_key = "PROXYSTACKS_API_KEY"
`, codexModel, baseV1)

	if dryRun {
		fmt.Printf("  \x1b[33m• [dry-run] Codex CLI\x1b[0m   -> %s (provider=proxystacks, model=%s)\n", codexPath, codexModel)
		return nil
	}

	existing, _ := os.ReadFile(codexPath)
	var finalContent string
	if strings.Contains(string(existing), "[model_providers.proxystacks]") {
		finalContent = string(existing)
	} else if len(existing) > 0 {
		finalContent = string(existing) + "\n" + block
	} else {
		finalContent = block
	}

	bak, err := backupAndWrite(codexPath, []byte(finalContent))
	if err != nil {
		return err
	}
	fmt.Printf("  \x1b[32m✓ Codex CLI\x1b[0m    -> %s%s\n", codexPath, formatBackupNote(bak))
	return nil
}

func connectCline(home string, cfg *config.Config, dryRun bool) error {
	clinePath := filepath.Join(home, ".cline", "proxystacks.json")
	baseV1 := strings.TrimRight(cfg.BaseURL, "/")
	if !strings.HasSuffix(baseV1, "/v1") {
		baseV1 += "/v1"
	}

	doc := map[string]any{
		"apiProvider":                  "openai",
		"openAiBaseUrl":                baseV1,
		"openAiApiKey":                 cfg.APIKey,
		"openAiModelId":                cfg.Slots.Main,
		"planActSeparateModelsSetting": true,
		"planModeApiModelId":           cfg.Slots.Plan,
		"actModeApiModelId":            cfg.Slots.Main,
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Printf("  \x1b[33m• [dry-run] Cline\x1b[0m       -> %s (act=%s, plan=%s)\n",
			clinePath, cfg.Slots.Main, cfg.Slots.Plan)
		return nil
	}
	bak, err := backupAndWrite(clinePath, append(out, '\n'))
	if err != nil {
		return err
	}
	fmt.Printf("  \x1b[32m✓ Cline\x1b[0m        -> %s%s\n", clinePath, formatBackupNote(bak))
	return nil
}

func backupAndWrite(path string, data []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	var bakPath string
	if old, err := os.ReadFile(path); err == nil {
		bakPath = fmt.Sprintf("%s.pxs-bak.%s", path, time.Now().Format("20060102-150405"))
		_ = os.WriteFile(bakPath, old, 0o600)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return bakPath, nil
}

func formatBackupNote(bak string) string {
	if bak == "" {
		return ""
	}
	return fmt.Sprintf(" \x1b[2m(backup: %s)\x1b[0m", filepath.Base(bak))
}
