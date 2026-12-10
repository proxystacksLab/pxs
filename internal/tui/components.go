package tui

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/provider"
)

// spinner glyphs (mirrors packages/.../Spinner/utils.ts).
var spinnerFrames = []string{"·", "✢", "✳", "✶", "✻", "✽", "✶", "✳", "✢"}

type SlashCommand struct {
	Name        string
	Description string
	HasArg      bool
}

var BuiltinSlashCommands = []SlashCommand{
	{Name: "/help", Description: "Show keyboard shortcuts & slash commands"},
	{Name: "/mode", Description: "Select permission mode (default, auto-edit, plan, bypass)", HasArg: true},
	{Name: "/bypass", Description: "Toggle bypass permissions mode (⏵⏵ bypass permissions on)", HasArg: true},
	{Name: "/preset", Description: "Switch 3-slot ProxyStacks preset (hybrid, flagship, ...)", HasArg: true},
	{Name: "/model", Description: "Pick or override Fast/Main/Plan slot models", HasArg: true},
	{Name: "/effort", Description: "Select reasoning effort (low, medium, high, max, off, auto)", HasArg: true},
	{Name: "/sandbox", Description: "Toggle OS command sandboxing", HasArg: true},
	{Name: "/resume", Description: "Pick and resume a saved DAG session", HasArg: true},
	{Name: "/undo", Description: "Rollback last turn's conversation & workspace files"},
	{Name: "/rewind", Description: "Rewind conversation and workspace to a turn checkpoint"},
	{Name: "/diff", Description: "Show colored unified diff of session file changes"},
	{Name: "/compact", Description: "Compact conversation history via Fast slot"},
	{Name: "/cost", Description: "Show token usage, cache hit ratio & ProxyStacks savings"},
	{Name: "/context", Description: "Show context-window usage breakdown"},
	{Name: "/doctor", Description: "Check workspace, sandbox, gateway, MCP & instructions health"},
	{Name: "/review", Description: "Review current git status and diff for bugs", HasArg: true},
	{Name: "/todo", Description: "Display active task checklist"},
	{Name: "/init", Description: "Analyze the codebase and create/update AGENTS.md"},
	{Name: "/memory", Description: "Show memory files · prefix a prompt with # to save a note"},
	{Name: "/bashes", Description: "List background shells (Bash run_in_background)"},
	{Name: "/thinking", Description: "Toggle full reasoning trace display (Ctrl+O)"},
	{Name: "/vim", Description: "Toggle Vim modal editing (NORMAL / INSERT)", HasArg: true},
	{Name: "/mcp", Description: "List connected MCP servers and discovered tools"},
	{Name: "/share", Description: "Export session HTML replay card & ProxyStacks share link", HasArg: true},
	{Name: "/status", Description: "Show session, model, permission, MCP & balance status"},
	{Name: "/config", Description: "Show effective configuration with secrets masked"},
	{Name: "/permissions", Description: "List or add session permission rules", HasArg: true},
	{Name: "/hooks", Description: "List configured lifecycle hook counts"},
	{Name: "/agents", Description: "List built-in and custom subagents"},
	{Name: "/add-dir", Description: "Add an additional workspace directory", HasArg: true},
	{Name: "/export", Description: "Export conversation as Markdown", HasArg: true},
	{Name: "/output-style", Description: "Select or set the response output style", HasArg: true},
	{Name: "/statusline", Description: "Set a custom status-line command or turn it off", HasArg: true},
	{Name: "/login", Description: "Save ProxyStacks API key for this session", HasArg: true},
	{Name: "/logout", Description: "Remove saved ProxyStacks credentials"},
	{Name: "/btw", Description: "Ask a quick side question without adding to session history", HasArg: true},
	{Name: "/copy", Description: "Copy last assistant response (or '/copy code' / '/copy N') to clipboard", HasArg: true},
	{Name: "/rename", Description: "Rename the current session title", HasArg: true},
	{Name: "/fork", Description: "Fork the current conversation into a new session ID", HasArg: true},
	{Name: "/commit", Description: "Inspect git changes and create a well-crafted commit", HasArg: true},
	{Name: "/pr-comments", Description: "Fetch GitHub PR review comments via gh and address them", HasArg: true},
	{Name: "/security-review", Description: "Audit pending git changes for security vulnerabilities", HasArg: true},
	{Name: "/theme", Description: "Switch TUI color theme: dark, light, or daltonized", HasArg: true},
	{Name: "/terminal-setup", Description: "Configure Shift+Enter newline keybinding for your terminal", HasArg: false},
	{Name: "/clear", Description: "Clear screen and redraw header"},
	{Name: "/exit", Description: "Exit pxs"},
}

type PopupItem struct {
	Label       string
	Description string
	Value       string
}

