package compact

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/store"
)

const (
	MaxSingleToolResultBytes = 30_000
	KeepRecentToolMessages   = 6
	PrecomputeThresholdRatio = 0.65
	AutoCompactRatio         = 0.85
	MaxConsecutiveFailures   = 3
)

const compactionSystemPrompt = `CRITICAL: Respond with plain text ONLY. Do NOT call or request any tools.

You are a precision conversation state compressor for an autonomous software engineering agent (pxs).
Your summary replaces earlier conversation history so a continuing coding agent can pick up seamlessly with ZERO loss of technical state, file paths, decisions, or user constraints.

First, draft a concise chronological audit inside <analysis>...</analysis> tags verifying every user request, file read/modified, error/fix, and explicit user constraint or prohibition (note: <analysis> will be stripped automatically before storage).
Then emit the final state inside <summary>...</summary> tags using these exact Markdown sections:

1. ## Primary Goal & User Intent
   - Chronological user requests, acceptance criteria, and any verbatim user constraints or prohibitions (never attribute assistant-generated quotes to the user).
2. ## Completed File Changes & Commands
   - Exact file paths created or modified, key function/type signatures changed, and build/lint/test commands executed with their outcomes.
3. ## Key Codebase Architecture & File Paths Discovered
   - Load-bearing files, data flows, invariants, and conventions discovered so the continuing agent avoids redundant file re-reads.
4. ## Errors, Fixes & User Corrections
   - Failures or bugs encountered, root causes, how they were resolved, and any user feedback or course corrections.
5. ## Active Constraints, Decisions & Pitfalls
   - Architectural choices, security/governance boundaries, environment quirks, and approaches already ruled out.
6. ## Current State & Immediate Next Steps
   - Exact point where work paused and the concrete next action directly aligned with the user's most recent request (do not invent unrequested follow-up tasks).`

const compactedSummaryEnvelopeSuffix = "\nResume directly from this compacted session state without re-introducing yourself or recapping the summary unless asked."

type precomputedSummary struct {
	coveredMsgID string
	summaryText  string
}

// Pipeline implements the non-mutating 4-stage context compaction architecture:
//   - Stage 1: Per-result >30KB blob offload with 20-line head/tail preview
//   - Stage 2: Microcompact (clears older verbose tool_result payloads while keeping IDs paired)
//   - Stage 3: Async background precomputation on SlotFast at 65% context window
//   - Stage 4: Auto/Reactive full compaction at 85% window with 3-failure circuit breaker
type Pipeline struct {
	mu                  sync.Mutex
	dag                 *store.DAGStore
	router              *provider.Router
	consecutiveFailures int
	precompInFlight     bool
	cachedPrecomp       *precomputedSummary

	// OnBeforeCompact runs right before a compaction (trigger "manual" or "auto"), e.g. PreCompact hooks.
	OnBeforeCompact func(ctx context.Context, sessionID, trigger string)
}

func NewPipeline(dag *store.DAGStore, router *provider.Router) *Pipeline {
	return &Pipeline{
		dag:    dag,
		router: router,
	}
}

// EstimateTokens estimates context tokens, calibrating against the latest server Usage
// reported on the branch and falling back to CJK/ASCII byte estimation for trailing messages.
func EstimateTokens(msgs []ir.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == ir.RoleAssistant && m.Usage.TotalInputTokens() > 0 {
			calibrated := m.Usage.TotalInputTokens() + m.Usage.OutputTokens
			return calibrated + estimateRawSliceTokens(msgs[i+1:])
		}
	}
	return estimateRawSliceTokens(msgs)
}

func estimateRawSliceTokens(msgs []ir.Message) int {
	total := 0
	for _, m := range msgs {
		total += 6
		for _, b := range m.Content {
			total += estimateStringTokens(b.Text)
			total += estimateStringTokens(b.Thinking)
			total += len(b.Input) / 3
			for _, sub := range b.Content {
				total += estimateStringTokens(sub.Text)
			}
		}
	}
	return total
}

func estimateStringTokens(s string) int {
	if s == "" {
		return 0
	}
	byteLen := len(s)
	runeCount := utf8.RuneCountInString(s)
	asciiApprox := runeCount
	nonASCII := (byteLen - runeCount) / 2
	if nonASCII < 0 {
		nonASCII = 0
	}
	return (asciiApprox / 4) + nonASCII + 1
}

