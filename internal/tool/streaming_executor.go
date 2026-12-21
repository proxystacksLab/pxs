package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/projectctx"
)

// HookRunner optionally runs PreToolUse / PostToolUse shell hooks from .pxs/settings.json.
type HookRunner interface {
	RunPreToolUse(ctx context.Context, toolName string, input json.RawMessage) error
	RunPostToolUse(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool)
}

// AdvancedHookRunner extends HookRunner with structured JSON outcomes (permissionDecision,
// updatedInput, additionalContext, and continue:false stop control).
type AdvancedHookRunner interface {
	RunPreToolUseAdvanced(ctx context.Context, toolName string, input json.RawMessage) (projectctx.PreToolHookOutcome, error)
	RunPostToolUseAdvanced(ctx context.Context, toolName string, input json.RawMessage, output string, isErr bool) projectctx.PostToolHookOutcome
}

type execSlot struct {
	block  ir.ContentBlock
	result ir.ContentBlock
	done   chan struct{}
}

// StreamingExecutor implements the StreamingToolExecutor in idiomatic Go
// using a deterministic submission queue paired with a sync.RWMutex barrier:
//   - Concurrency-safe read-only tools (Read, Grep, Glob, read-only Bash) acquire RLock()
//     and start executing immediately WHILE the LLM's SSE stream is still arriving!
//   - Mutating or interactive-approval tools (Edit, Write, ApplyPatch, mutating Bash)
//     acquire Lock(), waiting for all prior in-flight reads to finish before running exclusively.
type StreamingExecutor struct {
	ctx        context.Context
	reg        *Registry
	policy     *permission.Policy
	hooks      HookRunner
	callCtx    CallContext
	emitEvent  func(ir.EngineEvent)
	askApprove ApprovalHandler

	mu         sync.Mutex
	slots      []*execSlot
	submitted  map[string]bool
	queueCh    chan *execSlot
	dispatchWG sync.WaitGroup
	rwBarrier  sync.RWMutex
	closed     bool
}

func NewStreamingExecutor(
	ctx context.Context,
	reg *Registry,
	policy *permission.Policy,
	hooks HookRunner,
	callCtx CallContext,
	emitEvent func(ir.EngineEvent),
	askApprove ApprovalHandler,
) *StreamingExecutor {
	se := &StreamingExecutor{
		ctx:        ctx,
		reg:        reg,
		policy:     policy,
		hooks:      hooks,
		callCtx:    callCtx,
		emitEvent:  emitEvent,
		askApprove: askApprove,
		submitted:  make(map[string]bool),
		queueCh:    make(chan *execSlot, 64),
	}
	se.dispatchWG.Add(1)
	go se.dispatchLoop()
	return se
}

// Submit schedules a completed tool_use block for immediate or barrier-serialized execution.
// Safe to invoke from SSE parser callbacks; duplicate IDs are ignored idempotently.
func (se *StreamingExecutor) Submit(block ir.ContentBlock) {
	if block.Type != ir.BlockToolUse || block.ID == "" {
		return
	}
	se.mu.Lock()
	if se.closed || se.submitted[block.ID] {
		se.mu.Unlock()
		return
	}
	se.submitted[block.ID] = true
	slot := &execSlot{
		block: block.Clone(),
		done:  make(chan struct{}),
	}
	se.slots = append(se.slots, slot)
	se.mu.Unlock()

	se.queueCh <- slot
}

// WaitAll closes the submission queue, waits for all parallel & exclusive tools to finish,
// and returns tool_result blocks in exact declaration order.
func (se *StreamingExecutor) WaitAll() []ir.ContentBlock {
	se.mu.Lock()
	if !se.closed {
		se.closed = true
		close(se.queueCh)
	}
	slots := append([]*execSlot(nil), se.slots...)
	se.mu.Unlock()

	se.dispatchWG.Wait()

	results := make([]ir.ContentBlock, 0, len(slots))
	for _, s := range slots {
		<-s.done
		results = append(results, s.result)
	}
	return results
}

