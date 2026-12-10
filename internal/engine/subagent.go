package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/compact"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

var builtinAgentTypes = []string{"Explore", "Plan", "Fork"}

// AgentTool spawns isolated subagents routed to the optimal ProxyStacks model slot:
//   - "Explore" -> SlotFast (e.g. deepseek-v4.1-flash / haiku) for fast parallel repo search
//   - "Plan"    -> SlotPlan (e.g. claude-opus-4-6 / gpt-5.3-codex) for deep architecture design
//   - "Fork"    -> SlotMain inheriting the parent's conversation context
//   - custom    -> agents defined in .pxs/agents/*.md (name, description, tools, model, prompt)
type AgentTool struct {
	Parent *SessionEngine
}

type agentToolArgs struct {
	SubagentType    string `json:"subagent_type"`
	Description     string `json:"description"`
	Prompt          string `json:"prompt"`
	RunInBackground bool   `json:"run_in_background"`
	Resume          string `json:"resume"`
	Isolation       string `json:"isolation"`
}

type subagentRun struct {
	mu                sync.Mutex
	id                string
	agentType         string
	description       string
	messages          []ir.Message
	finalAnswer       string
	errText           string
	worktreePath      string
	done              bool
	running           bool
	background        bool
	completionPending bool
	cancel            context.CancelFunc
	doneCh            chan struct{}
}

func (r *subagentRun) start(agentType, description string, background bool, cancel context.CancelFunc) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return false
	}
	r.agentType = agentType
	r.description = description
	r.finalAnswer = ""
	r.errText = ""
	r.done = false
	r.running = true
	r.background = background
	r.completionPending = false
	r.cancel = cancel
	r.doneCh = make(chan struct{})
	return true
}

func (r *subagentRun) finish(messages []ir.Message, answer, worktreePath string, err error) {
	r.mu.Lock()
	r.messages = cloneMessageHistory(messages)
	r.finalAnswer = answer
	r.errText = ""
	if err != nil {
		r.errText = err.Error()
	}
	r.worktreePath = worktreePath
	r.done = true
	r.running = false
	if r.background {
		r.completionPending = true
	}
	r.cancel = nil
	doneCh := r.doneCh
	r.doneCh = nil
	r.mu.Unlock()
	if doneCh != nil {
		close(doneCh)
	}
}

func cloneMessageHistory(messages []ir.Message) []ir.Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]ir.Message, len(messages))
	for i := range messages {
		out[i] = messages[i].Clone()
	}
	return out
}

func (se *SessionEngine) registerSubagentRun(run *subagentRun) {
	if se == nil || run == nil {
		return
	}
	se.subagentMu.Lock()
	if se.subagents == nil {
		se.subagents = make(map[string]*subagentRun)
	}
	se.subagents[run.id] = run
	se.subagentMu.Unlock()
}

func (se *SessionEngine) lookupSubagentRun(id string) (*subagentRun, bool) {
	if se == nil {
		return nil, false
	}
	se.subagentMu.Lock()
	defer se.subagentMu.Unlock()
	run, ok := se.subagents[id]
	return run, ok
}

func (se *SessionEngine) drainSubagentCompletions() []string {
	if se == nil {
		return nil
	}
	se.subagentMu.Lock()
	ids := make([]string, 0, len(se.subagents))
	for id := range se.subagents {
		ids = append(ids, id)
	}
	se.subagentMu.Unlock()
	sort.Strings(ids)

	var notices []string
	for _, id := range ids {
		run, ok := se.lookupSubagentRun(id)
		if !ok {
			continue
		}
		run.mu.Lock()
		if !run.done || !run.completionPending {
			run.mu.Unlock()
			continue
		}
		run.completionPending = false
		status := "completed"
		body := run.finalAnswer
		if run.errText != "" {
			status = "error"
			body = run.errText
		}
		agentType := run.agentType
		run.mu.Unlock()
		if strings.TrimSpace(body) == "" {
			body = "(no output)"
		}
		notices = append(notices, fmt.Sprintf(
			"<subagent-completion agent_id=%q subagent_type=%q status=%q>\n%s\n</subagent-completion>",
			id, agentType, status, body,
		))
	}
	return notices
}