// SliceActiveMessages extracts messages strictly after the latest EntryCompactBoundary,
// prepending the boundary's structured summary as a synthetic user context message.
func SliceActiveMessages(entries []store.Entry) []ir.Message {
	startIdx := 0
	var boundarySummary string
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == ir.EntryCompactBoundary {
			startIdx = i + 1
			boundarySummary = entries[i].Summary
			break
		}
	}

	var msgs []ir.Message
	if strings.TrimSpace(boundarySummary) != "" {
		msgs = append(msgs, ir.Message{
			ID:     "compact_summary",
			Role:   ir.RoleUser,
			IsMeta: true,
			Content: []ir.ContentBlock{
				ir.TextBlock("<conversation_summary>\n" + boundarySummary + "\n</conversation_summary>" + compactedSummaryEnvelopeSuffix),
			},
		})
	}
	for _, e := range entries[startIdx:] {
		if e.Kind == ir.EntryMessage && e.Message != nil {
			msgs = append(msgs, e.Message.Clone())
		}
	}
	return msgs
}

// ApplyResultBudget (Stage 1) offloads oversized tool outputs (>30KB) to content-addressed
// disk blobs on a cloned view so live messages never blow up the context window.
func (p *Pipeline) ApplyResultBudget(msgs []ir.Message) []ir.Message {
	out := make([]ir.Message, len(msgs))
	for i := range msgs {
		cp := msgs[i].Clone()
		for j := range cp.Content {
			b := &cp.Content[j]
			if b.Type != ir.BlockToolResult {
				continue
			}
			txt := b.ResultText()
			if len(txt) <= MaxSingleToolResultBytes {
				continue
			}
			blobPath := "(in-memory)"
			if p.dag != nil {
				if saved, err := p.dag.WriteBlob(txt); err == nil {
					blobPath = saved
				}
			}
			preview := headTailPreview(txt, 20, blobPath)
			b.Text = ""
			b.Content = []ir.ContentBlock{ir.TextBlock(preview)}
		}
		out[i] = cp
	}
	return out
}

// MicroCompact (Stage 2) replaces verbose older tool_result payloads outside the most recent
// KeepRecentToolMessages turns while strictly preserving tool_use_id pairing.
func MicroCompact(msgs []ir.Message) []ir.Message {
	var toolMsgIndices []int
	for i, m := range msgs {
		for _, b := range m.Content {
			if b.Type == ir.BlockToolResult {
				toolMsgIndices = append(toolMsgIndices, i)
				break
			}
		}
	}
	if len(toolMsgIndices) <= KeepRecentToolMessages {
		return msgs
	}

	cutoffIdx := toolMsgIndices[len(toolMsgIndices)-KeepRecentToolMessages]
	out := make([]ir.Message, len(msgs))
	for i := range msgs {
		cp := msgs[i].Clone()
		if i < cutoffIdx {
			for j := range cp.Content {
				b := &cp.Content[j]
				if b.Type == ir.BlockToolResult && !b.IsError && len(b.ResultText()) > 600 {
					b.Text = ""
					b.Content = []ir.ContentBlock{
						ir.TextBlock("[Earlier tool output cleared by microcompact; call Read/Grep again if details are needed]"),
					}
				}
			}
		}
		out[i] = cp
	}
	return out
}

// MaybeStartPrecompute (Stage 3) asynchronously summarizes older turns on SlotFast
// once context usage crosses 65% (or enters the 50K remaining-headroom window) so Stage 4 completes near-instantly.
func (p *Pipeline) MaybeStartPrecompute(ctx context.Context, sessionID string, msgs []ir.Message, contextWindow int) {
	if contextWindow <= 0 || len(msgs) < 8 {
		return
	}
	est := EstimateTokens(msgs)
	near50KCap := contextWindow > 80_000 && (contextWindow-est) <= 50_000
	if float64(est) < float64(contextWindow)*PrecomputeThresholdRatio && !near50KCap {
		return
	}

	splitIdx := findSafeSplitIndex(msgs, 4)
	if splitIdx <= 1 {
		return
	}
	targetID := msgs[splitIdx-1].ID

	p.mu.Lock()
	if p.precompInFlight || p.consecutiveFailures >= MaxConsecutiveFailures {
		p.mu.Unlock()
		return
	}
	if p.cachedPrecomp != nil && p.cachedPrecomp.coveredMsgID == targetID {
		p.mu.Unlock()
		return
	}
	p.precompInFlight = true
	prefixCopy := cloneMessages(msgs[:splitIdx])
	p.mu.Unlock()

	go func() {
		defer func() {
			p.mu.Lock()
			p.precompInFlight = false
			p.mu.Unlock()
		}()

		summary, err := p.runSummarizer(ctx, sessionID, prefixCopy)
		if err != nil || strings.TrimSpace(summary) == "" {
			return
		}
		p.mu.Lock()
		p.cachedPrecomp = &precomputedSummary{
			coveredMsgID: targetID,
			summaryText:  summary,
		}
		p.mu.Unlock()
	}()
}