func (se *StreamingExecutor) dispatchLoop() {
	defer se.dispatchWG.Done()
	var workers sync.WaitGroup
	defer workers.Wait()

	for slot := range se.queueCh {
		t, ok := se.reg.Lookup(slot.block.Name)
		if !ok {
			slot.result = ir.ToolResult(slot.block.ID, fmt.Sprintf("Error: unknown tool %q", slot.block.Name), true)
			close(slot.done)
			continue
		}

		permRes := se.checkPermission(t, slot.block.Input)
		canRunParallel := t.IsConcurrencySafe(slot.block.Input) && permRes.Decision == permission.DecisionAllow && !se.hasMatchingPreToolHooks(slot.block.Name)

		if canRunParallel {
			se.rwBarrier.RLock()
			workers.Add(1)
			go func(s *execSlot, tl Tool) {
				defer workers.Done()
				defer se.rwBarrier.RUnlock()
				defer close(s.done)
				s.result = se.runSingle(tl, s.block)
			}(slot, t)
		} else {
			// Exclusive barrier: blocks until all earlier RLock readers complete!
			se.rwBarrier.Lock()
			slot.result = se.runSingle(t, slot.block)
			close(slot.done)
			se.rwBarrier.Unlock()
		}
	}
}

func (se *StreamingExecutor) hasMatchingPreToolHooks(toolName string) bool {
	if se.hooks == nil {
		return false
	}
	if b, ok := se.hooks.(*projectctx.Bundle); ok {
		return b != nil && b.HasPreToolUseMatch(toolName)
	}
	return true
}

func (se *StreamingExecutor) checkPermission(t Tool, input json.RawMessage) permission.CheckResult {
	if se.policy == nil {
		return permission.CheckResult{Decision: permission.DecisionAllow}
	}
	switch t.Name() {
	case "Bash":
		var args struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(input, &args)
		return se.policy.CheckShell(args.Command)

	case "Read":
		var args struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(input, &args)
		return se.policy.CheckFileRead(args.FilePath)

	case "Glob", "Grep":
		var args struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(input, &args)
		target := strings.TrimSpace(args.Path)
		if target == "" {
			target = se.callCtx.WorkDir
		}
		return se.policy.CheckFileRead(target)

	case "Write", "Edit", "MultiEdit":
		var args struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(input, &args)
		return se.policy.CheckFileWrite(args.FilePath)

	case "NotebookEdit":
		var args struct {
			NotebookPath string `json:"notebook_path"`
		}
		_ = json.Unmarshal(input, &args)
		return se.policy.CheckFileWrite(args.NotebookPath)

	case "WebFetch":
		var args struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(input, &args)
		return se.policy.CheckWebFetch(args.URL)

	case "WebSearch":
		var args struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(input, &args)
		return se.policy.CheckWebSearch(args.Query)

	case "ApplyPatch":
		var args struct {
			Patch string `json:"patch"`
		}
		_ = json.Unmarshal(input, &args)
		for _, p := range ExtractPatchPaths(args.Patch) {
			res := se.policy.CheckFileWrite(p)
			if res.Decision != permission.DecisionAllow {
				return res
			}
		}
		return permission.CheckResult{Decision: permission.DecisionAllow}
	}

	if t.IsMutating(input) {
		if se.policy.Mode() == "plan" {
			return permission.CheckResult{
				Decision: permission.DecisionDeny,
				Reason:   "Plan mode is read-only.",
			}
		}
	}
	return permission.CheckResult{Decision: permission.DecisionAllow}
}