func FilterSlashCommands(query string) []PopupItem {
	return FilterSlashCommandsWithCustom(query, nil)
}

func FilterSlashCommandsWithCustom(query string, custom []projectctx.CustomCommand) []PopupItem {
	q := strings.ToLower(strings.TrimSpace(query))
	type cand struct {
		item PopupItem
		name string
	}
	var all []cand
	seen := make(map[string]bool, len(BuiltinSlashCommands))
	for _, sc := range BuiltinSlashCommands {
		seen[strings.ToLower(sc.Name)] = true
		all = append(all, cand{
			item: PopupItem{Label: sc.Name, Description: sc.Description, Value: sc.Name},
			name: strings.TrimPrefix(sc.Name, "/"),
		})
	}
	for _, cc := range custom {
		slashName := "/" + cc.Name
		if seen[strings.ToLower(slashName)] {
			continue
		}
		all = append(all, cand{
			item: PopupItem{Label: slashName, Description: cc.Description, Value: slashName},
			name: strings.ToLower(cc.Name),
		})
	}
	// Prefix matches rank ahead of substring matches (e.g. "sh" -> /share before /bashes).
	var prefix, substr []PopupItem
	for _, c := range all {
		switch {
		case q == "" || strings.HasPrefix(c.name, q):
			prefix = append(prefix, c.item)
		case strings.Contains(c.name, q):
			substr = append(substr, c.item)
		}
	}
	return append(prefix, substr...)
}

// TurnViewState holds transient UI state during an active streaming turn.
type TurnViewState struct {
	StartedAt     time.Time
	Phase         string // "Thinking", "Writing", "Running", "Compacting"
	SpinnerIdx    int
	StreamTokens  int
	ActiveTools   []string
	ThinkingBuf   strings.Builder
	ThinkingStart time.Time
	InThinking    bool
	QueuedSteers  []string
}

// RenderWelcomeBox renders the borderless CondensedLogo header:
// 3-line Pix pixel sprite on the left + 3 minimal metadata lines on the right.
func RenderWelcomeBox(se *engine.SessionEngine, cols int) []string {
	textWidth := maxInt(cols-15, 20)

	branch := detectGitBranch(se.Cfg.WorkDir)
	cwdDisp := shortenHomePath(se.Cfg.WorkDir)
	if branch != "" {
		cwdDisp += " (" + branch + ")"
	}
	cwdDisp = TruncateANSI(cwdDisp, textWidth, "…")

	modelLine := fmt.Sprintf("%s · %s · %s",
		shortModelName(se.Cfg.Slots.Main),
		se.Cfg.Preset,
		shortenURL(se.Cfg.BaseURL),
	)
	modelLine = TruncateANSI(modelLine, textWidth, "…")

	pix := [3]string{
		" " + ColCoral + "█▄   ▄█" + ColReset + " ",
		ColCoral + "▐█" + ColMascotBg + "▛███▜" + ColReset + ColCoral + "█▌" + ColReset,
		" " + ColCoral + "▜▛▀▀▀▜▛" + ColReset + " ",
	}

	info := [3]string{
		ColBright + ColBold + "ProxyStacks Code" + ColReset + " " + ColInactive + "v" + config.Version + ColReset,
		ColInactive + modelLine + ColReset,
		ColInactive + cwdDisp + ColReset,
	}

	lines := []string{
		"",
		" " + pix[0] + "  " + info[0],
		" " + pix[1] + "  " + info[1],
		" " + pix[2] + "  " + info[2],
	}
	if se.Cfg.APIKey == "" {
		lines = append(lines, " "+ColAmber+"⚠ No API key configured · run /login <sk-...>"+ColReset)
	}
	return lines
}

