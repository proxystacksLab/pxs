package projectctx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// PreToolHookOutcome holds the merged structured outcome of PreToolUse hooks.
type PreToolHookOutcome struct {
	PermissionDecision string          // "" | "allow" | "deny" | "ask"
	Reason             string          // decision rationale from hook
	UpdatedInput       json.RawMessage // non-empty JSON object if hook rewrote tool input
	AdditionalContext  string          // extra context injected into tool result
	StopContinue       bool            // true when hook returned {"continue": false}
	StopReason         string          // stop rationale when StopContinue is true
}

// PostToolHookOutcome holds the merged structured outcome of PostToolUse hooks.
type PostToolHookOutcome struct {
	BlockError        string
	AdditionalContext string
	StopContinue      bool
	StopReason        string
}

type hookSpecificJSON struct {
	HookEventName            string          `json:"hookEventName"`
	PermissionDecision       string          `json:"permissionDecision"`
	PermissionDecisionReason string          `json:"permissionDecisionReason"`
	UpdatedInput             json.RawMessage `json:"updatedInput"`
	AdditionalContext        string          `json:"additionalContext"`
}

type hookJSONOutput struct {
	Continue           *bool             `json:"continue"`
	StopReason         string            `json:"stopReason"`
	Decision           string            `json:"decision"`
	Reason             string            `json:"reason"`
	SystemMessage      string            `json:"systemMessage"`
	AdditionalContext  string            `json:"additionalContext"`
	OK                 *bool             `json:"ok"`
	HookSpecificOutput *hookSpecificJSON `json:"hookSpecificOutput"`
}

// RunPreToolUseAdvanced runs matching PreToolUse command and prompt hooks, supporting
// Claude Code structured JSON decisions, input rewriting, additional context, and exit-code-2 vetoes.
func (b *Bundle) RunPreToolUseAdvanced(ctx context.Context, toolName string, input json.RawMessage) (PreToolHookOutcome, error) {
	var outcome PreToolHookOutcome
	if b == nil || len(b.PreToolUse) == 0 {
		return outcome, nil
	}

	currentInput := input
	buildPayload := func(in json.RawMessage) []byte {
		p, _ := json.Marshal(map[string]any{
			"hook_event_name": "PreToolUse",
			"tool_name":       toolName,
			"tool_input":      in,
			"cwd":             b.WorkDir,
		})
		return p
	}
	payload := buildPayload(currentInput)

	var contexts []string
	for _, h := range b.PreToolUse {
		if !hookMatches(h.Matcher, toolName) {
			continue
		}
		for _, cmdSpec := range h.Hooks {
			stdout, stderr, code, ran := b.execHookSpec(ctx, cmdSpec, payload)
			if !ran {
				continue
			}
			if code == 2 {
				msg := firstNonEmptyTrimmed(stderr, stdout, "blocked by PreToolUse hook")
				outcome.PermissionDecision = "deny"
				outcome.Reason = msg
				outcome.AdditionalContext = strings.Join(contexts, "\n")
				return outcome, fmt.Errorf("%s", msg)
			}
			if code != 0 {
				continue
			}

			trimmed := strings.TrimSpace(stdout)
			parsed, ok := parseHookJSON(trimmed)
			if !ok {
				continue
			}

			contexts = appendHookJSONContexts(contexts, parsed)

			if parsed.HookSpecificOutput != nil {
				rawUpd := bytes.TrimSpace(parsed.HookSpecificOutput.UpdatedInput)
				if len(rawUpd) > 0 && string(rawUpd) != "null" && rawUpd[0] == '{' && json.Valid(rawUpd) {
					cp := append(json.RawMessage(nil), rawUpd...)
					outcome.UpdatedInput = cp
					currentInput = cp
					payload = buildPayload(currentInput)
				}
			}

			if parsed.Continue != nil && !*parsed.Continue {
				outcome.StopContinue = true
				outcome.StopReason = firstNonEmptyTrimmed(parsed.StopReason, parsed.Reason)
			}

			dec, reason := extractPreToolDecision(parsed)
			switch dec {
			case "deny":
				outcome.PermissionDecision = "deny"
				outcome.Reason = firstNonEmptyTrimmed(reason, "blocked by PreToolUse hook")
				outcome.AdditionalContext = strings.Join(contexts, "\n")
				return outcome, nil
			case "ask":
				outcome.PermissionDecision = "ask"
				if reason != "" {
					outcome.Reason = reason
				}
			case "allow":
				if outcome.PermissionDecision == "" {
					outcome.PermissionDecision = "allow"
					if reason != "" {
						outcome.Reason = reason
					}
				}
			}

			if outcome.StopContinue {
				outcome.AdditionalContext = strings.Join(contexts, "\n")
				return outcome, nil
			}
		}
	}

	outcome.AdditionalContext = strings.Join(contexts, "\n")
	return outcome, nil
}

