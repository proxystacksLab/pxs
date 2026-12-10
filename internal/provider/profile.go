package provider

import (
	"strings"

	"github.com/proxystacksLab/pxs/internal/ir"
)

// HarnessProfile adapts toolset selection, context window limits, wire protocol,
// and cost calculation to each model family available on ProxyStacks.
type HarnessProfile struct {
	Model               string          `json:"model"`
	Wire                WireKind        `json:"wire"`
	ContextWindow       int             `json:"context_window"`
	MaxOutputTokens     int             `json:"max_output_tokens"`
	UseApplyPatch       bool            `json:"use_apply_patch"`
	SupportsPromptCache bool            `json:"supports_prompt_cache"`
	SupportsThinking    bool            `json:"supports_thinking"`
	SupportsVision      bool            `json:"supports_vision"`
	Pricing             ir.ModelPricing `json:"pricing"`
	PromptHint          string          `json:"prompt_hint,omitempty"`
}

// ResolveProfile determines the optimal harness profile for a model ID.
func ResolveProfile(model, wireOverride string, dynamicCatalog map[string]HarnessProfile) HarnessProfile {
	m := strings.TrimSpace(model)
	lower := strings.ToLower(m)

	if dynamicCatalog != nil {
		if p, ok := dynamicCatalog[m]; ok {
			p.Wire = pickWire(lower, wireOverride, p.Wire)
			return p
		}
	}

	p := builtinProfile(m, lower)
	p.Wire = pickWire(lower, wireOverride, p.Wire)
	return p
}

func BuiltinCatalogModels() []HarnessProfile {
	models := []string{
		"claude-sonnet-4-6",
		"claude-opus-4-6",
		"claude-opus-4-7",
		"claude-haiku-4-5-20251001",
		"gpt-5.3-codex",
		"gpt-5.2-codex",
		"deepseek-v4",
		"deepseek-v4.1-flash",
		"qwen3-coder-plus",
		"gemini-2.5-pro",
	}
	out := make([]HarnessProfile, 0, len(models))
	for _, model := range models {
		out = append(out, builtinProfile(model, strings.ToLower(model)))
	}
	return out
}

func pickWire(lowerModel, override string, fallback WireKind) WireKind {
	switch strings.ToLower(strings.TrimSpace(override)) {
	case "anthropic":
		return WireAnthropic
	case "openai":
		return WireOpenAI
	case "responses", "openai-responses":
		return WireOpenAIResponses
	}
	if fallback != "" {
		return fallback
	}
	if strings.HasPrefix(lowerModel, "claude") {
		return WireAnthropic
	}
	return WireOpenAI
}