func (se *SessionEngine) cancelBackgroundSubagents() {
	if se == nil {
		return
	}
	se.subagentMu.Lock()
	runs := make([]*subagentRun, 0, len(se.subagents))
	for _, run := range se.subagents {
		runs = append(runs, run)
	}
	se.subagentMu.Unlock()

	var cancels []context.CancelFunc
	var waiters []chan struct{}
	for _, run := range runs {
		run.mu.Lock()
		if run.background && run.running {
			if run.cancel != nil {
				cancels = append(cancels, run.cancel)
			}
			if run.doneCh != nil {
				waiters = append(waiters, run.doneCh)
			}
		}
		run.mu.Unlock()
	}
	for _, cancel := range cancels {
		cancel()
	}
	if len(waiters) > 0 {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for _, ch := range waiters {
			select {
			case <-ch:
			case <-timer.C:
				return
			}
		}
	}
}

func (a *AgentTool) Name() string { return "Agent" }

func (a *AgentTool) customAgents() []projectctx.AgentDef {
	if a.Parent == nil || a.Parent.Compat == nil {
		return nil
	}
	return a.Parent.Compat.Agents
}

func (a *AgentTool) Description() string {
	desc := "Launch an isolated subagent to handle a focused subtask: 'Explore' (fast model, read-only codebase search), " +
		"'Plan' (flagship model, architecture design), or 'Fork' (main model, inherits the conversation context)"
	if custom := a.customAgents(); len(custom) > 0 {
		var parts []string
		for _, ag := range custom {
			parts = append(parts, fmt.Sprintf("'%s' (%s)", ag.Name, ag.Description))
		}
		desc += "; custom agents: " + strings.Join(parts, ", ")
	}
	return desc + "."
}

func (a *AgentTool) InputSchema() json.RawMessage {
	enum := append([]string(nil), builtinAgentTypes...)
	for _, ag := range a.customAgents() {
		if !isBuiltinAgentType(ag.Name) {
			enum = append(enum, ag.Name)
		}
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"subagent_type": map[string]any{
				"type":        "string",
				"enum":        enum,
				"description": "Explore (fast read-only search), Plan (deep architectural design), Fork (general subtask with parent context), or a custom agent name",
			},
			"description": map[string]any{"type": "string", "description": "Short 3-5 word label for this subagent"},
			"prompt":      map[string]any{"type": "string", "description": "Detailed self-contained instructions and expected output"},
			"run_in_background": map[string]any{
				"type":        "boolean",
				"description": "Run asynchronously and return an agent_id immediately; completion is injected into the parent turn",
			},
			"resume": map[string]any{
				"type":        "string",
				"description": "Resume the stored message history for a previous agent_id",
			},
			"isolation": map[string]any{
				"type":        "string",
				"enum":        []string{"worktree"},
				"description": "Optional execution isolation mode; 'worktree' uses a detached git worktree",
			},
		},
		"required": []string{"subagent_type", "prompt"},
	}
	raw, _ := json.Marshal(schema)
	return raw
}

func isBuiltinAgentType(name string) bool {
	for _, b := range builtinAgentTypes {
		if strings.EqualFold(b, name) {
			return true
		}
	}
	return false
}

func (a *AgentTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (a *AgentTool) IsMutating(json.RawMessage) bool        { return false }
func (a *AgentTool) PreviewDiff(tool.CallContext, json.RawMessage) string {
	return ""
}

func (a *AgentTool) Summarize(input json.RawMessage) string {
	var args agentToolArgs
	_ = json.Unmarshal(input, &args)
	if args.Description != "" {
		return fmt.Sprintf("Agent[%s](%s)", args.SubagentType, args.Description)
	}
	return fmt.Sprintf("Agent[%s]", args.SubagentType)
}

// resolveAgentModel maps agent model aliases onto ProxyStacks slots.
func resolveAgentModel(model string) (slot string, explicitModel string) {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "", "inherit", "sonnet", "main":
		return provider.SlotMain, ""
	case "haiku", "fast":
		return provider.SlotFast, ""
	case "opus", "plan":
		return provider.SlotPlan, ""
	default:
		return provider.SlotMain, strings.TrimSpace(model)
	}
}