// RenderStatusTexts builds the left mode/shortcut hint and right subtle telemetry for PromptInputFooter.
func RenderStatusTexts(se *engine.SessionEngine, isEmpty, isBash, isLoading bool, flashNotice string) (left, right string) {
	mode := se.Policy.Mode()
	if flashNotice != "" {
		left = ColInactive + flashNotice + ColReset
	} else if isBash {
		left = ColBashBorder + "! for bash mode" + ColReset
	} else {
		switch mode {
		case config.PermAutoEdit:
			left = ColAutoAccept + "⏵⏵ accept edits on" + ColInactive + " (shift+tab to cycle)" + ColReset
		case config.PermPlanOnly:
			left = ColPlanMode + "⏸ plan mode on" + ColInactive + " (shift+tab to cycle)" + ColReset
		case config.PermYolo:
			left = ColRed + "⏵⏵ bypass permissions on" + ColInactive + " (shift+tab to cycle)" + ColReset
		default:
			if isLoading {
				left = ColInactive + "esc to interrupt" + ColReset
			} else if isEmpty {
				left = ColInactive + "? for shortcuts" + ColReset
			}
		}
		if isLoading && mode != config.PermDefault {
			left += ColInactive + " · esc to interrupt" + ColReset
		}
	}

	activeSlot := provider.SlotMain
	if mode == config.PermPlanOnly {
		activeSlot = provider.SlotPlan
	}
	fullModel := se.Router.ModelForSlot(activeSlot)
	model := shortModelName(fullModel)
	if custom := cachedCustomStatusLine(se, fullModel); custom != "" {
		left = custom
	}
	_, _, pct := se.ContextUsage()
	_, cost := se.Totals()

	parts := []string{
		ColInactive + model + ColReset,
		fmt.Sprintf("%sContext %s%d%%%s", ColInactive, contextColor(pct), pct, ColReset),
	}
	if effort := strings.TrimSpace(se.Cfg.ReasoningEffort); effort != "" {
		parts = append(parts, ColInactive+"effort "+effort+ColReset)
	}
	if cost.ActualCostUSD > 0 {
		parts = append(parts, fmt.Sprintf("%s$%.3f%s", ColInactive, cost.ActualCostUSD, ColReset))
	}
	if bal := se.Router.LastBalanceUSD(); bal != nil {
		if *bal < 0.50 {
			balStr := fmt.Sprintf("%s⚠ Bal $%.2f (low)%s", ColAmber, *bal, ColReset)
			if topup := se.Router.LastTopupURL(); topup != "" {
				balStr += ColInactive + " " + topup + ColReset
			}
			parts = append(parts, balStr)
		} else {
			parts = append(parts, fmt.Sprintf("%sBal $%.2f%s", ColInactive, *bal, ColReset))
		}
	}
	right = strings.Join(parts, ColSubtle+" │ "+ColReset)
	return left, right
}

func withVimStatusBadge(ed *Editor, left string) string {
	if ed == nil {
		return left
	}
	badge := ed.VimStatusBadge()
	if badge == "" {
		return left
	}
	col := ColCyan
	if badge == "NORMAL" {
		col = ColAmber
	}
	vimBadge := col + "[VIM:" + badge + "]" + ColReset
	if left == "" {
		return vimBadge
	}
	return vimBadge + " " + left
}

type composerVisualLine struct {
	text string
	orig int
}

// RenderComposer renders the borderless-side PromptInput (top/bottom horizontal rules,
// `❯ ` prompt at col 0, mutually exclusive suggestions/help/footer below), returning cursor coords.
func RenderComposer(
	ed *Editor,
	mode config.PermissionMode,
	cols int,
	isLoading bool,
	submitCount int,
	helpOpen bool,
	popupKind string,
	popupItems []PopupItem,
	popupIdx int,
	queuedSteers []string,
	statusLeft, statusRight string,
) (lines []string, cursorRow int, cursorCol int) {
	ruleW := cols - 1
	if ruleW < 30 {
		ruleW = 30
	}
	ruleCol := ColPromptBorder
	promptGlyph := ColText + "❯ " + ColReset
	if isLoading {
		promptGlyph = ColInactive + "❯ " + ColReset
	}
	if ed.IsBashMode() {
		ruleCol = ColBashBorder
		promptGlyph = ColBashBorder + "! " + ColReset
	}
	_ = mode

	// Queued steering messages appear right above the prompt divider
	for _, q := range queuedSteers {
		lines = append(lines, "  "+ColSubtle+"❯ "+ColInactive+TruncateANSI(q, ruleW-6, "…")+ColReset)
	}

	rule := ruleCol + strings.Repeat("─", ruleW) + ColReset
	lines = append(lines, rule)

	innerW := maxInt(ruleW-2, 16)
	visLines, curVisRow, curVisCol := layoutEditorRows(ed, innerW)

	const maxComposerRows = 8
	startIdx := 0
	if len(visLines) > maxComposerRows {
		startIdx = curVisRow - maxComposerRows/2
		if startIdx < 0 {
			startIdx = 0
		}
		if startIdx+maxComposerRows > len(visLines) {
			startIdx = len(visLines) - maxComposerRows
		}
	}
	endIdx := minInt(startIdx+maxComposerRows, len(visLines))

	if startIdx > 0 {
		lines = append(lines, fmt.Sprintf("  %s↑ %d more lines%s", ColInactive, startIdx, ColReset))
	}

	for idx := startIdx; idx < endIdx; idx++ {
		prefix := "  "
		if idx == 0 {
			prefix = promptGlyph
		}
		content := visLines[idx].text
		if ed.IsEmpty() && idx == 0 && !isLoading && submitCount == 0 {
			content = ColInactive + `Try "explain this codebase" or "run tests and fix failures"` + ColReset
		}
		if idx == curVisRow {
			cursorRow = len(lines)
			cursorCol = 2 + curVisCol
		}
		lines = append(lines, prefix+content)
	}

	if endIdx < len(visLines) {
		lines = append(lines, fmt.Sprintf("  %s↓ %d more lines%s", ColInactive, len(visLines)-endIdx, ColReset))
	}

	lines = append(lines, rule)

	// Footer slot (suggestions -> help menu -> standard status line)
	if len(popupItems) > 0 {
		const maxPopup = 5
		pStart := 0
		if popupIdx >= maxPopup {
			pStart = popupIdx - maxPopup + 1
		}
		pEnd := minInt(pStart+maxPopup, len(popupItems))
		nameW := minInt(22, maxInt(14, ruleW/3))
		for i := pStart; i < pEnd; i++ {
			it := popupItems[i]
			selected := i == popupIdx
			if popupKind == "at" {
				lbl := strings.TrimPrefix(it.Label, "@")
				if selected {
					lines = append(lines, "  "+ColSuggestion+ColBold+"+ "+TruncateANSI(lbl, ruleW-6, "…")+ColReset)
				} else {
					lines = append(lines, "  "+ColInactive+"+ "+TruncateANSI(lbl, ruleW-6, "…")+ColReset)
				}
				continue
			}
			paddedName := PadRightANSI(it.Label, nameW)
			descW := maxInt(ruleW-nameW-6, 10)
			desc := TruncateANSI(it.Description, descW, "…")
			if selected {
				lines = append(lines, "  "+ColSuggestion+ColBold+paddedName+ColReset+"  "+ColSuggestion+desc+ColReset)
			} else {
				lines = append(lines, "  "+ColInactive+paddedName+"  "+desc+ColReset)
			}
		}
	} else if helpOpen {
		lines = append(lines, renderHelpColumns(ruleW)...)
	} else {
		statusLeft = withVimStatusBadge(ed, statusLeft)
		if statusLeft != "" || statusRight != "" {
			lines = append(lines, PadBetween("  "+statusLeft, statusRight+" ", ruleW))
		}
	}

	return lines, cursorRow, cursorCol
}