func builtinProfile(model, lower string) HarnessProfile {
	switch {
	case strings.Contains(lower, "claude") && strings.Contains(lower, "opus"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireAnthropic,
			ContextWindow:       200_000,
			MaxOutputTokens:     16_384,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    true,
			SupportsVision:      true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      15.0,
				OutputPerMillion:     75.0,
				CacheReadPerMillion:  1.50,
				CacheWritePerMillion: 18.75,
			},
			PromptHint: "Always Read a file before modifying it. Prefer surgical Edit or MultiEdit calls over full-file Write rewrites, and batch independent read-only lookups (Read, Glob, Grep, LSP, Diagnostics) in parallel.",
		}

	case strings.Contains(lower, "claude") && strings.Contains(lower, "haiku"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireAnthropic,
			ContextWindow:       200_000,
			MaxOutputTokens:     8_192,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    false,
			SupportsVision:      true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      0.80,
				OutputPerMillion:     4.00,
				CacheReadPerMillion:  0.08,
				CacheWritePerMillion: 1.00,
			},
			PromptHint: "Batch independent read-only lookups (Read, Glob, Grep) in a single turn, cite exact file:line locations, and keep responses concise.",
		}

	case strings.Contains(lower, "claude"):
		// Default Sonnet 4.x class
		return HarnessProfile{
			Model:               model,
			Wire:                WireAnthropic,
			ContextWindow:       200_000,
			MaxOutputTokens:     16_384,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    true,
			SupportsVision:      true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      3.00,
				OutputPerMillion:     15.00,
				CacheReadPerMillion:  0.30,
				CacheWritePerMillion: 3.75,
			},
			PromptHint: "Batch independent read-only tool calls (Read, Glob, Grep, LSP, Diagnostics) in parallel within a single turn. Always Read before Edit/MultiEdit, and run targeted verification before concluding.",
		}

	case strings.Contains(lower, "codex") || strings.HasPrefix(lower, "gpt-5") || strings.HasPrefix(lower, "o3") || strings.HasPrefix(lower, "o4"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireOpenAI,
			ContextWindow:       272_000,
			MaxOutputTokens:     16_384,
			UseApplyPatch:       true,
			SupportsPromptCache: true,
			SupportsThinking:    true,
			SupportsVision:      true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      1.75,
				OutputPerMillion:     14.00,
				CacheReadPerMillion:  0.44,
				CacheWritePerMillion: 1.75,
			},
			PromptHint: "Edit/MultiEdit are replaced by ApplyPatch in this profile: always Read target files first, then submit V4A patches (*** Begin Patch / *** Update File: <path> / @@ context / -old / +new / *** End Patch) with 3 lines of exact surrounding context per hunk.",
		}

	case strings.Contains(lower, "deepseek") && strings.Contains(lower, "flash"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireOpenAI,
			ContextWindow:       128_000,
			MaxOutputTokens:     8_192,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    false,
			Pricing: ir.ModelPricing{
				InputPerMillion:      0.14,
				OutputPerMillion:     0.28,
				CacheReadPerMillion:  0.014,
				CacheWritePerMillion: 0.14,
			},
			PromptHint: "Issue structured tool_calls in parallel batches (3+ Glob/Grep/Read lookups per turn when exploring) and synthesize findings concisely with exact file:line citations.",
		}

	case strings.Contains(lower, "deepseek"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireOpenAI,
			ContextWindow:       128_000,
			MaxOutputTokens:     8_192,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      0.27,
				OutputPerMillion:     1.10,
				CacheReadPerMillion:  0.07,
				CacheWritePerMillion: 0.27,
			},
			PromptHint: "Emit tool invocations strictly as structured tool_calls (never as raw XML or Markdown text). Batch independent Read/Glob/Grep calls in parallel and always Read an existing file before calling Edit or Write.",
		}

	case strings.Contains(lower, "qwen"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireOpenAI,
			ContextWindow:       256_000,
			MaxOutputTokens:     8_192,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    true,
			SupportsVision:      true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      0.40,
				OutputPerMillion:     1.20,
				CacheReadPerMillion:  0.10,
				CacheWritePerMillion: 0.40,
			},
			PromptHint: "Always Read existing files before calling Edit/MultiEdit, batch independent read-only lookups in parallel, and verify edits with targeted commands via Bash.",
		}

	case strings.Contains(lower, "gemini"):
		return HarnessProfile{
			Model:               model,
			Wire:                WireOpenAI,
			ContextWindow:       1_000_000,
			MaxOutputTokens:     8_192,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    true,
			SupportsVision:      true,
			Pricing: ir.ModelPricing{
				InputPerMillion:      1.25,
				OutputPerMillion:     10.00,
				CacheReadPerMillion:  0.31,
				CacheWritePerMillion: 1.25,
			},
			PromptHint: "Use parallel read-only tool calls (Read, Glob, Grep, LSP) to gather complete context before editing. Always Read a file prior to Edit/MultiEdit and keep edits surgical.",
		}

	default:
		return HarnessProfile{
			Model:               model,
			Wire:                WireOpenAI,
			ContextWindow:       128_000,
			MaxOutputTokens:     8_192,
			UseApplyPatch:       false,
			SupportsPromptCache: true,
			SupportsThinking:    false,
			Pricing: ir.ModelPricing{
				InputPerMillion:      2.00,
				OutputPerMillion:     8.00,
				CacheReadPerMillion:  0.50,
				CacheWritePerMillion: 2.00,
			},
		}
	}
}