// CompactIfNeeded (Stage 4) checks whether estimated tokens exceed 85% of contextWindow
// (or force == true), writes an immutable EntryCompactBoundary to DAGStore, and returns
// the newly compacted message slice. Protected by a 3-consecutive-failure circuit breaker.
func (p *Pipeline) CompactIfNeeded(
	ctx context.Context,
	sessionID string,
	entries []store.Entry,
	msgs []ir.Message,
	contextWindow int,
	force bool,
	emit func(ir.EngineEvent),
) ([]ir.Message, bool, error) {
	if len(msgs) < 4 {
		return msgs, false, nil
	}
	estBefore := EstimateTokens(msgs)
	if !force {
		if contextWindow <= 0 || float64(estBefore) < float64(contextWindow)*AutoCompactRatio {
			return msgs, false, nil
		}
		p.mu.Lock()
		tripped := p.consecutiveFailures >= MaxConsecutiveFailures
		p.mu.Unlock()
		if tripped {
			// Circuit breaker open: skip wasteful compaction API calls after 3 consecutive failures!
			return msgs, false, nil
		}
	}

	keepTail := 4
	if force && len(msgs) <= 6 {
		keepTail = 2
	}
	splitIdx := findSafeSplitIndex(msgs, keepTail)
	if splitIdx <= 0 {
		splitIdx = len(msgs)
	}

	reason := "auto_threshold"
	if force {
		reason = "manual_or_reactive"
	}
	if p.OnBeforeCompact != nil {
		trigger := "auto"
		if force {
			trigger = "manual"
		}
		p.OnBeforeCompact(ctx, sessionID, trigger)
	}
	if emit != nil {
		emit(ir.EngineEvent{
			Type:          ir.EventCompactStart,
			SessionID:     sessionID,
			CompactReason: reason,
			TokensBefore:  estBefore,
		})
	}

	// Check if Stage 3 background precomputer already summarized this exact prefix!
	var summary string
	coveredID := msgs[splitIdx-1].ID
	p.mu.Lock()
	if p.cachedPrecomp != nil && p.cachedPrecomp.coveredMsgID == coveredID {
		summary = p.cachedPrecomp.summaryText
		p.cachedPrecomp = nil
	}
	p.mu.Unlock()

	if summary == "" {
		var err error
		summary, err = p.runSummarizer(ctx, sessionID, msgs[:splitIdx])
		if err != nil {
			p.mu.Lock()
			p.consecutiveFailures++
			p.mu.Unlock()
			return msgs, false, err
		}
	}

	p.mu.Lock()
	p.consecutiveFailures = 0
	p.mu.Unlock()

	// Locate corresponding entry ID in DAGStore so we place EntryCompactBoundary accurately
	parentEntryID := findEntryIDByMsgID(entries, coveredID)
	if p.dag != nil && sessionID != "" {
		if splitIdx == len(msgs) {
			_, _ = p.dag.Append(sessionID, store.Entry{
				Kind:    ir.EntryCompactBoundary,
				Summary: summary,
			})
		} else if parentEntryID != "" {
			// Append boundary and re-append preserved tail messages cleanly onto the new boundary head
			tailMsgs := cloneMessages(msgs[splitIdx:])
			_, _ = p.dag.Append(sessionID, store.Entry{
				Kind:    ir.EntryCompactBoundary,
				Summary: summary,
			})
			for _, tm := range tailMsgs {
				cp := tm.Clone()
				cp.ID = uuidv7.New()
				_, _ = p.dag.Append(sessionID, store.Entry{
					Kind:    ir.EntryMessage,
					Message: &cp,
				})
			}
		}
	}

	var compacted []ir.Message
	compacted = append(compacted, ir.Message{
		ID:     "compact_summary",
		Role:   ir.RoleUser,
		IsMeta: true,
		Content: []ir.ContentBlock{
			ir.TextBlock("<conversation_summary>\n" + summary + "\n</conversation_summary>" + compactedSummaryEnvelopeSuffix),
		},
	})
	compacted = append(compacted, cloneMessages(msgs[splitIdx:])...)

	estAfter := EstimateTokens(compacted)
	if emit != nil {
		emit(ir.EngineEvent{
			Type:          ir.EventCompactEnd,
			SessionID:     sessionID,
			CompactReason: reason,
			TokensBefore:  estBefore,
			TokensAfter:   estAfter,
		})
	}
	return compacted, true, nil
}