func renderHelpColumns(ruleW int) []string {
	c1 := []string{"! for bash mode", "/ for commands", "@ for file paths"}
	c2 := []string{"shift+tab to cycle modes", "\\+enter for newline", "double tap esc to clear"}
	c3 := []string{"ctrl+r history · ctrl+g editor", "ctrl+v paste image/text · ctrl+o thinking", "/rewind rollback · /doctor health"}

	if ruleW < 76 {
		var out []string
		for _, s := range append(c1, append(c2, c3...)...) {
			out = append(out, "  "+ColInactive+s+ColReset)
		}
		return out
	}
	out := make([]string, 3)
	for i := 0; i < 3; i++ {
		row := "  " + PadRightANSI(c1[i], 22) + PadRightANSI(c2[i], 28) + c3[i]
		out[i] = ColInactive + TruncateANSI(row, ruleW, "…") + ColReset
	}
	return out
}

func layoutEditorRows(ed *Editor, innerW int) (vis []composerVisualLine, curRow, curCol int) {
	edLines := ed.Lines()
	erow, ecol := ed.Cursor()

	for rIdx, runes := range edLines {
		if len(runes) == 0 {
			if rIdx == erow {
				curRow = len(vis)
				curCol = 0
			}
			vis = append(vis, composerVisualLine{text: "", orig: rIdx})
			continue
		}
		var chunk strings.Builder
		colW := 0
		for cIdx, r := range runes {
			rw := RuneWidth(r)
			if colW+rw > innerW && colW > 0 {
				vis = append(vis, composerVisualLine{text: chunk.String(), orig: rIdx})
				chunk.Reset()
				colW = 0
			}
			if rIdx == erow && cIdx == ecol {
				curRow = len(vis)
				curCol = colW
			}
			chunk.WriteRune(r)
			colW += rw
		}
		if rIdx == erow && ecol == len(runes) {
			curRow = len(vis)
			curCol = colW
		}
		vis = append(vis, composerVisualLine{text: chunk.String(), orig: rIdx})
	}
	return vis, curRow, curCol
}