func (se *StreamingExecutor) runSingle(t Tool, block ir.ContentBlock) ir.ContentBlock {
	if se.ctx.Err() != nil {
		return ir.ToolResult(block.ID, "Cancelled by user.", true)
	}

	var preOutcome projectctx.PreToolHookOutcome
	if se.hooks != nil {
		var preErr error
		if adv, ok := se.hooks.(AdvancedHookRunner); ok {
			preOutcome, preErr = adv.RunPreToolUseAdvanced(se.ctx, block.Name, block.Input)
		} else {
			preErr = se.hooks.RunPreToolUse(se.ctx, block.Name, block.Input)
		}
		if len(preOutcome.UpdatedInput) > 0 {
			block.Input = preOutcome.UpdatedInput
		}
		if preErr != nil || preOutcome.PermissionDecision == "deny" || preOutcome.StopContinue {
			reason := ""
			if preErr != nil {
				reason = strings.TrimSpace(preErr.Error())
			}
			if reason == "" && preOutcome.StopContinue {
				reason = strings.TrimSpace(preOutcome.StopReason)
			}
			if reason == "" {
				reason = strings.TrimSpace(preOutcome.Reason)
			}
			if reason == "" && preOutcome.StopContinue {
				reason = "stopped by hook"
			}
			if reason == "" {
				reason = "denied"
			}
			msg := fmt.Sprintf("Blocked by PreToolUse hook: %s", reason)
			return ir.ToolResult(block.ID, msg, true)
		}
	}

	summary := t.Summarize(block.Input)
	permRes := se.checkPermission(t, block.Input)
	switch preOutcome.PermissionDecision {
	case "ask":
		if permRes.Decision == permission.DecisionAllow {
			permRes.Decision = permission.DecisionAsk
			if r := strings.TrimSpace(preOutcome.Reason); r != "" {
				permRes.Reason = r
			} else {
				permRes.Reason = "PreToolUse hook requested confirmation"
			}
		}
	case "allow":
		lowerReason := strings.ToLower(permRes.Reason)
		if permRes.Decision == permission.DecisionAsk &&
			!strings.Contains(lowerReason, "governance") &&
			!strings.Contains(lowerReason, "protected") &&
			!strings.Contains(lowerReason, "shell startup file") {
			permRes.Decision = permission.DecisionAllow
		}
	}

	switch permRes.Decision {
	case permission.DecisionDeny:
		msg := "Permission denied: " + permRes.Reason
		se.emit(ir.EngineEvent{
			Type:        ir.EventToolEnd,
			SessionID:   se.callCtx.SessionID,
			ToolCallID:  block.ID,
			ToolName:    block.Name,
			ToolSummary: summary,
			IsError:     true,
			ErrorMsg:    msg,
		})
		return ir.ToolResult(block.ID, msg, true)

	case permission.DecisionAsk:
		if se.askApprove == nil {
			msg := "Approval required (" + permRes.Reason + "), but running in non-interactive mode without --yolo."
			return ir.ToolResult(block.ID, msg, true)
		}
		previewDiff := t.PreviewDiff(se.callCtx, block.Input)
		replyCh := make(chan ir.ApprovalDecision, 1)
		req := ir.ApprovalRequest{
			ToolCallID: block.ID,
			ToolName:   block.Name,
			Summary:    summary + " (" + permRes.Reason + ")",
			Diff:       previewDiff,
			Input:      block.Input,
			ReplyCh:    replyCh,
		}
		decision := se.askApprove(se.ctx, req)
		if decision == ir.ApprovalDeny {
			msg := "User declined tool execution: " + summary
			se.emit(ir.EngineEvent{
				Type:        ir.EventToolEnd,
				SessionID:   se.callCtx.SessionID,
				ToolCallID:  block.ID,
				ToolName:    block.Name,
				ToolSummary: summary,
				IsError:     true,
				ErrorMsg:    msg,
			})
			return ir.ToolResult(block.ID, msg, true)
		}
		if decision == ir.ApprovalAllowSession && se.policy != nil && permRes.RuleKey != "" {
			se.policy.AllowForSession(permRes.RuleKey)
		}
	}

	se.emit(ir.EngineEvent{
		Type:        ir.EventToolStart,
		SessionID:   se.callCtx.SessionID,
		ToolCallID:  block.ID,
		ToolName:    block.Name,
		ToolSummary: summary,
	})

	cctx := se.callCtx
	cctx.Approve = se.askApprove
	if cctx.CanReadFile == nil && se.policy != nil {
		cctx.CanReadFile = func(absPath string) bool {
			return se.policy.CheckFileRead(absPath).Decision != permission.DecisionDeny
		}
	}
	cctx.EmitProgress = func(text string) {
		se.emit(ir.EngineEvent{
			Type:       ir.EventToolProgress,
			SessionID:  se.callCtx.SessionID,
			ToolCallID: block.ID,
			ToolName:   block.Name,
			Delta:      text,
		})
	}

	res := t.Execute(se.ctx, cctx, block.Input)

	var postOutcome projectctx.PostToolHookOutcome
	if se.hooks != nil {
		if adv, ok := se.hooks.(AdvancedHookRunner); ok {
			postOutcome = adv.RunPostToolUseAdvanced(se.ctx, block.Name, block.Input, res.Output, res.IsError)
		} else {
			se.hooks.RunPostToolUse(se.ctx, block.Name, block.Input, res.Output, res.IsError)
		}
	}

	var hookNotes []string
	if s := strings.TrimSpace(preOutcome.AdditionalContext); s != "" {
		hookNotes = append(hookNotes, s)
	}
	if s := strings.TrimSpace(postOutcome.BlockError); s != "" {
		res.IsError = true
		hookNotes = append(hookNotes, "PostToolUse hook blocked result: "+s)
	}
	if postOutcome.StopContinue {
		res.IsError = true
		sr := strings.TrimSpace(postOutcome.StopReason)
		if sr == "" {
			sr = "PostToolUse hook requested stop"
		}
		hookNotes = append(hookNotes, sr)
	}
	if s := strings.TrimSpace(postOutcome.AdditionalContext); s != "" {
		hookNotes = append(hookNotes, s)
	}
	if len(hookNotes) > 0 {
		ctxTag := "<hook-context>\n" + strings.Join(hookNotes, "\n") + "\n</hook-context>"
		if res.Output == "" {
			res.Output = ctxTag
		} else {
			res.Output = res.Output + "\n" + ctxTag
		}
	}

	se.emit(ir.EngineEvent{
		Type:        ir.EventToolEnd,
		SessionID:   se.callCtx.SessionID,
		ToolCallID:  block.ID,
		ToolName:    block.Name,
		ToolSummary: summary,
		ToolDiff:    res.Diff,
		ToolOutput:  res.Output,
		IsError:     res.IsError,
	})

	if len(res.Blocks) > 0 {
		content := make([]ir.ContentBlock, 0, len(res.Blocks)+1)
		if res.Output != "" {
			content = append(content, ir.TextBlock(res.Output))
		}
		for _, b := range res.Blocks {
			content = append(content, b.Clone())
		}
		return ir.ContentBlock{
			Type:      ir.BlockToolResult,
			ToolUseID: block.ID,
			IsError:   res.IsError,
			Content:   content,
		}
	}
	return ir.ToolResult(block.ID, res.Output, res.IsError)
}

func (se *StreamingExecutor) emit(ev ir.EngineEvent) {
	if se.emitEvent != nil {
		se.emitEvent(ev)
	}
}

// ExtractPatchPaths scans a Codex V4A patch for all Add/Delete/Update/Move file paths
// so PermissionPolicy can validate every affected target path before execution.
func ExtractPatchPaths(patch string) []string {
	var out []string
	prefixes := []string{
		"*** Add File: ",
		"*** Delete File: ",
		"*** Update File: ",
		"*** Move to: ",
	}
	start := 0
	for i := 0; i <= len(patch); i++ {
		if i == len(patch) || patch[i] == '\n' {
			line := patch[start:i]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			for _, pfx := range prefixes {
				if len(line) > len(pfx) && line[:len(pfx)] == pfx {
					out = append(out, line[len(pfx):])
				}
			}
			start = i + 1
		}
	}
	return out
}