func (a *AgentTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var args agentToolArgs
	if err := json.Unmarshal(input, &args); err != nil || strings.TrimSpace(args.Prompt) == "" || strings.TrimSpace(args.SubagentType) == "" {
		return tool.Result{Output: "Error: subagent_type and prompt are required", IsError: true}
	}
	if a.Parent == nil {
		return tool.Result{Output: "Error: parent engine unavailable", IsError: true}
	}
	args.SubagentType = strings.TrimSpace(args.SubagentType)
	args.Resume = strings.TrimSpace(args.Resume)
	args.Isolation = strings.ToLower(strings.TrimSpace(args.Isolation))
	if args.Isolation != "" && args.Isolation != "worktree" {
		return tool.Result{Output: fmt.Sprintf("Error: unsupported isolation %q (expected \"worktree\")", args.Isolation), IsError: true}
	}

	resuming := args.Resume != ""
	var run *subagentRun
	var priorMessages []ir.Message
	priorWorktree := ""
	if resuming {
		existing, ok := a.Parent.lookupSubagentRun(args.Resume)
		if !ok {
			return tool.Result{Output: fmt.Sprintf("Error: subagent %q not found", args.Resume), IsError: true}
		}
		existing.mu.Lock()
		if existing.running {
			existing.mu.Unlock()
			return tool.Result{Output: fmt.Sprintf("Error: subagent %q is still running", args.Resume), IsError: true}
		}
		priorMessages = cloneMessageHistory(existing.messages)
		priorWorktree = existing.worktreePath
		existing.mu.Unlock()
		run = existing
	} else {
		run = &subagentRun{id: uuidv7.New()}
		a.Parent.registerSubagentRun(run)
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if args.RunInBackground {
		execCtx, cancel = context.WithCancel(context.WithoutCancel(ctx))
	}
	if !run.start(args.SubagentType, args.Description, args.RunInBackground, cancel) {
		if cancel != nil {
			cancel()
		}
		return tool.Result{Output: fmt.Sprintf("Error: subagent %q is still running", run.id), IsError: true}
	}

	if args.RunInBackground {
		go func() {
			answer, messages, worktreePath, err := a.runSubagent(execCtx, callCtx, args, run.id, priorMessages, resuming, priorWorktree)
			run.finish(messages, answer, worktreePath, err)
		}()
		payload, _ := json.Marshal(map[string]string{
			"agent_id": run.id,
			"status":   "running",
		})
		return tool.Result{Output: string(payload)}
	}

	answer, messages, worktreePath, err := a.runSubagent(execCtx, callCtx, args, run.id, priorMessages, resuming, priorWorktree)
	run.finish(messages, answer, worktreePath, err)
	if err != nil {
		return tool.Result{Output: fmt.Sprintf("Subagent error: %v", err), IsError: true}
	}
	return tool.Result{Output: answer}
}

func (a *AgentTool) runSubagent(
	ctx context.Context,
	callCtx tool.CallContext,
	args agentToolArgs,
	agentID string,
	priorMessages []ir.Message,
	resuming bool,
	priorWorktree string,
) (finalAnswer string, msgs []ir.Message, preservedWorktree string, runErr error) {
	var custom *projectctx.AgentDef
	slot := provider.SlotFast
	explicitModel := ""
	switch args.SubagentType {
	case "Plan":
		slot = provider.SlotPlan
	case "Fork":
		slot = provider.SlotMain
	case "Explore":
		slot = provider.SlotFast
	default:
		if def, ok := a.Parent.findAgent(args.SubagentType); ok {
			custom = &def
			slot, explicitModel = resolveAgentModel(def.Model)
		}
	}

	systemStatic := StaticSystemPrompt
	var subRoleBlock string
	var subReg *tool.Registry
	var subPolicy *permission.Policy
	if custom != nil {
		// Custom agents get their declared toolset and share the parent's permission policy,
		// so writes still respect the active mode, settings rules, and governance guards.
		subReg = tool.NewRegistry(a.Parent.subagentTools(custom.Tools)...)
		subPolicy = a.Parent.Policy
		if p := strings.TrimSpace(custom.Prompt); p != "" {
			subRoleBlock = "\n\n# Specialized Subagent: " + custom.Name + "\n" + p
		}
	} else if args.SubagentType == "Fork" {
		subReg = tool.NewRegistry(a.Parent.subagentTools(nil)...)
		subPolicy = a.Parent.Policy
		subRoleBlock = "\n\n# Specialized Subagent: Fork\n" + ForkSubagentPrompt
	} else {
		// Explore and Plan are read-only to prevent unintended concurrent file mutations.
		subReg = tool.NewRegistry(
			builtin.ReadTool{},
			builtin.GlobTool{},
			builtin.GrepTool{},
			builtin.WebSearchTool{GatewayBaseURL: a.Parent.Cfg.BaseURL, APIKey: a.Parent.Cfg.APIKey},
			builtin.DiagnosticsTool{},
			builtin.LSPTool{Manager: a.Parent.LSP},
		)
		subPolicy = permission.NewPolicy("plan", callCtx.WorkDir)
		if args.SubagentType == "Plan" {
			subRoleBlock = "\n\n# Specialized Subagent: Plan\n" + PlanSubagentPrompt
		} else {
			subRoleBlock = "\n\n# Specialized Subagent: Explore\n" + ExploreSubagentPrompt
		}
	}

	originalWorkDir := callCtx.WorkDir
	if args.Isolation == "worktree" {
		worktreePath := strings.TrimSpace(priorWorktree)
		if worktreePath != "" {
			if info, err := os.Stat(worktreePath); err != nil || !info.IsDir() {
				worktreePath = ""
			}
		}
		if worktreePath == "" {
			path, err := createSubagentWorktree(ctx, a.Parent.Cfg.DataDir, originalWorkDir, agentID)
			if err != nil {
				runErr = err
				return finalAnswer, msgs, preservedWorktree, runErr
			}
			worktreePath = path
		}
		callCtx.WorkDir = worktreePath
		defer func() {
			modified, cleanupErr := cleanupSubagentWorktree(originalWorkDir, worktreePath)
			if modified {
				preservedWorktree = worktreePath
				note := "Worktree preserved at: " + worktreePath
				if cleanupErr != nil {
					note += fmt.Sprintf(" (cleanup check failed: %v)", cleanupErr)
				}
				if runErr != nil {
					runErr = fmt.Errorf("%w; %s", runErr, note)
				} else {
					finalAnswer = appendWorktreeNote(finalAnswer, note)
				}
				return
			}
			if cleanupErr != nil {
				note := fmt.Sprintf("Worktree cleanup failed: %v", cleanupErr)
				if runErr != nil {
					runErr = fmt.Errorf("%w; %s", runErr, note)
				} else {
					finalAnswer = appendWorktreeNote(finalAnswer, note)
				}
			}
		}()
	}

	profile := a.Parent.Router.ProfileForSlot(slot)
	if explicitModel != "" {
		profile = a.Parent.Router.ProfileForModel(explicitModel)
	}
	specs := subReg.ActiveSpecs(profile.UseApplyPatch)
	effort := effectiveReasoningEffort(slot, profile, a.Parent.Cfg.ReasoningEffort)
	subSystemProject := a.Parent.baseProjectPrompt(callCtx.WorkDir, profile) + subRoleBlock

	msgs = cloneMessageHistory(priorMessages)
	if !resuming && args.SubagentType == "Fork" && a.Parent.Store != nil {
		if entries, err := a.Parent.Store.LoadBranch(callCtx.SessionID, ""); err == nil && len(entries) > 0 {
			parentMsgs := compact.SliceActiveMessages(entries)
			if a.Parent.Compactor != nil {
				parentMsgs = a.Parent.Compactor.ApplyResultBudget(parentMsgs)
			}
			parentMsgs = compact.MicroCompact(parentMsgs)
			// Strip any trailing assistant message with unresolved tool_use blocks (parent's in-flight Agent call).
			for len(parentMsgs) > 0 {
				last := parentMsgs[len(parentMsgs)-1]
				if last.Role == ir.RoleAssistant && len(last.ToolUseBlocks()) > 0 {
					parentMsgs = parentMsgs[:len(parentMsgs)-1]
					continue
				}
				break
			}
			msgs = append(msgs, parentMsgs...)
		}
	}
	subPrompt := args.Prompt
	if !resuming && args.SubagentType == "Fork" {
		subPrompt = "[Fork Subtask]\n" + args.Prompt
	}
	msgs = append(msgs, ir.NewUserText(uuidv7.New(), subPrompt))

	const maxSubTurns = 12

	defer func() {
		if a.Parent.Compat != nil {
			a.Parent.Compat.RunSubagentStop(context.WithoutCancel(ctx), callCtx.SessionID, args.SubagentType)
		}
	}()

	for turn := 1; turn <= maxSubTurns; turn++ {
		exec := tool.NewStreamingExecutor(
			ctx,
			subReg,
			subPolicy,
			a.Parent.Compat,
			tool.CallContext{
				SessionID:    callCtx.SessionID + ":sub:" + agentID,
				WorkDir:      callCtx.WorkDir,
				Tracker:      callCtx.Tracker,
				EmitProgress: callCtx.EmitProgress,
				AskUser:      callCtx.AskUser,
				FS:           callCtx.FS,
			},
			func(ev ir.EngineEvent) {
				if ev.Type == ir.EventToolStart && callCtx.EmitProgress != nil {
					callCtx.EmitProgress(fmt.Sprintf("[%s] %s", args.SubagentType, ev.ToolSummary))
				}
			},
			callCtx.Approve,
		)

		resp, cost, err := a.Parent.Router.StreamChat(ctx, provider.ChatRequest{
			SessionID:       callCtx.SessionID,
			Slot:            slot,
			Model:           profile.Model,
			SystemStatic:    systemStatic,
			SystemProject:   subSystemProject,
			Tools:           specs,
			Messages:        msgs,
			ThinkingBudget:  thinkingBudgetForSlot(slot, profile, effort),
			ReasoningEffort: effort,
		}, provider.StreamCallbacks{
			OnToolUseReady: exec.Submit,
		})
		if err != nil {
			_ = exec.WaitAll()
			runErr = fmt.Errorf("subagent stream failed: %w", err)
			return finalAnswer, msgs, preservedWorktree, runErr
		}

		a.Parent.recordSubagentUsage(resp.Usage, cost)
		msgs = append(msgs, resp)
		finalAnswer = resp.PlainText()

		results := exec.WaitAll()
		if len(results) == 0 {
			break
		}
		msgs = append(msgs, ir.Message{
			ID:      uuidv7.New(),
			Role:    ir.RoleUser,
			Content: results,
		})
	}

	if strings.TrimSpace(finalAnswer) == "" {
		finalAnswer = "(Subagent finished without summary text)"
	}
	return finalAnswer, msgs, preservedWorktree, nil
}

func appendWorktreeNote(answer, note string) string {
	if strings.TrimSpace(answer) == "" {
		return note
	}
	return answer + "\n\n" + note
}

func createSubagentWorktree(ctx context.Context, dataDir, workDir, agentID string) (string, error) {
	root := filepath.Join(dataDir, "worktrees")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(root, agentID)
	out, err := runGitCommand(ctx, "-C", workDir, "worktree", "add", "--detach", path)
	if err != nil {
		return "", fmt.Errorf("git worktree add failed: %w: %s", err, strings.TrimSpace(out))
	}
	return path, nil
}

func cleanupSubagentWorktree(workDir, worktreePath string) (modified bool, err error) {
	status, statusErr := runGitCommand(context.Background(), "-C", worktreePath, "status", "--porcelain")
	if statusErr != nil {
		return true, fmt.Errorf("git worktree status failed: %w: %s", statusErr, strings.TrimSpace(status))
	}
	if strings.TrimSpace(status) != "" {
		return true, nil
	}
	out, removeErr := runGitCommand(context.Background(), "-C", workDir, "worktree", "remove", worktreePath)
	if removeErr != nil {
		return false, fmt.Errorf("git worktree remove failed: %w: %s", removeErr, strings.TrimSpace(out))
	}
	return false, nil
}

func runGitCommand(ctx context.Context, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