// RenderActiveTurnLive builds the stacked live region during an active turn:
// streaming preview + in-flight tools + glimmer spinner + persistent bottom composer.
func RenderActiveTurnLive(
	st *TurnViewState,
	mdLive []string,
	se *engine.SessionEngine,
	ed *Editor,
	cols int,
	submitCount int,
	helpOpen bool,
	popupKind string,
	popupItems []PopupItem,
	popupIdx int,
	flashNotice string,
) (lines []string, cursorRow int, cursorCol int) {
	maxW := maxInt(cols-2, 24)

	// 1. Live partial markdown output (if streaming text)
	if len(mdLive) > 0 {
		lines = append(lines, mdLive...)
	}

	// 2. Active in-flight tools
	for _, ts := range st.ActiveTools {
		lines = append(lines, "")
		lines = append(lines, FormatToolCallHeader("", ts, se.Cfg.WorkDir, false)+ColInactive+"…"+ColReset)
	}

	// 3. Active Todo checklist
	if se.TodoTool != nil {
		for _, it := range se.TodoTool.Items() {
			switch it.Status {
			case "completed":
				lines = append(lines, "  "+ColGreen+"✔ "+ColInactive+TruncateANSI(it.Content, maxW-5, "…")+ColReset)
			case "in_progress":
				lines = append(lines, "  "+ColAmber+"◐ "+ColText+TruncateANSI(it.Content, maxW-5, "…")+ColReset)
			default:
				lines = append(lines, "  "+ColSubtle+"☐ "+ColInactive+TruncateANSI(it.Content, maxW-5, "…")+ColReset)
			}
		}
	}

	// 4. Glimmer Spinner Row (SpinnerAnimationRow style)
	lines = append(lines, "")
	glyph := spinnerFrames[st.SpinnerIdx%len(spinnerFrames)]
	verb := st.Phase
	if verb == "" {
		verb = "Thinking"
	}
	verbText := verb + "…"
	glimmerSpan := len([]rune(verbText)) + 10
	glimmerPos := (st.SpinnerIdx % glimmerSpan) - 4

	var statusParts []string
	elapsedSec := int(time.Since(st.StartedAt).Seconds())
	if elapsedSec >= 2 {
		statusParts = append(statusParts, fmt.Sprintf("%ds", elapsedSec))
	}
	if st.StreamTokens > 0 {
		statusParts = append(statusParts, fmt.Sprintf("↓ %d tokens", st.StreamTokens))
	}
	if st.InThinking {
		statusParts = append(statusParts, "thinking")
	}
	statusSuffix := ""
	if len(statusParts) > 0 {
		statusSuffix = " " + ColInactive + "(" + strings.Join(statusParts, " · ") + ")" + ColReset
	}

	spinnerLine := ColCoral + glyph + " " + ColReset +
		RenderGlimmerText(verbText, glimmerPos, ColCoral, ColCoralShimmer) +
		statusSuffix
	lines = append(lines, spinnerLine)
	lines = append(lines, "")

	// 5. Persistent anchored composer below spinner
	left, right := RenderStatusTexts(se, ed.IsEmpty(), ed.IsBashMode(), true, flashNotice)
	compLines, cRow, cCol := RenderComposer(
		ed, se.Policy.Mode(), cols, true, submitCount, helpOpen,
		popupKind, popupItems, popupIdx, st.QueuedSteers, left, right,
	)
	cursorRow = len(lines) + cRow
	cursorCol = cCol
	lines = append(lines, compLines...)
	return lines, cursorRow, cursorCol
}

// RenderApprovalModal renders the clean horizontal-rule permission confirmation dialog.
func RenderApprovalModal(req ir.ApprovalRequest, selectedIdx int, workDir string, cols int) []string {
	ruleW := maxInt(cols-1, 36)
	lines := []string{
		"",
		ColPermission + strings.Repeat("─", ruleW) + ColReset,
		" " + ColPermission + ColBold + "Do you want to allow this action?" + ColReset,
		" " + ColText + TruncateANSI(shortenSummaryWorkDir(req.Summary, workDir), ruleW-2, "…") + ColReset,
	}

	if strings.TrimSpace(req.Diff) != "" {
		diffLines, _, _ := FormatInlineDiff(req.Diff, ruleW)
		if len(diffLines) > 12 {
			omitted := len(diffLines) - 12
			diffLines = append(diffLines[:12], "  "+ColInactive+fmt.Sprintf("… (+%d more lines)", omitted)+ColReset)
		}
		lines = append(lines, "")
		lines = append(lines, diffLines...)
	}

	options := []string{
		"1. Yes (y)",
		"2. Yes, allow similar in this session (a)",
		"3. Yes, and bypass permissions (b)",
		"4. No (n / esc)",
	}
	lines = append(lines, "")
	for i, opt := range options {
		if i == selectedIdx {
			lines = append(lines, " "+ColPermission+"❯ "+ColBright+ColBold+opt+ColReset)
		} else {
			lines = append(lines, "   "+ColInactive+opt+ColReset)
		}
	}
	lines = append(lines, "")
	lines = append(lines, " "+ColInactive+"Enter to confirm · y/a/b/n shortcuts"+ColReset)
	return lines
}