// findSafeSplitIndex picks a split point leaving ~keepTail recent messages while NEVER
// splitting an assistant tool_use message from its immediately following user tool_result message!
func findSafeSplitIndex(msgs []ir.Message, keepTail int) int {
	target := len(msgs) - keepTail
	if target <= 1 {
		return len(msgs)
	}
	for idx := target; idx > 1; idx-- {
		firstKept := msgs[idx]
		// Cannot start kept tail with a tool_result user message whose tool_use was summarized away!
		hasToolResult := false
		for _, b := range firstKept.Content {
			if b.Type == ir.BlockToolResult {
				hasToolResult = true
				break
			}
		}
		if !hasToolResult && firstKept.Role == ir.RoleUser {
			return idx
		}
	}
	return len(msgs)
}

func (p *Pipeline) runSummarizer(ctx context.Context, sessionID string, prefix []ir.Message) (string, error) {
	var transcript strings.Builder
	for _, m := range prefix {
		fmt.Fprintf(&transcript, "[%s]\n", strings.ToUpper(string(m.Role)))
		for _, b := range m.Content {
			switch b.Type {
			case ir.BlockText:
				transcript.WriteString(b.Text + "\n")
			case ir.BlockToolUse:
				fmt.Fprintf(&transcript, "Tool Call: %s(%s)\n", b.Name, truncateStr(string(b.Input), 300))
			case ir.BlockToolResult:
				fmt.Fprintf(&transcript, "Tool Result: %s\n", truncateStr(b.ResultText(), 500))
			}
		}
		transcript.WriteByte('\n')
	}

	promptText := "Summarize the following coding session transcript concisely and accurately (plain text only — emit <analysis>...</analysis> followed by <summary>...</summary>, and do NOT call tools):\n\n" + transcript.String()
	req := provider.ChatRequest{
		SessionID:    sessionID,
		Slot:         provider.SlotFast,
		SystemStatic: compactionSystemPrompt,
		Messages: []ir.Message{
			ir.NewUserText(uuidv7.New(), promptText),
		},
		MaxTokens: 4096,
	}
	resp, _, err := p.router.StreamChat(ctx, req, provider.StreamCallbacks{})
	if err != nil {
		return "", err
	}
	return FormatCompactSummary(resp.PlainText()), nil
}

// FormatCompactSummary strips any <analysis>...</analysis> drafting scratchpad and
// extracts the inner <summary>...</summary> payload when present.
func FormatCompactSummary(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		start := strings.Index(s, "<analysis>")
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], "</analysis>")
		if end < 0 {
			break
		}
		s = strings.TrimSpace(s[:start] + s[start+end+len("</analysis>"):])
	}
	if start := strings.Index(s, "<summary>"); start >= 0 {
		inner := s[start+len("<summary>"):]
		if end := strings.LastIndex(inner, "</summary>"); end >= 0 {
			return strings.TrimSpace(inner[:end])
		}
	}
	return strings.TrimSpace(s)
}

func headTailPreview(txt string, nLines int, blobPath string) string {
	lines := strings.Split(txt, "\n")
	if len(lines) <= nLines*2 {
		return txt[:MaxSingleToolResultBytes] + fmt.Sprintf("\n... [full %d bytes saved at %s]", len(txt), blobPath)
	}
	var headSB, tailSB strings.Builder
	for i := 0; i < nLines; i++ {
		fmt.Fprintf(&headSB, "%6d\t%s\n", i+1, lines[i])
	}
	tailStart := len(lines) - nLines
	for i := tailStart; i < len(lines); i++ {
		fmt.Fprintf(&tailSB, "%6d\t%s\n", i+1, lines[i])
	}
	return fmt.Sprintf(
		"%s\n... [%d lines / %d bytes offloaded to %s — use Read or Grep on that path to inspect specific sections] ...\n\n%s",
		strings.TrimRight(headSB.String(), "\n"), len(lines)-2*nLines, len(txt), blobPath, strings.TrimRight(tailSB.String(), "\n"),
	)
}

func findEntryIDByMsgID(entries []store.Entry, msgID string) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Message != nil && entries[i].Message.ID == msgID {
			return entries[i].ID
		}
	}
	return ""
}

func cloneMessages(in []ir.Message) []ir.Message {
	out := make([]ir.Message, len(in))
	for i := range in {
		out[i] = in[i].Clone()
	}
	return out
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "...[clipped]"
}