// RunPostToolUseAdvanced runs matching PostToolUse command and prompt hooks, collecting
// block errors, stop flags, and additional context for injection into the tool result.
func (b *Bundle) RunPostToolUseAdvanced(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool) PostToolHookOutcome {
	var outcome PostToolHookOutcome
	if b == nil || len(b.PostToolUse) == 0 {
		return outcome
	}

	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse",
		"tool_name":       toolName,
		"tool_input":      input,
		"tool_output":     output,
		"is_error":        isErr,
		"cwd":             b.WorkDir,
	})

	var contexts []string
	for _, h := range b.PostToolUse {
		if !hookMatches(h.Matcher, toolName) {
			continue
		}
		for _, cmdSpec := range h.Hooks {
			stdout, stderr, code, ran := b.execHookSpec(ctx, cmdSpec, payload)
			if !ran {
				continue
			}
			if code == 2 {
				outcome.BlockError = firstNonEmptyTrimmed(stderr, stdout, "blocked by PostToolUse hook")
				outcome.AdditionalContext = strings.Join(contexts, "\n")
				return outcome
			}
			if code != 0 {
				continue
			}

			trimmed := strings.TrimSpace(stdout)
			parsed, ok := parseHookJSON(trimmed)
			if !ok {
				continue
			}

			contexts = appendHookJSONContexts(contexts, parsed)

			if parsed.Continue != nil && !*parsed.Continue {
				outcome.StopContinue = true
				outcome.StopReason = firstNonEmptyTrimmed(parsed.StopReason, parsed.Reason)
			}

			if isJSONDenyOrBlock(parsed) {
				outcome.BlockError = firstNonEmptyTrimmed(parsed.Reason, hookSpecificReason(parsed), "blocked by PostToolUse hook")
				outcome.AdditionalContext = strings.Join(contexts, "\n")
				return outcome
			}

			if outcome.StopContinue {
				outcome.AdditionalContext = strings.Join(contexts, "\n")
				return outcome
			}
		}
	}

	outcome.AdditionalContext = strings.Join(contexts, "\n")
	return outcome
}

func (b *Bundle) execHookSpec(ctx context.Context, cmdSpec HookCommand, payload []byte) (stdout string, stderr string, code int, ran bool) {
	if strings.EqualFold(strings.TrimSpace(cmdSpec.Type), "prompt") && strings.TrimSpace(cmdSpec.Prompt) != "" {
		if b.PromptEvaluator == nil {
			return "", "", 0, false
		}
		tmpl := strings.TrimSpace(cmdSpec.Prompt)
		var fullPrompt string
		if strings.Contains(tmpl, "$ARGUMENTS") {
			fullPrompt = strings.ReplaceAll(tmpl, "$ARGUMENTS", string(payload))
		} else {
			fullPrompt = tmpl + "\n\nHook input JSON:\n" + string(payload)
		}
		evalCtx := ctx
		if cmdSpec.Timeout > 0 {
			var cancel context.CancelFunc
			evalCtx, cancel = context.WithTimeout(ctx, time.Duration(cmdSpec.Timeout)*time.Second)
			defer cancel()
		}
		out, err := b.PromptEvaluator(evalCtx, fullPrompt)
		if err != nil {
			return "", err.Error(), 1, true
		}
		return unwrapPromptJSONFence(out), "", 0, true
	}

	if strings.TrimSpace(cmdSpec.Command) != "" {
		timeout := 15 * time.Second
		if cmdSpec.Timeout > 0 {
			timeout = time.Duration(cmdSpec.Timeout) * time.Second
		}
		out, errOut, exitCode := runHookCmdFullWithTimeout(ctx, b.WorkDir, cmdSpec.Command, payload, timeout)
		return out, errOut, exitCode, true
	}

	return "", "", 0, false
}

func unwrapPromptJSONFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	rest := strings.TrimPrefix(trimmed, "```")
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	}
	if end := strings.LastIndex(rest, "```"); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func parseHookJSON(trimmed string) (hookJSONOutput, bool) {
	var parsed hookJSONOutput
	if !strings.HasPrefix(trimmed, "{") {
		return parsed, false
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return parsed, false
	}
	return parsed, true
}

func extractPreToolDecision(parsed hookJSONOutput) (decision string, reason string) {
	applyRank := func(candidate string) {
		switch normalizeDecisionToken(candidate) {
		case "deny":
			decision = "deny"
		case "ask":
			if decision != "deny" {
				decision = "ask"
			}
		case "allow":
			if decision == "" {
				decision = "allow"
			}
		}
	}

	if parsed.OK != nil {
		if *parsed.OK {
			applyRank("allow")
		} else {
			applyRank("deny")
		}
	}
	applyRank(parsed.Decision)
	if parsed.HookSpecificOutput != nil {
		applyRank(parsed.HookSpecificOutput.PermissionDecision)
	}

	reason = firstNonEmptyTrimmed(hookSpecificReason(parsed), parsed.Reason)
	return decision, reason
}

func normalizeDecisionToken(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "approve", "allow":
		return "allow"
	case "block", "deny":
		return "deny"
	case "ask":
		return "ask"
	default:
		return ""
	}
}

func isJSONDenyOrBlock(parsed hookJSONOutput) bool {
	if parsed.OK != nil && !*parsed.OK {
		return true
	}
	if normalizeDecisionToken(parsed.Decision) == "deny" {
		return true
	}
	if parsed.HookSpecificOutput != nil && normalizeDecisionToken(parsed.HookSpecificOutput.PermissionDecision) == "deny" {
		return true
	}
	return false
}

func hookSpecificReason(parsed hookJSONOutput) string {
	if parsed.HookSpecificOutput == nil {
		return ""
	}
	return parsed.HookSpecificOutput.PermissionDecisionReason
}

func appendHookJSONContexts(dst []string, parsed hookJSONOutput) []string {
	var local []string
	addUniqueLocal := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, existing := range local {
			if existing == s {
				return
			}
		}
		local = append(local, s)
	}
	addUniqueLocal(parsed.SystemMessage)
	addUniqueLocal(parsed.AdditionalContext)
	if parsed.HookSpecificOutput != nil {
		addUniqueLocal(parsed.HookSpecificOutput.AdditionalContext)
	}
	return append(dst, local...)
}

func firstNonEmptyTrimmed(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