// RenderSelectorModal renders an interactive arrow-key picker for /mode, /preset, or /resume.
func RenderSelectorModal(title string, items []PopupItem, selectedIdx int, cols int) []string {
	ruleW := maxInt(cols-1, 36)
	lines := []string{
		"",
		ColPermission + strings.Repeat("─", ruleW) + ColReset,
		" " + ColPermission + ColBold + title + ColReset,
		"",
	}

	const maxVis = 8
	start := 0
	if selectedIdx >= maxVis {
		start = selectedIdx - maxVis + 1
	}
	end := minInt(start+maxVis, len(items))
	nameW := minInt(24, maxInt(14, ruleW/3))
	for i := start; i < end; i++ {
		it := items[i]
		lbl := PadRightANSI(it.Label, nameW)
		desc := TruncateANSI(it.Description, maxInt(ruleW-nameW-8, 10), "…")
		if i == selectedIdx {
			lines = append(lines, " "+ColPermission+"❯ "+ColBright+ColBold+lbl+ColReset+" "+ColPermission+desc+ColReset)
		} else {
			lines = append(lines, "   "+ColInactive+lbl+" "+desc+ColReset)
		}
	}
	lines = append(lines, "")
	lines = append(lines, " "+ColInactive+"↑/↓ select · Enter confirm · Esc cancel"+ColReset)
	return lines
}

// RenderAskUserModal renders an interactive inline prompt when AskUserQuestion (or ExitPlanMode)
// is invoked. The first question line is the title; remaining lines (e.g. a plan) render as a body.
func RenderAskUserModal(question string, options []string, sel int, typed string, cols int) []string {
	w := maxInt(cols-2, 36)
	qLines := strings.Split(strings.TrimSpace(strings.ReplaceAll(question, "\r\n", "\n")), "\n")
	first := qLines[0]
	var body []string
	for _, ql := range qLines[1:] {
		if strings.TrimSpace(ql) == "" {
			body = append(body, "")
			continue
		}
		for _, wl := range WrapANSI(ql, w-4) {
			body = append(body, "   "+ColText+wl+ColReset)
		}
	}
	const maxBody = 24
	if len(body) > maxBody {
		extra := len(body) - maxBody
		body = append(body[:maxBody], fmt.Sprintf("   %s… +%d more lines%s", ColInactive, extra, ColReset))
	}

	if len(options) > 0 {
		items := make([]PopupItem, len(options))
		for i, o := range options {
			items[i] = PopupItem{Label: o, Value: o}
		}
		modal := RenderSelectorModal("Question: "+first, items, sel, cols)
		if len(body) == 0 || len(modal) < 3 {
			return modal
		}
		out := append([]string{}, modal[:3]...)
		out = append(out, body...)
		return append(out, modal[3:]...)
	}

	rule := ColCyan + strings.Repeat("─", w) + ColReset
	lines := []string{
		rule,
		" " + ColCyan + ColBold + "? " + ColBright + TruncateANSI(first, w-6, "…") + ColReset,
	}
	lines = append(lines, body...)
	return append(lines,
		" "+ColCyan+"❯ "+ColBright+typed+ColReset,
		" "+ColInactive+"Enter submit · Esc cancel"+ColReset,
		rule,
	)
}

// FormatUserPromptCommit renders a user prompt in scrollback with the subtle charcoal pill.
func FormatUserPromptCommit(prompt string, cols int) []string {
	maxW := maxInt(cols-4, 24)
	rawLines := strings.Split(strings.ReplaceAll(prompt, "\r\n", "\n"), "\n")
	out := []string{""}
	limit := len(rawLines)
	if limit > 12 {
		limit = 8
	}
	for i := 0; i < limit; i++ {
		wrapped := WrapANSI(rawLines[i], maxW)
		for j, wl := range wrapped {
			if i == 0 && j == 0 {
				out = append(out, ColUserMsgBg+ColSubtle+"❯ "+ColText+wl+" "+ColReset)
			} else {
				out = append(out, ColUserMsgBg+"  "+ColText+wl+" "+ColReset)
			}
		}
	}
	if len(rawLines) > limit {
		out = append(out, fmt.Sprintf("  %s… +%d lines%s", ColInactive, len(rawLines)-limit, ColReset))
	}
	return out
}

// FormatThinkingCommit renders a collapsed or expanded thinking summary.
func FormatThinkingCommit(rawThinking string, showFull bool, cols int) []string {
	raw := strings.TrimSpace(rawThinking)
	if raw == "" {
		return nil
	}
	if !showFull {
		return []string{
			"",
			ColInactive + ColItalic + "∴ Thinking (ctrl+o to expand)" + ColReset,
		}
	}
	lines := []string{
		"",
		ColInactive + ColItalic + "∴ Thinking…" + ColReset,
	}
	for _, wl := range WrapANSI(raw, maxInt(cols-4, 24)) {
		lines = append(lines, "  "+ColInactive+wl+ColReset)
	}
	return lines
}

// FormatToolCallHeader formats `⏺ Name(arg)` with bold tool name and workspace-relative paths.
func FormatToolCallHeader(toolName, toolSummary, workDir string, isError bool) string {
	s := shortenSummaryWorkDir(toolSummary, workDir)
	dotCol := ColText
	if isError {
		dotCol = ColRed
	}
	if strings.HasPrefix(s, "Edit(") {
		s = "Update(" + strings.TrimPrefix(s, "Edit(")
	} else if toolName == "Edit" && !strings.HasPrefix(s, "Update(") {
		s = strings.Replace(s, "Edit", "Update", 1)
	}

	if open := strings.IndexByte(s, '('); open > 0 && strings.HasSuffix(s, ")") {
		name := s[:open]
		arg := s[open+1 : len(s)-1]
		return dotCol + "⏺ " + ColReset + ColBold + ColBright + name + ColReset + "(" + ColText + arg + ColReset + ")"
	}
	return dotCol + "⏺ " + ColReset + ColBold + ColBright + s + ColReset
}

// FormatToolEndCommit renders `⏺ Tool(arg)` followed by `  ⎿  <concise outcome>`.
func FormatToolEndCommit(ev ir.EngineEvent, workDir string, cols int) []string {
	out := []string{
		"",
		FormatToolCallHeader(ev.ToolName, ev.ToolSummary, workDir, ev.IsError),
	}

	if ev.IsError {
		msg := strings.TrimSpace(ev.ErrorMsg)
		if msg == "" {
			msg = strings.TrimSpace(ev.ToolOutput)
		}
		if msg == "" {
			msg = "Failed"
		}
		first := true
		for _, wl := range WrapANSI(msg, maxInt(cols-8, 24)) {
			if first {
				out = append(out, "  "+ColSubtle+"⎿  "+ColRed+wl+ColReset)
				first = false
			} else {
				out = append(out, "     "+ColRed+wl+ColReset)
			}
		}
		return out
	}

	if strings.TrimSpace(ev.ToolDiff) != "" {
		diffLines, add, rem := FormatInlineDiff(ev.ToolDiff, cols)
		out = append(out, fmt.Sprintf("  %s⎿  %sAdded %d lines, removed %d lines%s", ColSubtle, ColInactive, add, rem, ColReset))
		const maxPreview = 24
		if len(diffLines) > maxPreview {
			out = append(out, diffLines[:maxPreview]...)
			out = append(out, fmt.Sprintf("     %s… +%d diff lines (run /diff for full view)%s", ColInactive, len(diffLines)-maxPreview, ColReset))
		} else {
			out = append(out, diffLines...)
		}
		return out
	}

	summaryLines := summarizeToolOutput(ev.ToolName, ev.ToolOutput, cols)
	for i, sl := range summaryLines {
		if i == 0 {
			out = append(out, "  "+ColSubtle+"⎿  "+ColInactive+sl+ColReset)
		} else {
			out = append(out, "     "+ColInactive+sl+ColReset)
		}
	}
	return out
}

func summarizeToolOutput(toolName, rawOutput string, cols int) []string {
	trimmed := strings.TrimSpace(rawOutput)
	maxW := maxInt(cols-8, 24)

	switch toolName {
	case "Read":
		if strings.HasPrefix(trimmed, "Directory ") {
			lines := strings.Split(trimmed, "\n")
			return []string{fmt.Sprintf("Listed %d entries", maxInt(len(lines)-1, 0))}
		}
		lines := strings.Split(trimmed, "\n")
		count := maxInt(len(lines)-1, 0)
		return []string{fmt.Sprintf("Read %d lines", count)}

	case "Glob":
		if trimmed == "" || strings.HasPrefix(trimmed, "No matching") {
			return []string{"No matching files"}
		}
		cnt := 0
		for _, l := range strings.Split(trimmed, "\n") {
			if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "... (results capped") {
				cnt++
			}
		}
		return []string{fmt.Sprintf("Found %d files", cnt)}

	case "Grep":
		if trimmed == "" || strings.HasPrefix(trimmed, "No matches") {
			return []string{"No matches"}
		}
		cnt := 0
		for _, l := range strings.Split(trimmed, "\n") {
			if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "... (capped") {
				cnt++
			}
		}
		return []string{fmt.Sprintf("Found %d matches", cnt)}

	case "Bash":
		if trimmed == "" || strings.HasPrefix(trimmed, "(command completed with exit code 0") {
			return []string{"(No output)"}
		}
		rawLines := strings.Split(trimmed, "\n")
		const maxBashPreview = 3
		limit := minInt(len(rawLines), maxBashPreview)
		res := make([]string, 0, limit+1)
		for i := 0; i < limit; i++ {
			res = append(res, TruncateANSI(rawLines[i], maxW, "…"))
		}
		if len(rawLines) > maxBashPreview {
			res = append(res, fmt.Sprintf("… +%d lines", len(rawLines)-maxBashPreview))
		}
		return res

	case "TodoWrite":
		return []string{"Updated task list"}

	default:
		if trimmed == "" {
			return []string{"Done"}
		}
		firstLine := strings.SplitN(trimmed, "\n", 2)[0]
		return []string{TruncateANSI(firstLine, maxW, "…")}
	}
}

func shortenSummaryWorkDir(summary, workDir string) string {
	if workDir == "" {
		return summary
	}
	return relativizeWorkspacePaths(summary, filepath.Clean(workDir))
}

func relativizeWorkspacePaths(summary, workDir string) string {
	if workDir == "" || workDir == "." {
		return summary
	}
	workKey := workspacePathCompareKey(workDir)
	if workKey == "" {
		return summary
	}
	workDirIsRoot := filepath.Dir(workDir) == workDir

	var out strings.Builder
	out.Grow(len(summary))
	for i := 0; i < len(summary); {
		if len(summary)-i >= len(workDir) && workspacePathCompareKey(summary[i:i+len(workDir)]) == workKey {
			rest := i + len(workDir)
			boundary := workDirIsRoot || rest == len(summary) || isWorkspacePathSep(summary[rest]) || isWorkspacePathTerminator(summary, rest)
			if boundary {
				end := scanWorkspacePathEnd(summary, rest)
				relText := ""
				if rest < len(summary) {
					if workDirIsRoot {
						relText = summary[rest:end]
					} else if isWorkspacePathSep(summary[rest]) {
						relText = summary[rest+1 : end]
					}
				}

				rel := "."
				if relText != "" {
					if r, err := filepath.Rel(workDir, filepath.Join(workDir, relText)); err == nil {
						rel = r
					}
				}
				out.WriteString(filepath.ToSlash(rel))
				i = end
				continue
			}
		}
		out.WriteByte(summary[i])
		i++
	}
	return out.String()
}

func workspacePathCompareKey(path string) string {
	if os.PathSeparator == '\\' {
		return strings.ToLower(strings.ReplaceAll(path, "/", `\`))
	}
	return path
}

func isWorkspacePathSep(ch byte) bool {
	return ch == '/' || ch == '\\'
}

func isWorkspacePathTerminator(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	switch s[idx] {
	case ',', ')':
		return true
	case ':':
		return idx+1 < len(s) && s[idx+1] >= '0' && s[idx+1] <= '9'
	default:
		return false
	}
}

func scanWorkspacePathEnd(s string, start int) int {
	for i := start; i < len(s); i++ {
		if isWorkspacePathTerminator(s, i) {
			return i
		}
	}
	return len(s)
}

func contextColor(pct int) string {
	if pct >= 80 {
		return ColRed
	}
	if pct >= 60 {
		return ColAmber
	}
	return ColInactive
}

func shortModelName(model string) string {
	if idx := strings.LastIndex(model, "/"); idx >= 0 && idx+1 < len(model) {
		return model[idx+1:]
	}
	return model
}

func shortenHomePath(p string) string {
	home := filepath.Clean(p)
	if hs, err := os.UserHomeDir(); err == nil && hs != "" {
		if home == hs {
			return "~"
		}
		if strings.HasPrefix(home, hs+string(filepath.Separator)) {
			return "~" + strings.TrimPrefix(home, hs)
		}
	}
	return p
}

func shortenURL(u string) string {
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	return strings.TrimSuffix(u, "/v1")
}

func catalogModelPopupItems(models []provider.HarnessProfile) []PopupItem {
	items := make([]PopupItem, 0, len(models))
	for _, model := range models {
		var caps []string
		if model.ContextWindow > 0 {
			caps = append(caps, formatCompactTokens(model.ContextWindow)+" ctx")
		}
		if model.SupportsThinking {
			caps = append(caps, "thinking")
		}
		if model.SupportsVision {
			caps = append(caps, "vision")
		}
		desc := strings.Join(caps, " · ")
		items = append(items, PopupItem{
			Label:       model.Model,
			Description: desc,
			Value:       model.Model,
		})
	}
	return items
}

func effortPopupItems() []PopupItem {
	return []PopupItem{
		{Label: "low", Description: "Fastest and most economical reasoning", Value: "low"},
		{Label: "medium", Description: "Balanced latency and reasoning depth", Value: "medium"},
		{Label: "high", Description: "Deeper reasoning for difficult coding tasks", Value: "high"},
		{Label: "max", Description: "Maximum available reasoning effort", Value: "max"},
		{Label: "off", Description: "Disable explicit reasoning effort", Value: "off"},
		{Label: "auto", Description: "Let the model/provider choose adaptively", Value: "auto"},
	}
}

func contextUsageBar(pct, width int) string {
	if width <= 0 {
		width = 24
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := pct * width / 100
	if filled > width {
		filled = width
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func detectGitBranch(workDir string) string {
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = workDir
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}
