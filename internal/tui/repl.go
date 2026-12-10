package tui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/pkg/shell"
	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/share"
)

// Run launches the interactive terminal UI for a SessionEngine,
// falling back cleanly to a plain line reader when stdin/stdout are not TTYs.
func Run(se *engine.SessionEngine, initialPrompt string) error {
	if se != nil && se.Cfg != nil && strings.TrimSpace(se.Cfg.Theme) != "" {
		ApplyTheme(se.Cfg.Theme)
	}
	stdinFD := int(os.Stdin.Fd())
	stdoutFD := int(os.Stdout.Fd())
	if !IsTTY(stdinFD) || !IsTTY(stdoutFD) {
		return runNonTTY(se, initialPrompt)
	}
	return runInteractiveTTY(se, initialPrompt, stdinFD, stdoutFD)
}

func runInteractiveTTY(se *engine.SessionEngine, initialPrompt string, stdinFD, stdoutFD int) error {
	restore, err := MakeRaw(stdinFD)
	if err != nil {
		return runNonTTY(se, initialPrompt)
	}
	defer func() { restore() }()

	_, _ = os.Stdout.WriteString("\x1b[?2004h")
	defer func() {
		_, _ = os.Stdout.WriteString("\x1b[?2004l\x1b[?25h\x1b[0m")
	}()

	cols, rows := TermSize(stdoutFD)
	renderer := NewInlineRenderer(os.Stdout, cols, rows)
	defer renderer.ClearLive()

	resizeCh := make(chan os.Signal, 2)
	stopResize := NotifyResize(resizeCh)
	defer stopResize()

	keyCh, stopInput := StartInputReader(os.Stdin)
	defer stopInput()

	fileIdx := NewFileIndex(se.Cfg.WorkDir)
	fileIdx.EnsureLoadedAsync(nil)

	renderer.Commit(RenderWelcomeBox(se, cols)...)
	commitResumedPreview(renderer, se, cols)

	ed := NewEditor(nil)
	showThinking := false
	helpOpen := false
	submitCount := 0
	popupIdx := 0
	popupDismissed := false
	var ctrlCConfirmAt time.Time
	var escConfirmAt time.Time
	var flashNotice string
	var flashUntil time.Time

	if strings.TrimSpace(initialPrompt) != "" {
		submitCount++
		ed.AddHistory(initialPrompt)
		renderer.Commit(FormatUserPromptCommit(initialPrompt, cols)...)
		executeTurnTTY(se, initialPrompt, renderer, ed, fileIdx, keyCh, resizeCh, stdoutFD, &showThinking, submitCount)
		cols, _ = renderer.Size()
	}

	flashTick := time.NewTicker(250 * time.Millisecond)
	defer flashTick.Stop()

	redraw := func() {
		c, _ := renderer.Size()
		activeFlash := ""
		if flashNotice != "" && time.Now().Before(flashUntil) {
			activeFlash = flashNotice
		} else {
			flashNotice = ""
		}
		kind, items, _ := buildEditorPopup(ed, fileIdx, popupDismissed, customSlashCommands(se))
		if popupIdx >= len(items) {
			popupIdx = maxInt(0, len(items)-1)
		}
		left, right := RenderStatusTexts(se, ed.IsEmpty(), ed.IsBashMode(), false, activeFlash)
		lines, curRow, curCol := RenderComposer(
			ed, se.Policy.Mode(), c, false, submitCount, helpOpen,
			kind, items, popupIdx, nil, left, right,
		)
		renderer.Render(lines, curRow, curCol, true)
	}

	setFlash := func(msg string) {
		flashNotice = msg
		flashUntil = time.Now().Add(2 * time.Second)
	}

	redraw()

	for {
		select {
		case <-resizeCh:
			nc, nr := TermSize(stdoutFD)
			renderer.SetSize(nc, nr)
			redraw()

		case <-flashTick.C:
			if flashNotice != "" && time.Now().After(flashUntil) {
				flashNotice = ""
				redraw()
			}

		case kev, ok := <-keyCh:
			if !ok {
				renderer.ClearLive()
				renderer.Commit(ColInactive + "Goodbye!" + ColReset)
				return nil
			}

			kind, items, atStart := buildEditorPopup(ed, fileIdx, popupDismissed, customSlashCommands(se))

			allowHelpRune := kev.Kind == KeyRune && kev.Rune == '?' && ed.IsEmpty()
			vimEscDismissesPopup := kev.Kind == KeyEscape && ed.VimEnabled() && !ed.IsVimNormal() && len(items) > 0
			if vimEscDismissesPopup {
				popupDismissed = true
			}
			if ed.VimEnabled() && (len(items) == 0 || vimEscDismissesPopup) && !helpOpen && !allowHelpRune {
				vimHandled, vimSubmit := ed.HandleVimKey(kev)
				if vimSubmit {
					kev = KeyEvent{Kind: KeyEnter}
				} else if vimHandled {
					redraw()
					continue
				}
			}

			switch kev.Kind {
			case KeyCtrlR:
				helpOpen = false
				historyItems := historyPopupItems(ed.History())
				if len(historyItems) == 0 {
					setFlash("No prompt history yet")
				} else if chosen, ok := runSelectorModalTTY("Prompt History", historyItems, renderer, keyCh, resizeCh, stdoutFD); ok {
					ed.SetText(chosen)
					popupIdx = 0
					popupDismissed = false
					setFlash("History restored")
				}

			case KeyCtrlG:
				helpOpen = false
				renderer.ClearLive()
				_, _ = os.Stdout.WriteString("\x1b[?2004l")
				restore()
				edited, editErr := editTextInExternalEditor(ed.ExpandedText())
				if newRestore, rawErr := MakeRaw(stdinFD); rawErr == nil {
					restore = newRestore
					_, _ = os.Stdout.WriteString("\x1b[?2004h")
				} else {
					setFlash("Could not restore terminal raw mode: " + rawErr.Error())
				}
				if editErr != nil {
					setFlash("External editor failed: " + editErr.Error())
				} else {
					ed.SetText(edited)
					popupIdx = 0
					popupDismissed = false
					setFlash("Loaded editor buffer")
				}

			case KeyCtrlV:
				helpOpen = false
				imagePath := clipboardImageDestination(se.Cfg.DataDir)
				if writeClipboardImageFromSystem(imagePath) {
					ed.InsertText("@" + imagePath + " ")
					popupDismissed = false
					setFlash("Attached clipboard image")
				} else if clipText, ok := readClipboardText(); ok {
					ed.PasteText(clipText)
					popupDismissed = false
					setFlash("Pasted clipboard text")
				} else {
					setFlash("No clipboard image or text available")
				}

			case KeyCtrlD:
				if ed.IsEmpty() {
					renderer.ClearLive()
					renderer.Commit(ColInactive + "Goodbye!" + ColReset)
					return nil
				}
				ed.Delete()
				helpOpen = false

			case KeyCtrlC:
				helpOpen = false
				if !ed.IsEmpty() {
					ed.Clear()
					popupIdx = 0
					popupDismissed = false
					setFlash("Input cleared")
				} else if !ctrlCConfirmAt.IsZero() && time.Since(ctrlCConfirmAt) < 2*time.Second {
					renderer.ClearLive()
					renderer.Commit(ColInactive + "Goodbye!" + ColReset)
					return nil
				} else {
					ctrlCConfirmAt = time.Now()
					setFlash("Press ctrl+c again to exit")
				}

			case KeyCtrlL:
				helpOpen = false
				renderer.ClearLive()
				_, _ = os.Stdout.WriteString("\x1b[2J\x1b[H")
				c, _ := renderer.Size()
				renderer.Commit(RenderWelcomeBox(se, c)...)

			case KeyCtrlO:
				showThinking = !showThinking
				if showThinking {
					setFlash("Verbose thinking: ON")
				} else {
					setFlash("Verbose thinking: OFF")
				}

			case KeyCtrlZ:
				if ed.IsEmpty() {
					helpOpen = false
					renderer.ClearLive()
					msg, uerr := se.UndoLastTurn(context.Background())
					if uerr != nil {
						renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + uerr.Error() + ColReset)
					} else {
						renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + msg + ColReset)
					}
				}

			case KeyShiftTab:
				se.Policy.CycleMode()

			case KeyEscape:
				if helpOpen {
					helpOpen = false
				} else if len(items) > 0 {
					popupDismissed = true
				} else if !ed.IsEmpty() {
					if !escConfirmAt.IsZero() && time.Since(escConfirmAt) < 1500*time.Millisecond {
						ed.Clear()
						escConfirmAt = time.Time{}
						setFlash("Input cleared")
					} else {
						escConfirmAt = time.Now()
						setFlash("Press esc again to clear input")
					}
				}

			case KeyTab:
				if len(items) > 0 {
					applyPopupCompletion(ed, kind, atStart, items[clampIdx(popupIdx, len(items))], customSlashCommands(se))
					popupIdx = 0
					popupDismissed = false
					helpOpen = false
				}

			case KeyUp:
				if len(items) > 0 {
					if popupIdx > 0 {
						popupIdx--
					} else {
						popupIdx = len(items) - 1
					}
				} else {
					ed.MoveUp()
				}

			case KeyDown:
				if len(items) > 0 {
					popupIdx = (popupIdx + 1) % len(items)
				} else {
					ed.MoveDown()
				}

			case KeyLeft:
				ed.MoveLeft()
			case KeyRight:
				ed.MoveRight()
			case KeyHome, KeyCtrlA:
				ed.MoveHome()
			case KeyEnd, KeyCtrlE:
				ed.MoveEnd()
			case KeyWordLeft:
				ed.MoveWordLeft()
			case KeyWordRight:
				ed.MoveWordRight()
			case KeyBackspace:
				ed.Backspace()
				popupDismissed = false
				helpOpen = false
			case KeyDelete:
				ed.Delete()
				popupDismissed = false
				helpOpen = false
			case KeyCtrlU:
				ed.KillToStart()
				popupDismissed = false
				helpOpen = false
			case KeyCtrlK:
				ed.KillToEnd()
				popupDismissed = false
				helpOpen = false
			case KeyCtrlW:
				ed.DeleteWord()
				popupDismissed = false
				helpOpen = false
			case KeyNewline:
				ed.InsertNewline()
				popupDismissed = false
				helpOpen = false
			case KeyPaste:
				ed.PasteText(kev.Text)
				popupDismissed = false
				helpOpen = false
			case KeyRune:
				if kev.Rune == '?' && ed.IsEmpty() {
					helpOpen = !helpOpen
					break
				}
				helpOpen = false
				ed.InsertRune(kev.Rune)
				popupDismissed = false

			case KeyEnter:
				helpOpen = false
				if ed.TrailingBackslashNewline() {
					popupDismissed = false
					break
				}
				if kind == "slash" && len(items) > 0 {
					sel := items[clampIdx(popupIdx, len(items))]
					cmdMeta, hasArg := findSlashCmd(sel.Value, customSlashCommands(se))
					if hasArg && (cmdMeta.Name == "/login" || cmdMeta.Name == "/btw" || cmdMeta.Name == "/rename" || !isBuiltinSlash(cmdMeta.Name)) && ed.Text() != cmdMeta.Name {
						ed.SetText(cmdMeta.Name + " ")
						popupIdx = 0
						break
					}
					ed.SetText(cmdMeta.Name)
				} else if kind == "at" && len(items) > 0 {
					applyPopupCompletion(ed, kind, atStart, items[clampIdx(popupIdx, len(items))], customSlashCommands(se))
					popupIdx = 0
					break
				}

				displayPrompt := strings.TrimSpace(ed.Text())
				prompt := strings.TrimSpace(ed.ExpandedText())
				if displayPrompt == "" || prompt == "" {
					ed.Clear()
					break
				}
				if !isBtwCommand(displayPrompt) {
					ed.AddHistory(prompt)
				}
				ed.Clear()
				popupIdx = 0
				popupDismissed = false
				renderer.ClearLive()
				c, _ := renderer.Size()

				if isMemoryShortcut(displayPrompt) {
					if path, merr := se.AddMemory(strings.TrimSpace(prompt[1:])); merr != nil {
						renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Memory error: " + merr.Error() + ColReset)
					} else {
						renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Saved to memory: " + shortenHomePath(path) + ColReset)
					}
					redraw()
					continue
				}
				if isInitCommand(displayPrompt) {
					submitCount++
					renderer.Commit(FormatUserPromptCommit(displayPrompt, c)...)
					executeTurnTTY(se, engine.InitPrompt, renderer, ed, fileIdx, keyCh, resizeCh, stdoutFD, &showThinking, submitCount)
					redraw()
					continue
				}
				if isReviewCommand(displayPrompt) {
					submitCount++
					renderer.Commit(FormatUserPromptCommit(displayPrompt, c)...)
					reviewPrompt := buildReviewPrompt(se.Cfg.WorkDir, slashCommandArgs(prompt))
					executeTurnTTY(se, reviewPrompt, renderer, ed, fileIdx, keyCh, resizeCh, stdoutFD, &showThinking, submitCount)
					redraw()
					continue
				}
				if isClassicWorkflowCommand(displayPrompt) {
					wfPrompt, _ := resolveClassicWorkflowPrompt(se.Cfg.WorkDir, displayPrompt, slashCommandArgs(prompt))
					submitCount++
					renderer.Commit(FormatUserPromptCommit(displayPrompt, c)...)
					executeTurnTTY(se, wfPrompt, renderer, ed, fileIdx, keyCh, resizeCh, stdoutFD, &showThinking, submitCount)
					redraw()
					continue
				}

				if strings.HasPrefix(displayPrompt, "/") {
					if customName, expanded, isCustom := resolveCustomSlashPrompt(se, prompt); isCustom {
						submitCount++
						renderer.Commit(FormatUserPromptCommit(displayPrompt, c)...)
						renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "Expanded custom command " + customName + ColReset)
						executeTurnTTY(se, expanded, renderer, ed, fileIdx, keyCh, resizeCh, stdoutFD, &showThinking, submitCount)
						redraw()
						continue
					}
					quit := handleSlashCommandTTY(se, prompt, renderer, keyCh, resizeCh, stdoutFD, &showThinking, ed)
					if quit {
						renderer.ClearLive()
						renderer.Commit(ColInactive + "Goodbye!" + ColReset)
						return nil
					}
					redraw()
					continue
				}

				if strings.HasPrefix(displayPrompt, "!") {
					submitCount++
					cmdLine := strings.TrimSpace(strings.TrimPrefix(prompt, "!"))
					renderer.Commit(FormatUserPromptCommit(displayPrompt, c)...)
					runQuickBashTTY(se, cmdLine, renderer, c)
					redraw()
					continue
				}

				submitCount++
				renderer.Commit(FormatUserPromptCommit(displayPrompt, c)...)
				executeTurnTTY(se, prompt, renderer, ed, fileIdx, keyCh, resizeCh, stdoutFD, &showThinking, submitCount)
			}

			redraw()
		}
	}
}

// historyPopupItems returns prompt history newest-first for the Ctrl+R picker.
func historyPopupItems(history []string) []PopupItem {
	items := make([]PopupItem, 0, len(history))
	for i := len(history) - 1; i >= 0; i-- {
		entry := strings.TrimSpace(history[i])
		if entry == "" {
			continue
		}
		firstLine := strings.SplitN(entry, "\n", 2)[0]
		desc := ""
		if strings.Contains(entry, "\n") {
			desc = "multi-line prompt"
		}
		items = append(items, PopupItem{Label: firstLine, Description: desc, Value: entry})
	}
	return items
}

// editTextInExternalEditor seeds a temporary markdown buffer with the composer
// text and opens it in $VISUAL, $EDITOR, or notepad/vi. The shell form intentionally
// supports common EDITOR values such as "code --wait" while passing the temp
// path as a positional argument rather than interpolating it into the command.
func editTextInExternalEditor(initial string) (string, error) {
	editor := strings.TrimSpace(os.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	if editor == "" {
		if runtime.GOOS == "windows" {
			editor = "notepad"
		} else {
			editor = "vi"
		}
	}

	tmp, err := os.CreateTemp("", "pxs-edit-*.md")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	defer os.Remove(path)
	if _, err := tmp.WriteString(initial); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		parts := strings.Fields(editor)
		if len(parts) == 0 {
			return "", fmt.Errorf("empty editor command")
		}
		args := append(append([]string(nil), parts[1:]...), path)
		cmd = exec.Command(parts[0], args...)
	} else {
		shellBin, shellArgsFor, _ := shell.Resolve()
		args := append(shellArgsFor(editor+` "$@"`), editor, path)
		cmd = exec.Command(shellBin, args...)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n"), nil
}

func clipboardImageDestination(dataDir string) string {
	return filepath.Join(dataDir, "clipboard", fmt.Sprintf("paste-%d.png", time.Now().UnixMilli()))
}

func writeClipboardImageFile(dest string, png []byte) bool {
	if len(png) == 0 {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false
	}
	if err := os.WriteFile(dest, png, 0o600); err != nil {
		return false
	}
	return fileNonEmpty(dest)
}

func fileNonEmpty(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Size() > 0
}

func appleScriptQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func powershellQuote(s string) string {
	return `'` + strings.ReplaceAll(s, `'`, `''`) + `'`
}

// writeClipboardImageFromSystem tries the native image clipboard exporters in
// order. It returns false for an absent/non-image clipboard as well as for a
// missing exporter so Ctrl+V can fall back to text without noisy errors.
func writeClipboardImageFromSystem(dest string) bool {
	prepare := func() bool {
		return os.MkdirAll(filepath.Dir(dest), 0o755) == nil
	}

	switch runtime.GOOS {
	case "darwin":
		if path, err := exec.LookPath("pngpaste"); err == nil && prepare() {
			if err := exec.Command(path, dest).Run(); err == nil && fileNonEmpty(dest) {
				return true
			}
			_ = os.Remove(dest)
		}
		if path, err := exec.LookPath("osascript"); err == nil && prepare() {
			script := "set pngData to the clipboard as «class PNGf»\n" +
				"set fileRef to open for access POSIX file " + appleScriptQuote(dest) + " with write permission\n" +
				"write pngData to fileRef\n" +
				"close access fileRef"
			if err := exec.Command(path, "-e", script).Run(); err == nil && fileNonEmpty(dest) {
				return true
			}
			_ = os.Remove(dest)
		}
	case "windows":
		if path, err := exec.LookPath("powershell"); err == nil && prepare() {
			script := "Add-Type -AssemblyName System.Windows.Forms; Add-Type -AssemblyName System.Drawing; " +
				"$i=[Windows.Forms.Clipboard]::GetImage(); if($i){$i.Save(" + powershellQuote(dest) + ",[System.Drawing.Imaging.ImageFormat]::Png)}"
			if err := exec.Command(path, "-NoProfile", "-Command", script).Run(); err == nil && fileNonEmpty(dest) {
				return true
			}
			_ = os.Remove(dest)
		}
	case "linux":
		candidates := []struct {
			name string
			args []string
		}{
			{name: "wl-paste", args: []string{"-t", "image/png"}},
			{name: "xclip", args: []string{"-selection", "clipboard", "-t", "image/png", "-o"}},
		}
		for _, candidate := range candidates {
			path, err := exec.LookPath(candidate.name)
			if err != nil {
				continue
			}
			out, err := exec.Command(path, candidate.args...).Output()
			if err == nil && writeClipboardImageFile(dest, out) {
				return true
			}
		}
	}
	return false
}

func readClipboardText() (string, bool) {
	type candidate struct {
		name string
		args []string
	}
	var candidates []candidate
	switch runtime.GOOS {
	case "darwin":
		candidates = []candidate{{name: "pbpaste"}}
	case "windows":
		candidates = []candidate{{name: "powershell", args: []string{"-NoProfile", "-Command", "Get-Clipboard -Raw"}}}
	case "linux":
		candidates = []candidate{
			{name: "wl-paste", args: []string{"-t", "text", "--no-newline"}},
			{name: "xclip", args: []string{"-selection", "clipboard", "-t", "text/plain", "-o"}},
		}
	default:
		return "", false
	}
	for _, c := range candidates {
		path, err := exec.LookPath(c.name)
		if err != nil {
			continue
		}
		out, err := exec.Command(path, c.args...).Output()
		if err == nil && len(out) > 0 {
			return string(out), true
		}
	}
	return "", false
}

type askUserReq struct {
	question string
	options  []string
	replyCh  chan askUserResp
}

type askUserResp struct {
	answer string
	err    error
}

func executeTurnTTY(
	se *engine.SessionEngine,
	prompt string,
	renderer *InlineRenderer,
	ed *Editor,
	fileIdx *FileIndex,
	keyCh <-chan KeyEvent,
	resizeCh <-chan os.Signal,
	stdoutFD int,
	showThinking *bool,
	submitCount int,
) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	evCh := make(chan ir.EngineEvent, 256)
	approveCh := make(chan ir.ApprovalRequest, 1)
	askUserCh := make(chan askUserReq, 1)
	turnDone := make(chan error, 1)

	se.SetAskUserHandler(func(actx context.Context, q string, opts []string) (string, error) {
		rCh := make(chan askUserResp, 1)
		select {
		case askUserCh <- askUserReq{question: q, options: opts, replyCh: rCh}:
		case <-actx.Done():
			return "", actx.Err()
		}
		select {
		case resp := <-rCh:
			return resp.answer, resp.err
		case <-actx.Done():
			return "", actx.Err()
		}
	})
	defer se.SetAskUserHandler(nil)

	go func() {
		err := se.RunTurn(ctx, prompt, func(ev ir.EngineEvent) {
			select {
			case evCh <- ev:
			case <-ctx.Done():
				if ev.Type == ir.EventTurnDone || ev.Type == ir.EventError {
					evCh <- ev
				}
			}
		}, func(actx context.Context, req ir.ApprovalRequest) ir.ApprovalDecision {
			select {
			case approveCh <- req:
			case <-actx.Done():
				return ir.ApprovalDeny
			}
			select {
			case dec := <-req.ReplyCh:
				return dec
			case <-actx.Done():
				return ir.ApprovalDeny
			}
		})
		turnDone <- err
	}()

	cols, _ := renderer.Size()
	md := NewMarkdownStreamer(maxInt(cols-2, 40))
	st := &TurnViewState{
		StartedAt: time.Now(),
		Phase:     "Thinking",
	}

	var activeModal *ir.ApprovalRequest
	modalSel := 0
	var activeAsk *askUserReq
	askSel := 0
	var askTyped []rune
	popupIdx := 0
	popupDismissed := false

	tick := time.NewTicker(80 * time.Millisecond)
	defer tick.Stop()

	buildLiveFrame := func(c int) ([]string, int, int, bool) {
		if activeModal != nil {
			return RenderApprovalModal(*activeModal, modalSel, se.Cfg.WorkDir, c), 0, 0, false
		}
		if activeAsk != nil {
			return RenderAskUserModal(activeAsk.question, activeAsk.options, askSel, string(askTyped), c), 0, 0, false
		}
		kind, items, _ := buildEditorPopup(ed, fileIdx, popupDismissed, customSlashCommands(se))
		if popupIdx >= len(items) {
			popupIdx = maxInt(0, len(items)-1)
		}
		lines, curRow, curCol := RenderActiveTurnLive(
			st, md.LivePreview(maxInt(c-2, 40)), se, ed, c, submitCount, false,
			kind, items, popupIdx, "",
		)
		return lines, curRow, curCol, true
	}

	renderLive := func() {
		c, _ := renderer.Size()
		lines, curRow, curCol, showCur := buildLiveFrame(c)
		renderer.Render(lines, curRow, curCol, showCur)
	}

	flushThinking := func() {
		if !st.InThinking {
			return
		}
		st.InThinking = false
		raw := strings.TrimSpace(st.ThinkingBuf.String())
		st.ThinkingBuf.Reset()
		if raw == "" {
			return
		}
		c, _ := renderer.Size()
		renderer.Commit(FormatThinkingCommit(raw, *showThinking, c)...)
	}

	handleEvent := func(ev ir.EngineEvent) {
		c, _ := renderer.Size()
		switch ev.Type {
		case ir.EventRequestStart:
			if st.Phase == "" {
				st.Phase = "Thinking"
			}

		case ir.EventThinkingDelta:
			if !st.InThinking {
				st.InThinking = true
				st.ThinkingStart = time.Now()
			}
			st.Phase = "Thinking"
			st.ThinkingBuf.WriteString(ev.Delta)
			st.StreamTokens++

		case ir.EventTextDelta:
			flushThinking()
			st.Phase = "Writing"
			st.StreamTokens++
			if committed := md.Feed(ev.Delta); len(committed) > 0 {
				live, curRow, curCol, showCur := buildLiveFrame(c)
				renderer.CommitAndRender(committed, live, curRow, curCol, showCur)
			}

		case ir.EventToolStart:
			flushThinking()
			if flushed := md.Flush(); len(flushed) > 0 {
				renderer.Commit(flushed...)
			}
			st.Phase = "Running " + ev.ToolName
			st.ActiveTools = append(st.ActiveTools, ev.ToolSummary)

		case ir.EventToolEnd:
			st.ActiveTools = removeFirstString(st.ActiveTools, ev.ToolSummary)
			if len(st.ActiveTools) == 0 {
				st.Phase = "Thinking"
			}
			renderer.Commit(FormatToolEndCommit(ev, se.Cfg.WorkDir, c)...)

		case ir.EventCompactStart:
			flushThinking()
			if flushed := md.Flush(); len(flushed) > 0 {
				renderer.Commit(flushed...)
			}
			st.Phase = "Compacting"
			renderer.Commit("", fmt.Sprintf("%s⚡ Compacting context (~%d tokens)…%s", ColAmber, ev.TokensBefore, ColReset))

		case ir.EventCompactEnd:
			renderer.Commit(fmt.Sprintf("%s✓ Context compacted: %d → %d tokens%s", ColGreen, ev.TokensBefore, ev.TokensAfter, ColReset))
			st.Phase = "Thinking"

		case ir.EventTurnDone:
			flushThinking()
			if flushed := md.Flush(); len(flushed) > 0 {
				renderer.Commit(flushed...)
			}
		}
	}

	renderLive()

	for {
		select {
		case <-resizeCh:
			nc, nr := TermSize(stdoutFD)
			renderer.SetSize(nc, nr)
			md.SetWidth(maxInt(nc-2, 40))
			renderLive()

		case ev := <-evCh:
			handleEvent(ev)
			renderLive()

		case req := <-approveCh:
			flushThinking()
			if flushed := md.Flush(); len(flushed) > 0 {
				renderer.Commit(flushed...)
			}
			reqCopy := req
			activeModal = &reqCopy
			modalSel = 0
			renderLive()

		case areq := <-askUserCh:
			flushThinking()
			if flushed := md.Flush(); len(flushed) > 0 {
				renderer.Commit(flushed...)
			}
			arCopy := areq
			activeAsk = &arCopy
			askSel = 0
			askTyped = nil
			renderLive()

		case kev, ok := <-keyCh:
			if !ok {
				cancel()
				continue
			}
			if activeAsk != nil {
				if len(activeAsk.options) > 0 {
					switch kev.Kind {
					case KeyUp:
						askSel = (askSel + len(activeAsk.options) - 1) % len(activeAsk.options)
					case KeyDown:
						askSel = (askSel + 1) % len(activeAsk.options)
					case KeyEnter:
						activeAsk.replyCh <- askUserResp{answer: activeAsk.options[askSel]}
						activeAsk = nil
					case KeyEscape, KeyCtrlC:
						activeAsk.replyCh <- askUserResp{err: context.Canceled}
						activeAsk = nil
					}
				} else {
					switch kev.Kind {
					case KeyEnter:
						activeAsk.replyCh <- askUserResp{answer: string(askTyped)}
						activeAsk = nil
					case KeyEscape, KeyCtrlC:
						activeAsk.replyCh <- askUserResp{err: context.Canceled}
						activeAsk = nil
					case KeyBackspace:
						if len(askTyped) > 0 {
							askTyped = askTyped[:len(askTyped)-1]
						}
					case KeyPaste:
						askTyped = append(askTyped, []rune(kev.Text)...)
					case KeyRune:
						askTyped = append(askTyped, kev.Rune)
					}
				}
				renderLive()
				continue
			}
			if activeModal != nil {
				switch kev.Kind {
				case KeyUp:
					modalSel = (modalSel + 3) % 4
					renderLive()
				case KeyDown:
					modalSel = (modalSel + 1) % 4
					renderLive()
				case KeyEnter:
					dec := ir.ApprovalAllowOnce
					switch modalSel {
					case 1:
						dec = ir.ApprovalAllowSession
					case 2:
						se.Policy.SetMode(config.PermYolo)
						dec = ir.ApprovalAllowOnce
					case 3:
						dec = ir.ApprovalDeny
					}
					activeModal.ReplyCh <- dec
					activeModal = nil
					renderLive()
				case KeyEscape, KeyCtrlC:
					activeModal.ReplyCh <- ir.ApprovalDeny
					activeModal = nil
					renderLive()
				case KeyRune:
					switch kev.Rune {
					case 'y', 'Y', '1':
						activeModal.ReplyCh <- ir.ApprovalAllowOnce
						activeModal = nil
						renderLive()
					case 'a', 'A', '2':
						activeModal.ReplyCh <- ir.ApprovalAllowSession
						activeModal = nil
						renderLive()
					case 'b', 'B', '3':
						se.Policy.SetMode(config.PermYolo)
						activeModal.ReplyCh <- ir.ApprovalAllowOnce
						activeModal = nil
						renderLive()
					case 'n', 'N', '4':
						activeModal.ReplyCh <- ir.ApprovalDeny
						activeModal = nil
						renderLive()
					}
				}
				continue
			}

			kind, items, atStart := buildEditorPopup(ed, fileIdx, popupDismissed, customSlashCommands(se))

			vimEscDismissesPopup := kev.Kind == KeyEscape && ed.VimEnabled() && !ed.IsVimNormal() && len(items) > 0
			if vimEscDismissesPopup {
				popupDismissed = true
			}
			if ed.VimEnabled() && (len(items) == 0 || vimEscDismissesPopup) {
				vimHandled, vimSubmit := ed.HandleVimKey(kev)
				if vimSubmit {
					kev = KeyEvent{Kind: KeyEnter}
				} else if vimHandled {
					renderLive()
					continue
				}
			}

			switch kev.Kind {
			case KeyCtrlC:
				cancel()
			case KeyEscape:
				if len(items) > 0 {
					popupDismissed = true
				} else if !ed.IsEmpty() {
					ed.Clear()
				} else {
					cancel()
				}
			case KeyShiftTab:
				se.Policy.CycleMode()
			case KeyCtrlO:
				*showThinking = !*showThinking
			case KeyTab:
				if len(items) > 0 {
					applyPopupCompletion(ed, kind, atStart, items[clampIdx(popupIdx, len(items))], customSlashCommands(se))
					popupIdx = 0
				}
			case KeyUp:
				if len(items) > 0 {
					if popupIdx > 0 {
						popupIdx--
					} else {
						popupIdx = len(items) - 1
					}
				} else {
					ed.MoveUp()
				}
			case KeyDown:
				if len(items) > 0 {
					popupIdx = (popupIdx + 1) % len(items)
				} else {
					ed.MoveDown()
				}
			case KeyLeft:
				ed.MoveLeft()
			case KeyRight:
				ed.MoveRight()
			case KeyHome, KeyCtrlA:
				ed.MoveHome()
			case KeyEnd, KeyCtrlE:
				ed.MoveEnd()
			case KeyWordLeft:
				ed.MoveWordLeft()
			case KeyWordRight:
				ed.MoveWordRight()
			case KeyBackspace:
				ed.Backspace()
				popupDismissed = false
			case KeyDelete:
				ed.Delete()
				popupDismissed = false
			case KeyCtrlU:
				ed.KillToStart()
				popupDismissed = false
			case KeyCtrlK:
				ed.KillToEnd()
				popupDismissed = false
			case KeyCtrlW:
				ed.DeleteWord()
				popupDismissed = false
			case KeyNewline:
				ed.InsertNewline()
				popupDismissed = false
			case KeyPaste:
				ed.PasteText(kev.Text)
				popupDismissed = false
			case KeyRune:
				ed.InsertRune(kev.Rune)
				popupDismissed = false
			case KeyEnter:
				if ed.TrailingBackslashNewline() {
					popupDismissed = false
				} else if kind == "at" && len(items) > 0 {
					applyPopupCompletion(ed, kind, atStart, items[clampIdx(popupIdx, len(items))], customSlashCommands(se))
					popupIdx = 0
				} else if !ed.IsEmpty() {
					displayMsg := strings.TrimSpace(ed.Text())
					msg := strings.TrimSpace(ed.ExpandedText())
					ed.AddHistory(msg)
					ed.Clear()
					popupIdx = 0
					if msg != "" {
						se.Steer(msg)
						st.QueuedSteers = append(st.QueuedSteers, displayMsg)
					}
				}
			}
			renderLive()

		case <-tick.C:
			st.SpinnerIdx++
			if activeModal == nil && activeAsk == nil {
				renderLive()
			}

		case err := <-turnDone:
			for {
				select {
				case ev := <-evCh:
					handleEvent(ev)
				default:
					goto drained
				}
			}
		drained:
			flushThinking()
			if flushed := md.Flush(); len(flushed) > 0 {
				renderer.Commit(flushed...)
			}
			renderer.ClearLive()
			if err != nil {
				if errors.Is(err, context.Canceled) {
					renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Interrupted " + ColInactive + "· What should pxs do instead?" + ColReset)
				} else {
					renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Error: " + err.Error() + ColReset)
				}
			}
			return
		}
	}
}

func buildEditorPopup(ed *Editor, fileIdx *FileIndex, dismissed bool, custom []projectctx.CustomCommand) (kind string, items []PopupItem, atStart int) {
	if dismissed || ed.IsVimNormal() {
		return "", nil, 0
	}
	if q, ok := ed.SlashQuery(); ok {
		return "slash", FilterSlashCommandsWithCustom(q, custom), 0
	}
	if q, sc, ok := ed.AtMentionQuery(); ok {
		if fileIdx != nil {
			fileIdx.EnsureLoadedAsync(nil)
			matches := fileIdx.Match(q, 5)
			items = make([]PopupItem, len(matches))
			for i, m := range matches {
				items[i] = PopupItem{Label: "@" + m, Value: m}
			}
		}
		return "at", items, sc
	}
	return "", nil, 0
}

func applyPopupCompletion(ed *Editor, kind string, atStart int, sel PopupItem, custom []projectctx.CustomCommand) {
	if kind == "slash" {
		cmdMeta, hasArg := findSlashCmd(sel.Value, custom)
		if hasArg {
			ed.SetText(cmdMeta.Name + " ")
		} else {
			ed.SetText(cmdMeta.Name)
		}
	} else if kind == "at" {
		ed.ReplaceAtMention(atStart, sel.Value)
	}
}

func parseModelSlotArgs(args []string) (slot, modelID string, ok bool) {
	if len(args) == 1 {
		first := strings.ToLower(args[0])
		if first == "fast" || first == "main" || first == "plan" {
			return "", "", false
		}
		return "main", args[0], true
	}
	if len(args) == 2 {
		first := strings.ToLower(args[0])
		if first == "fast" || first == "main" || first == "plan" {
			return first, args[1], strings.TrimSpace(args[1]) != ""
		}
	}
	return "", "", false
}

func sandboxSetting(current bool, arg string) (enabled bool, valid bool) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "":
		return !current, true
	case "on", "true", "1", "yes":
		return true, true
	case "off", "false", "0", "no":
		return false, true
	default:
		return current, false
	}
}

func isVimSlashCommand(cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/vim")
}

func handleVimSlashTTY(ed *Editor, renderer *InlineRenderer, argLine string) {
	arg := ""
	if fields := strings.Fields(argLine); len(fields) > 0 {
		arg = fields[0]
	}
	enabled, valid := sandboxSetting(ed.VimEnabled(), arg)
	if !valid {
		renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Usage: /vim [on|off]" + ColReset)
		return
	}
	ed.SetVimEnabled(enabled)
	if enabled {
		renderer.Commit("  " + ColSubtle + "⎿  " + ColCyan + "Vim modal editing enabled ([VIM:INSERT])" + ColReset)
	} else {
		renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "Vim modal editing disabled" + ColReset)
	}
}

func effortDisplay(value string) string {
	if strings.TrimSpace(value) == "" {
		return "auto"
	}
	return value
}

func setSlotModel(se *engine.SessionEngine, slot, modelID string) {
	switch strings.ToLower(slot) {
	case "fast":
		se.Cfg.Slots.Fast = modelID
	case "plan":
		se.Cfg.Slots.Plan = modelID
	default:
		se.Cfg.Slots.Main = modelID
	}
}

func checkpointPopupItems(checkpoints []engine.TurnCheckpointInfo) []PopupItem {
	items := make([]PopupItem, 0, len(checkpoints))
	for i := len(checkpoints) - 1; i >= 0; i-- {
		cp := checkpoints[i]
		hash := cp.GitTreeHash
		if len(hash) > 10 {
			hash = hash[:10]
		}
		if hash == "" {
			hash = "no-tree"
		}
		prompt := strings.TrimSpace(strings.SplitN(cp.Prompt, "\n", 2)[0])
		if prompt == "" {
			prompt = "turn checkpoint"
		}
		items = append(items, PopupItem{
			Label:       fmt.Sprintf("#%d %s", cp.Index, hash),
			Description: prompt,
			Value:       strconv.Itoa(cp.Index),
		})
	}
	return items
}

func contextBreakdownLines(stats engine.ContextStats, colored bool) []string {
	bar := contextUsageBar(stats.Percent, 28)
	pctCol := contextColor(stats.Percent)
	textCol, bold, reset := ColText, ColBold, ColReset
	if !colored {
		pctCol, textCol, bold, reset = "", "", "", ""
	}
	return []string{
		"",
		textCol + bold + "Context Window" + reset,
		fmt.Sprintf("  %s%s%s %d%% (%s / %s tokens)", pctCol, bar, reset, stats.Percent, formatCompactTokens(stats.UsedTokens), formatCompactTokens(stats.WindowTokens)),
		fmt.Sprintf("  System prompt   : %s", formatCompactTokens(stats.SystemTokens)),
		fmt.Sprintf("  Project context : %s", formatCompactTokens(stats.ProjectTokens)),
		fmt.Sprintf("  Tool schemas    : %s", formatCompactTokens(stats.ToolsTokens)),
		fmt.Sprintf("  Messages        : %s", formatCompactTokens(stats.MessageTokens)),
	}
}

type replDoctorCheck struct {
	level  string
	name   string
	detail string
}

func collectReplDoctorChecks(se *engine.SessionEngine) []replDoctorCheck {
	checks := make([]replDoctorCheck, 0, 7)
	if path, err := exec.LookPath("git"); err == nil {
		checks = append(checks, replDoctorCheck{level: "ok", name: "git", detail: path})
	} else {
		checks = append(checks, replDoctorCheck{level: "fail", name: "git", detail: "not found on PATH"})
	}

	sandboxAvailable, sandboxDetail := permission.SandboxStatus(runtime.GOOS)
	sandboxLevel := "warn"
	if sandboxAvailable {
		sandboxLevel = "ok"
	}
	checks = append(checks, replDoctorCheck{level: sandboxLevel, name: "sandbox", detail: sandboxDetail})

	if strings.TrimSpace(se.Cfg.APIKey) != "" {
		checks = append(checks, replDoctorCheck{level: "ok", name: "API key", detail: "configured"})
	} else {
		checks = append(checks, replDoctorCheck{level: "warn", name: "API key", detail: "not configured"})
	}
	checks = append(checks, replGatewayCheck(se))

	if srvs := se.MCP.Status(); len(srvs) > 0 {
		toolCount := 0
		for _, srv := range srvs {
			toolCount += len(srv.ToolNames)
		}
		checks = append(checks, replDoctorCheck{level: "ok", name: "MCP", detail: fmt.Sprintf("%d connected, %d tools", len(srvs), toolCount)})
	} else {
		checks = append(checks, replDoctorCheck{level: "warn", name: "MCP", detail: "no servers connected"})
	}

	bundle := projectctx.Load(se.Cfg.WorkDir)
	if bundle != nil && strings.TrimSpace(bundle.Instructions) != "" {
		checks = append(checks, replDoctorCheck{level: "ok", name: "AGENTS.md", detail: "project instructions discovered"})
	} else {
		checks = append(checks, replDoctorCheck{level: "warn", name: "AGENTS.md", detail: "no project instructions discovered"})
	}
	return checks
}

func replGatewayCheck(se *engine.SessionEngine) replDoctorCheck {
	base := strings.TrimRight(strings.TrimSpace(se.Cfg.BaseURL), "/")
	if base == "" {
		return replDoctorCheck{level: "fail", name: "gateway", detail: "empty base URL"}
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/v1") {
		endpoint += "/v1"
	}
	endpoint += "/credits"
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return replDoctorCheck{level: "fail", name: "gateway", detail: err.Error()}
	}
	if se.Cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+se.Cfg.APIKey)
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return replDoctorCheck{level: "fail", name: "gateway", detail: "unreachable: " + err.Error()}
	}
	_ = resp.Body.Close()
	return replDoctorCheck{level: "ok", name: "gateway", detail: fmt.Sprintf("reachable (HTTP %d)", resp.StatusCode)}
}

func renderReplDoctorLines(checks []replDoctorCheck, colored bool) []string {
	lines := []string{"", ColText + ColBold + "pxs doctor" + ColReset}
	for _, chk := range checks {
		col := ColGreen
		switch chk.level {
		case "warn":
			col = ColAmber
		case "fail":
			col = ColRed
		}
		lines = append(lines, fmt.Sprintf("  %s[%s]%s %-10s %s", col, chk.level, ColReset, chk.name, chk.detail))
	}
	if !colored {
		for i := range lines {
			lines[i] = StripANSI(lines[i])
		}
	}
	return lines
}

func splitMCPPromptInvocation(cmdLine string) (server, promptName, argLine string, ok bool) {
	trimmed := strings.TrimSpace(cmdLine)
	if !strings.HasPrefix(trimmed, "/mcp__") {
		return "", "", "", false
	}
	token := trimmed
	if idx := strings.IndexAny(trimmed, " \t\n"); idx >= 0 {
		token = trimmed[:idx]
		argLine = strings.TrimSpace(trimmed[idx+1:])
	}
	rest := strings.TrimPrefix(token, "/mcp__")
	parts := strings.SplitN(rest, "__", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], argLine, true
}

// expandMCPPrompt resolves an MCP server prompt into user-turn text. The
// manager owns argument syntax; the TUI passes the raw suffix after the command.
func expandMCPPrompt(se *engine.SessionEngine, server, promptName, argLine string) (string, error) {
	if se == nil || se.MCP == nil {
		return "", fmt.Errorf("MCP manager is not initialized")
	}
	expanded, err := se.MCP.GetPrompt(context.Background(), server, promptName, argLine)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(expanded) == "" {
		return "", fmt.Errorf("MCP prompt expanded to empty text")
	}
	return expanded, nil
}

func remoteResourceSummary(resource mcp.RemoteResource) string {
	label := resource.Name
	if label == "" {
		label = resource.URI
	}
	if label == "" {
		label = "(unnamed resource)"
	}
	if resource.Server != "" {
		label = resource.Server + ":" + label
	}
	if resource.URI != "" && resource.URI != resource.Name {
		label += " (" + resource.URI + ")"
	}
	if resource.Description != "" {
		label += " — " + resource.Description
	}
	return label
}

func remotePromptSummary(prompt mcp.RemotePrompt) string {
	label := prompt.Name
	if label == "" {
		label = "(unnamed prompt)"
	}
	if prompt.Server != "" {
		label = prompt.Server + ":" + label
	}
	if prompt.Description != "" {
		label += " — " + prompt.Description
	}
	return label
}

func handleSlashCommandTTY(
	se *engine.SessionEngine,
	cmdLine string,
	renderer *InlineRenderer,
	keyCh <-chan KeyEvent,
	resizeCh <-chan os.Signal,
	stdoutFD int,
	showThinking *bool,
	editors ...*Editor,
) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return false
	}
	cmd := strings.ToLower(fields[0])
	arg := ""
	if len(fields) > 1 {
		arg = fields[1]
	}
	cols, _ := renderer.Size()

	if server, promptName, promptArgs, isMCPPrompt := splitMCPPromptInvocation(cmdLine); isMCPPrompt {
		expanded, err := expandMCPPrompt(se, server, promptName, promptArgs)
		if err != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "MCP prompt error: " + err.Error() + ColReset)
			return false
		}
		renderer.Commit(FormatUserPromptCommit(cmdLine, cols)...)
		renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "Expanded MCP prompt " + server + "/" + promptName + ColReset)
		executeTurnTTY(se, expanded, renderer, NewEditor(nil), nil, keyCh, resizeCh, stdoutFD, showThinking, 1)
		return false
	}

	if handleExtraSlashCommandTTY(se, cmdLine, renderer, keyCh, resizeCh, stdoutFD) {
		return false
	}
	if handleClassicSlashCommandTTY(se, cmdLine, renderer, keyCh, resizeCh, stdoutFD) {
		return false
	}

	switch cmd {
	case "/quit", "/exit", "/q":
		return true

	case "/help", "/h":
		renderer.Commit(
			"",
			ColText+ColBold+"Slash Commands"+ColReset,
			"  "+ColCyan+"/mode [name]     "+ColInactive+"Switch permission mode (default, auto-edit, plan, bypass)"+ColReset,
			"  "+ColCyan+"/bypass [on|off] "+ColInactive+"Toggle bypass permissions mode"+ColReset,
			"  "+ColCyan+"/preset [name]   "+ColInactive+"Switch 3-slot preset (hybrid, flagship, codex-hybrid, turbo-cn)"+ColReset,
			"  "+ColCyan+"/model [fast|main|plan] <id> "+ColInactive+"Pick catalog model or override a routing slot"+ColReset,
			"  "+ColCyan+"/effort [level]  "+ColInactive+"Select reasoning effort (low, medium, high, max, off, auto)"+ColReset,
			"  "+ColCyan+"/sandbox [on|off]"+ColInactive+"Toggle OS command sandboxing"+ColReset,
			"  "+ColCyan+"/resume [id]     "+ColInactive+"Browse and switch to a saved DAG session"+ColReset,
			"  "+ColCyan+"/undo            "+ColInactive+"Rollback last turn's conversation & workspace edits"+ColReset,
			"  "+ColCyan+"/rewind          "+ColInactive+"Rewind conversation & workspace to a turn checkpoint"+ColReset,
			"  "+ColCyan+"/diff            "+ColInactive+"Show unified diff of workspace changes"+ColReset,
			"  "+ColCyan+"/compact         "+ColInactive+"Compact conversation history via Fast slot"+ColReset,
			"  "+ColCyan+"/cost            "+ColInactive+"Detailed token usage, cache hit ratio & savings"+ColReset,
			"  "+ColCyan+"/context         "+ColInactive+"Show visual context-window token breakdown"+ColReset,
			"  "+ColCyan+"/doctor          "+ColInactive+"Check git, sandbox, gateway, MCP & instructions health"+ColReset,
			"  "+ColCyan+"/review [focus]  "+ColInactive+"Review current git status and diff for bugs"+ColReset,
			"  "+ColCyan+"/todo            "+ColInactive+"Display active task checklist"+ColReset,
			"  "+ColCyan+"/init            "+ColInactive+"Analyze the codebase and create/update AGENTS.md"+ColReset,
			"  "+ColCyan+"/memory          "+ColInactive+"Show memory files (prefix a prompt with # to save a note)"+ColReset,
			"  "+ColCyan+"/bashes          "+ColInactive+"List background shells started with run_in_background"+ColReset,
			"  "+ColCyan+"/thinking        "+ColInactive+"Toggle verbose thinking trace (ctrl+o)"+ColReset,
			"  "+ColCyan+"/vim [on|off]    "+ColInactive+"Toggle Vim modal editing (NORMAL / INSERT)"+ColReset,
			"  "+ColCyan+"/mcp             "+ColInactive+"List MCP tools/resources/prompts; /mcp__server__prompt expands prompts"+ColReset,
			"  "+ColCyan+"/share [--upload]"+ColInactive+"Export HTML session replay card (& optional share link)"+ColReset,
			"  "+ColCyan+"/status          "+ColInactive+"Show session, model, permission, MCP & balance status"+ColReset,
			"  "+ColCyan+"/config          "+ColInactive+"Show effective configuration with secrets masked"+ColReset,
			"  "+ColCyan+"/permissions     "+ColInactive+"List or add session permission rules"+ColReset,
			"  "+ColCyan+"/hooks           "+ColInactive+"List configured lifecycle hook counts"+ColReset,
			"  "+ColCyan+"/agents          "+ColInactive+"List built-in and custom subagents"+ColReset,
			"  "+ColCyan+"/add-dir <path>  "+ColInactive+"Add an additional workspace directory"+ColReset,
			"  "+ColCyan+"/export [file]   "+ColInactive+"Export conversation as Markdown"+ColReset,
			"  "+ColCyan+"/output-style    "+ColInactive+"Select or set the response output style"+ColReset,
			"  "+ColCyan+"/statusline      "+ColInactive+"Set a custom status-line command or turn it off"+ColReset,
			"  "+ColCyan+"/btw <question>  "+ColInactive+"Ask a quick side question without adding to session history"+ColReset,
			"  "+ColCyan+"/copy [code|N]   "+ColInactive+"Copy last assistant response or code block to clipboard"+ColReset,
			"  "+ColCyan+"/rename <title>  "+ColInactive+"Rename the current session title"+ColReset,
			"  "+ColCyan+"/fork [title]    "+ColInactive+"Fork the current conversation into a new session ID"+ColReset,
			"  "+ColCyan+"/commit [hint]   "+ColInactive+"Inspect git changes and create a well-crafted commit"+ColReset,
			"  "+ColCyan+"/pr-comments [pr]"+ColInactive+"Fetch GitHub PR review comments via gh and address them"+ColReset,
			"  "+ColCyan+"/security-review "+ColInactive+"Audit pending git changes for security vulnerabilities"+ColReset,
			"  "+ColCyan+"/theme [name]    "+ColInactive+"Switch TUI color theme: dark, light, or daltonized"+ColReset,
			"  "+ColCyan+"/terminal-setup  "+ColInactive+"Configure Shift+Enter newline keybinding for your terminal"+ColReset,
			"  "+ColCyan+"/login <sk-...>  "+ColInactive+"Save ProxyStacks API key for this session"+ColReset,
			"  "+ColCyan+"/logout          "+ColInactive+"Remove saved ProxyStacks credentials"+ColReset,
			"  "+ColCyan+"/clear           "+ColInactive+"Clear screen and redraw header"+ColReset,
			"  "+ColCyan+"/exit            "+ColInactive+"Quit pxs"+ColReset,
		)
		if custom := customSlashCommands(se); len(custom) > 0 {
			var lines []string
			lines = append(lines, "", ColText+ColBold+"Custom Commands (.pxs/commands)"+ColReset)
			for _, cc := range custom {
				lines = append(lines, fmt.Sprintf("  %s/%-16s %s%s%s", ColCyan, cc.Name, ColInactive, cc.Description, ColReset))
			}
			renderer.Commit(lines...)
		}

	case "/mode":
		if arg == "" {
			items := []PopupItem{
				{Label: "default", Description: "Ask before editing files or running commands", Value: "default"},
				{Label: "auto-edit", Description: "Accept workspace edits automatically", Value: "auto-edit"},
				{Label: "plan", Description: "Read-only planning mode routed to Plan slot", Value: "plan"},
				{Label: "bypass", Description: "Bypass permission prompts (protected paths still guarded)", Value: "bypass"},
			}
			if chosen, ok := runSelectorModalTTY("Permission Mode", items, renderer, keyCh, resizeCh, stdoutFD); ok {
				se.Policy.SetMode(config.PermissionMode(chosen))
				renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Permission mode set to " + chosen + ColReset)
			}
			return false
		}
		norm, ok := config.NormalizePermissionMode(arg)
		if !ok {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + fmt.Sprintf("Unknown mode %q (default, auto-edit, plan, bypass)", arg) + ColReset)
			return false
		}
		se.Policy.SetMode(norm)
		renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Permission mode set to " + arg + ColReset)

	case "/bypass":
		switch strings.ToLower(arg) {
		case "off", "false", "0":
			se.Policy.SetMode(config.PermDefault)
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "Bypass permissions disabled (default mode)" + ColReset)
		case "on", "true", "1":
			se.Policy.SetMode(config.PermYolo)
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "⏵⏵ Bypass permissions enabled" + ColReset)
		default:
			if se.Policy.Mode() == config.PermYolo {
				se.Policy.SetMode(config.PermDefault)
				renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "Bypass permissions disabled (default mode)" + ColReset)
			} else {
				se.Policy.SetMode(config.PermYolo)
				renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "⏵⏵ Bypass permissions enabled" + ColReset)
			}
		}

	case "/preset":
		if arg == "" {
			items := []PopupItem{
				{Label: "hybrid", Description: "Fast=deepseek-v4.1-flash · Main=claude-sonnet-4-6 · Plan=claude-opus-4-6", Value: "hybrid"},
				{Label: "flagship", Description: "Fast=claude-haiku-4-5 · Main=claude-sonnet-4-6 · Plan=claude-opus-4-7", Value: "flagship"},
				{Label: "codex-hybrid", Description: "Fast=deepseek-v4.1-flash · Main=gpt-5.2-codex · Plan=gpt-5.3-codex", Value: "codex-hybrid"},
				{Label: "turbo-cn", Description: "Fast=deepseek-v4.1-flash · Main=qwen3-coder-plus · Plan=deepseek-v4", Value: "turbo-cn"},
			}
			if chosen, ok := runSelectorModalTTY("3-Slot Routing Preset", items, renderer, keyCh, resizeCh, stdoutFD); ok && se.Cfg.ApplyPreset(chosen) {
				_ = se.Cfg.Save()
				renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("%sPreset switched to %s%s (fast=%s, main=%s, plan=%s)",
					ColGreen, se.Cfg.Preset, ColReset, se.Cfg.Slots.Fast, se.Cfg.Slots.Main, se.Cfg.Slots.Plan))
			}
			return false
		}
		if !se.Cfg.ApplyPreset(arg) {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + fmt.Sprintf("Unknown preset %q", arg) + ColReset)
			return false
		}
		_ = se.Cfg.Save()
		renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("%sPreset switched to %s%s", ColGreen, se.Cfg.Preset, ColReset))

	case "/model":
		if len(fields) == 1 {
			items := catalogModelPopupItems(se.Router.CatalogModels())
			if len(items) == 0 {
				renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("fast=%s · main=%s · plan=%s",
					se.Cfg.Slots.Fast, se.Cfg.Slots.Main, se.Cfg.Slots.Plan))
				return false
			}
			if chosen, ok := runSelectorModalTTY("Main Slot Model", items, renderer, keyCh, resizeCh, stdoutFD); ok {
				setSlotModel(se, "main", chosen)
				renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Main slot model set to " + chosen + ColReset)
			}
			return false
		}
		slot, modelID, ok := parseModelSlotArgs(fields[1:])
		if !ok {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Usage: /model [fast|main|plan] <model-id>" + ColReset)
			return false
		}
		setSlotModel(se, slot, modelID)
		renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + strings.ToUpper(slot[:1]) + slot[1:] + " slot model set to " + modelID + ColReset)

	case "/effort":
		if arg == "" {
			if chosen, ok := runSelectorModalTTY("Reasoning Effort", effortPopupItems(), renderer, keyCh, resizeCh, stdoutFD); ok {
				norm, _ := config.NormalizeEffort(chosen)
				se.Cfg.ReasoningEffort = norm
				renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Reasoning effort set to " + effortDisplay(norm) + ColReset)
			}
			return false
		}
		norm, ok := config.NormalizeEffort(arg)
		if !ok {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + fmt.Sprintf("Invalid effort %q (low, medium, high, max, off, auto)", arg) + ColReset)
			return false
		}
		se.Cfg.ReasoningEffort = norm
		renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Reasoning effort set to " + effortDisplay(norm) + ColReset)

	case "/sandbox":
		enabled, valid := sandboxSetting(se.Cfg.Sandbox, arg)
		if !valid {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Usage: /sandbox [on|off]" + ColReset)
			return false
		}
		se.SetSandbox(enabled)
		state := "disabled"
		col := ColInactive
		if enabled {
			state = "enabled"
			col = ColGreen
		}
		renderer.Commit("  " + ColSubtle + "⎿  " + col + "OS command sandbox " + state + ColReset)

	case "/rewind":
		checkpoints := se.ListCheckpoints()
		if len(checkpoints) == 0 {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "No turn checkpoints yet" + ColReset)
			return false
		}
		idx := -1
		if arg != "" {
			parsed, perr := strconv.Atoi(arg)
			if perr != nil {
				renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Usage: /rewind [checkpoint-index]" + ColReset)
				return false
			}
			idx = parsed
		} else {
			items := checkpointPopupItems(checkpoints)
			chosen, ok := runSelectorModalTTY("Rewind Checkpoint", items, renderer, keyCh, resizeCh, stdoutFD)
			if !ok {
				return false
			}
			idx, _ = strconv.Atoi(chosen)
		}
		msg, rwErr := se.RewindToCheckpoint(context.Background(), idx)
		if rwErr != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + rwErr.Error() + ColReset)
		} else {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + msg + ColReset)
		}

	case "/context":
		stats := se.ContextBreakdown()
		renderer.Commit(contextBreakdownLines(stats, true)...)

	case "/doctor":
		renderer.Commit(renderReplDoctorLines(collectReplDoctorChecks(se), true)...)

	case "/resume":
		targetID := arg
		if targetID == "" {
			list := se.Store.ListSessions()
			if len(list) == 0 {
				renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "No saved sessions yet" + ColReset)
				return false
			}
			limit := minInt(len(list), 12)
			items := make([]PopupItem, limit)
			for i := 0; i < limit; i++ {
				m := list[i]
				short := m.ID
				if len(short) > 8 {
					short = short[:8]
				}
				items[i] = PopupItem{
					Label:       short + " [" + m.PresetMode + "]",
					Description: fmt.Sprintf("$%.4f · %s", m.TotalCostUSD, m.Title),
					Value:       m.ID,
				}
			}
			chosen, ok := runSelectorModalTTY("Resume Session", items, renderer, keyCh, resizeCh, stdoutFD)
			if !ok {
				return false
			}
			targetID = chosen
		}
		if err := se.SwitchSession(targetID); err != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + err.Error() + ColReset)
			return false
		}
		renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Resumed session " + targetID + ColReset)
		commitResumedPreview(renderer, se, cols)

	case "/thinking":
		*showThinking = !*showThinking
		if *showThinking {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Verbose thinking trace ON" + ColReset)
		} else {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "Verbose thinking trace OFF" + ColReset)
		}

	case "/vim":
		if len(editors) == 0 || editors[0] == nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Vim mode is only available in the interactive composer" + ColReset)
		} else {
			handleVimSlashTTY(editors[0], renderer, arg)
		}

	case "/login":
		if arg == "" {
			renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("Get your key at %s/dashboard/keys and run `/login sk-...`", se.Cfg.BaseURL))
			return false
		}
		se.Cfg.APIKey = arg
		_ = config.SaveCredentials(se.Cfg.DataDir, config.Credentials{
			APIKey:  arg,
			BaseURL: se.Cfg.BaseURL,
		})
		renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "ProxyStacks API key saved" + ColReset)

	case "/undo":
		msg, err := se.UndoLastTurn(context.Background())
		if err != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + err.Error() + ColReset)
		} else {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + msg + ColReset)
		}

	case "/diff":
		d, err := se.WorkspaceDiff(context.Background())
		if err != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + err.Error() + ColReset)
		} else if strings.TrimSpace(d) == "" {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "No workspace changes in this session" + ColReset)
		} else {
			lines, add, rem := FormatInlineDiff(d, cols)
			renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("%sWorkspace diff (+%d / -%d):%s", ColCyan, add, rem, ColReset))
			renderer.Commit(lines...)
		}

	case "/compact":
		did, before, after, err := se.CompactStatus(context.Background(), func(ev ir.EngineEvent) {
			if ev.Type == ir.EventCompactStart {
				renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("%sCompacting context (~%d tokens)…%s", ColAmber, ev.TokensBefore, ColReset))
			}
		})
		if err != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Compact failed: " + err.Error() + ColReset)
		} else if !did {
			renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("%sConversation already compact (~%d tokens)%s", ColInactive, before, ColReset))
		} else {
			renderer.Commit("  " + ColSubtle + "⎿  " + fmt.Sprintf("%sCompacted %d → %d tokens%s", ColGreen, before, after, ColReset))
		}

	case "/cost":
		u, c := se.Totals()
		used, win, pct := se.ContextUsage()
		renderer.Commit(
			"",
			ColText+ColBold+"Session Cost & ProxyStacks Savings"+ColReset,
			fmt.Sprintf("  Context window          : %d%% (%s / %s tokens)", pct, formatCompactTokens(used), formatCompactTokens(win)),
			fmt.Sprintf("  Input tokens (uncached) : %d", u.InputTokens),
			fmt.Sprintf("  Cache read / write      : %d / %d (%.1f%% hit)", u.CacheReadInputTokens, u.CacheCreationInputTokens, u.CacheHitRatio()*100),
			fmt.Sprintf("  Output tokens           : %d", u.OutputTokens),
			fmt.Sprintf("  Actual spend            : $%.4f USD", c.ActualCostUSD),
			fmt.Sprintf("  Uncached Opus baseline  : $%.4f USD", c.BaselineOpusCostUSD),
			fmt.Sprintf("  %sTotal saved             : $%.4f USD (%.1f%%)%s", ColGreen, c.TotalSavedUSD(), c.SavedPercent(), ColReset),
		)

	case "/todo":
		items := se.TodoTool.Items()
		if len(items) == 0 {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "No active tasks" + ColReset)
		} else {
			var lines []string
			for _, it := range items {
				lines = append(lines, fmt.Sprintf("  [%s] %s", it.Status, it.Content))
			}
			renderer.Commit(lines...)
		}

	case "/mcp":
		var srvs = se.MCP.Status()
		if len(srvs) == 0 {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "No MCP servers connected (.mcp.json / ~/.pxs/mcp.json)" + ColReset)
		} else {
			var lines []string
			for _, srv := range srvs {
				lines = append(lines, fmt.Sprintf("  %s• %s%s (%d tools): %s", ColCyan, srv.Name, ColReset, len(srv.ToolNames), strings.Join(srv.ToolNames, ", ")))
			}
			resources := se.MCP.ListResources()
			if len(resources) > 0 {
				lines = append(lines, fmt.Sprintf("  %sResources (%d):%s", ColText, len(resources), ColReset))
				for i, resource := range resources {
					if i >= 12 {
						lines = append(lines, fmt.Sprintf("    %s… +%d more%s", ColInactive, len(resources)-i, ColReset))
						break
					}
					lines = append(lines, "    "+ColInactive+remoteResourceSummary(resource)+ColReset)
				}
			}
			prompts := se.MCP.ListPrompts()
			if len(prompts) > 0 {
				lines = append(lines, fmt.Sprintf("  %sPrompts (%d):%s", ColText, len(prompts), ColReset))
				for i, prompt := range prompts {
					if i >= 12 {
						lines = append(lines, fmt.Sprintf("    %s… +%d more%s", ColInactive, len(prompts)-i, ColReset))
						break
					}
					lines = append(lines, "    "+ColInactive+remotePromptSummary(prompt)+ColReset)
				}
			}
			renderer.Commit(lines...)
		}

	case "/share":
		upload := strings.EqualFold(arg, "--upload") || strings.EqualFold(arg, "upload")
		outFile := ""
		if !upload && arg != "" {
			outFile = arg
		}
		savedPath, htmlDoc, meta, serr := share.ExportSessionHTML(se.Cfg, se.Store, se.SessionID(), outFile)
		if serr != nil {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "Share failed: " + serr.Error() + ColReset)
		} else {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + "Exported replay HTML: " + savedPath + ColReset)
			if upload || (se.Cfg.APIKey != "" && strings.Contains(strings.ToLower(se.Cfg.BaseURL), "proxystacks.com")) {
				if url, uerr := share.UploadSessionHTML(context.Background(), se.Cfg, meta.ID, meta.Title, htmlDoc); uerr == nil {
					renderer.Commit("  " + ColSubtle + "⎿  " + ColCyan + "Share link: " + url + ColReset)
				} else if upload {
					renderer.Commit("  " + ColSubtle + "⎿  " + ColAmber + "Upload skipped: " + uerr.Error() + ColReset)
				}
			}
		}

	case "/memory":
		files := se.MemoryFiles()
		lines := []string{"  " + ColSubtle + "⎿  " + ColText + "Memory files" + ColInactive + " (prefix a prompt with # to save a note to ./AGENTS.md)" + ColReset}
		if len(files) == 0 {
			lines = append(lines, "     "+ColInactive+"(none yet)"+ColReset)
		}
		for _, f := range files {
			lines = append(lines, "     "+ColCyan+shortenHomePath(f)+ColReset)
		}
		renderer.Commit(lines...)

	case "/bashes":
		shells := se.Shells.List()
		if len(shells) == 0 {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "No background shells" + ColReset)
			return false
		}
		var lines []string
		for _, s := range shells {
			col := ColGreen
			switch s.Status {
			case "running":
				col = ColCyan
			case "failed", "killed":
				col = ColRed
			}
			lines = append(lines, fmt.Sprintf("  %s%-8s%s %s%-9s%s %s", ColText, s.ID, ColReset, col, s.Status, ColReset,
				TruncateANSI(s.Command, maxInt(cols-24, 20), "…")))
		}
		renderer.Commit(lines...)

	case "/clear":
		_, _ = os.Stdout.WriteString("\x1b[2J\x1b[H")
		renderer.Commit(RenderWelcomeBox(se, cols)...)

	default:
		renderer.Commit("  " + ColSubtle + "⎿  " + ColAmber + fmt.Sprintf("Unknown command %q (type /help)", cmd) + ColReset)
	}
	return false
}

func runSelectorModalTTY(
	title string,
	items []PopupItem,
	renderer *InlineRenderer,
	keyCh <-chan KeyEvent,
	resizeCh <-chan os.Signal,
	stdoutFD int,
) (string, bool) {
	if len(items) == 0 {
		return "", false
	}
	sel := 0
	redraw := func() {
		c, _ := renderer.Size()
		renderer.Render(RenderSelectorModal(title, items, sel, c), 0, 0, false)
	}
	redraw()

	for {
		select {
		case <-resizeCh:
			nc, nr := TermSize(stdoutFD)
			renderer.SetSize(nc, nr)
			redraw()
		case kev, ok := <-keyCh:
			if !ok {
				renderer.ClearLive()
				return "", false
			}
			switch kev.Kind {
			case KeyUp:
				if sel > 0 {
					sel--
				} else {
					sel = len(items) - 1
				}
				redraw()
			case KeyDown:
				sel = (sel + 1) % len(items)
				redraw()
			case KeyEnter:
				renderer.ClearLive()
				return items[sel].Value, true
			case KeyEscape, KeyCtrlC:
				renderer.ClearLive()
				return "", false
			}
		}
	}
}

func commandExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func runQuickBashTTY(se *engine.SessionEngine, cmdLine string, renderer *InlineRenderer, cols int) {
	if cmdLine == "" {
		return
	}
	renderer.Commit("", ColText+"⏺ "+ColBold+ColBright+"Bash"+ColReset+"("+ColText+cmdLine+ColReset+")")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shellBin, shellArgsFor, _ := shell.Resolve()
	cmd := exec.CommandContext(ctx, shellBin, shellArgsFor(cmdLine)...)
	cmd.Dir = se.Cfg.WorkDir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	txt := strings.TrimRight(out.String(), "\n")
	se.RecordLocalCommand(cmdLine, txt, commandExitCode(err))
	if txt == "" && err == nil {
		renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "(No output)" + ColReset)
		return
	}
	lines := strings.Split(txt, "\n")
	if len(lines) > 20 {
		lines = append(lines[:20], fmt.Sprintf("… (+%d more lines)", len(lines)-20))
	}
	for i, l := range lines {
		pfx := "     "
		if i == 0 {
			pfx = "  " + ColSubtle + "⎿  "
		}
		col := ColText
		if err != nil {
			col = ColRed
		}
		renderer.Commit(pfx + col + TruncateANSI(l, maxInt(cols-8, 24), "…") + ColReset)
	}
}

func commitResumedPreview(renderer *InlineRenderer, se *engine.SessionEngine, cols int) {
	recent := se.RecentMessages(4)
	if len(recent) == 0 {
		return
	}
	renderer.Commit("", "  "+ColInactive+"─── Recent History ───"+ColReset)
	maxW := maxInt(cols-6, 24)
	for _, m := range recent {
		txt := strings.TrimSpace(m.PlainText())
		if txt == "" {
			continue
		}
		firstLine := strings.SplitN(txt, "\n", 2)[0]
		if m.Role == ir.RoleUser {
			renderer.Commit("  " + ColSubtle + "❯ " + ColInactive + TruncateANSI(firstLine, maxW, "…") + ColReset)
		} else {
			renderer.Commit("  " + ColText + "⏺ " + ColInactive + TruncateANSI(firstLine, maxW, "…") + ColReset)
		}
	}
}

// runNonTTY preserves clean, deterministic line-buffered interaction for piped scripts and CI tests.
func runNonTTY(se *engine.SessionEngine, initialPrompt string) error {
	fmt.Printf("pxs v%s | preset=%s (%s) | session=%s\n",
		config.Version, se.Cfg.Preset, se.Cfg.Slots.Main, se.SessionID())

	reader := bufio.NewReader(os.Stdin)
	if strings.TrimSpace(initialPrompt) != "" {
		runNonTTYTurn(se, initialPrompt, reader)
	}

	for {
		fmt.Print("❯ ")
		line, err := reader.ReadString('\n')
		if errors.Is(err, io.EOF) && strings.TrimSpace(line) == "" {
			fmt.Println("Goodbye!")
			return nil
		}
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			switch {
			case isMemoryShortcut(trimmed):
				if path, merr := se.AddMemory(strings.TrimSpace(trimmed[1:])); merr != nil {
					fmt.Printf("Memory error: %v\n", merr)
				} else {
					fmt.Printf("Saved to memory: %s\n", path)
				}
			case isInitCommand(trimmed):
				runNonTTYTurn(se, engine.InitPrompt, reader)
			case isReviewCommand(trimmed):
				runNonTTYTurn(se, buildReviewPrompt(se.Cfg.WorkDir, slashCommandArgs(trimmed)), reader)
			case isClassicWorkflowCommand(trimmed):
				wfPrompt, _ := resolveClassicWorkflowPrompt(se.Cfg.WorkDir, trimmed, slashCommandArgs(trimmed))
				runNonTTYTurn(se, wfPrompt, reader)
			case strings.HasPrefix(trimmed, "/"):
				if server, promptName, promptArgs, isMCPPrompt := splitMCPPromptInvocation(trimmed); isMCPPrompt {
					expanded, err := expandMCPPrompt(se, server, promptName, promptArgs)
					if err != nil {
						fmt.Printf("MCP prompt error: %v\n", err)
					} else {
						fmt.Printf("Expanded MCP prompt %s/%s\n", server, promptName)
						runNonTTYTurn(se, expanded, reader)
					}
				} else if _, expanded, isCustom := resolveCustomSlashPrompt(se, trimmed); isCustom {
					runNonTTYTurn(se, expanded, reader)
				} else if handleNonTTYSlash(se, trimmed) {
					return nil
				}
			default:
				runNonTTYTurn(se, trimmed, reader)
			}
		}
		if errors.Is(err, io.EOF) {
			fmt.Println("Goodbye!")
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func runNonTTYTurn(se *engine.SessionEngine, prompt string, reader *bufio.Reader) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	se.SetAskUserHandler(func(_ context.Context, question string, options []string) (string, error) {
		fmt.Printf("? %s\n", question)
		for i, o := range options {
			fmt.Printf("  %d) %s\n", i+1, o)
		}
		fmt.Print("Answer: ")
		line, err := reader.ReadString('\n')
		if err != nil && len(line) == 0 {
			return "", err
		}
		return strings.TrimSpace(line), nil
	})
	defer se.SetAskUserHandler(nil)

	md := NewMarkdownStreamer(96)
	md.PlainMode = true
	err := se.RunTurn(ctx, prompt, func(ev ir.EngineEvent) {
		switch ev.Type {
		case ir.EventTextDelta:
			for _, l := range md.Feed(ev.Delta) {
				fmt.Println(StripANSI(l))
			}
		case ir.EventToolStart:
			for _, l := range md.Flush() {
				fmt.Println(StripANSI(l))
			}
			fmt.Printf("▶ %s\n", shortenSummaryWorkDir(ev.ToolSummary, se.Cfg.WorkDir))
		case ir.EventToolEnd:
			if ev.IsError {
				fmt.Printf("  ✗ %s\n", shortenSummaryWorkDir(ev.ToolSummary, se.Cfg.WorkDir))
			} else if ev.ToolDiff != "" {
				fmt.Print(udiff.Colorize(ev.ToolDiff))
			}
		case ir.EventTurnDone:
			for _, l := range md.Flush() {
				fmt.Println(StripANSI(l))
			}
		}
	}, func(_ context.Context, req ir.ApprovalRequest) ir.ApprovalDecision {
		fmt.Printf("Allow %s? [y/a/n]: ", req.Summary)
		line, _ := reader.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return ir.ApprovalAllowOnce
		case "a", "all", "always":
			return ir.ApprovalAllowSession
		default:
			return ir.ApprovalDeny
		}
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	}
}

func handleNonTTYSlash(se *engine.SessionEngine, cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	cmd := strings.ToLower(fields[0])
	arg := ""
	if len(fields) > 1 {
		arg = fields[1]
	}

	if handleExtraSlashCommandNonTTY(se, cmdLine) {
		return false
	}
	if handleClassicSlashCommandNonTTY(se, cmdLine) {
		return false
	}

	switch cmd {
	case "/quit", "/exit", "/q":
		fmt.Println("Goodbye!")
		return true
	case "/help", "/h":
		for _, sc := range BuiltinSlashCommands {
			fmt.Printf("  %-12s %s\n", sc.Name, sc.Description)
		}
		for _, cc := range customSlashCommands(se) {
			fmt.Printf("  /%-11s %s\n", cc.Name, cc.Description)
		}
	case "/mode":
		if arg == "" {
			fmt.Printf("Permission mode -> %s\n", se.Policy.CycleMode())
		} else if norm, ok := config.NormalizePermissionMode(arg); ok {
			se.Policy.SetMode(norm)
			fmt.Printf("Permission mode -> %s\n", arg)
		} else {
			fmt.Printf("Unknown mode %q (default, auto-edit, plan, bypass)\n", arg)
		}
	case "/bypass":
		if strings.EqualFold(arg, "off") || (arg == "" && se.Policy.Mode() == config.PermYolo) {
			se.Policy.SetMode(config.PermDefault)
			fmt.Println("Permission mode -> default")
		} else {
			se.Policy.SetMode(config.PermYolo)
			fmt.Println("Permission mode -> bypass")
		}
	case "/preset":
		if arg == "" {
			fmt.Printf("Active preset: %s\n", se.Cfg.Preset)
		} else if se.Cfg.ApplyPreset(arg) {
			_ = se.Cfg.Save()
			fmt.Printf("Switched preset to %s\n", se.Cfg.Preset)
		} else {
			fmt.Printf("Unknown preset %q\n", arg)
		}
	case "/model":
		if len(fields) > 1 {
			slot, modelID, ok := parseModelSlotArgs(fields[1:])
			if !ok {
				fmt.Println("Usage: /model [fast|main|plan] <model-id>")
				return false
			}
			setSlotModel(se, slot, modelID)
		}
		fmt.Printf("Slots: fast=%s | main=%s | plan=%s\n", se.Cfg.Slots.Fast, se.Cfg.Slots.Main, se.Cfg.Slots.Plan)
	case "/effort":
		if arg == "" {
			fmt.Printf("Reasoning effort: %s\n", effortDisplay(se.Cfg.ReasoningEffort))
			return false
		}
		if norm, ok := config.NormalizeEffort(arg); ok {
			se.Cfg.ReasoningEffort = norm
			fmt.Printf("Reasoning effort -> %s\n", effortDisplay(norm))
		} else {
			fmt.Printf("Invalid effort %q (low, medium, high, max, off, auto)\n", arg)
		}
	case "/sandbox":
		enabled, valid := sandboxSetting(se.Cfg.Sandbox, arg)
		if !valid {
			fmt.Println("Usage: /sandbox [on|off]")
			return false
		}
		se.SetSandbox(enabled)
		fmt.Printf("OS command sandbox -> %t\n", enabled)
	case "/vim":
		if _, valid := sandboxSetting(false, arg); !valid {
			fmt.Println("Usage: /vim [on|off]")
			return false
		}
		switch strings.ToLower(strings.TrimSpace(arg)) {
		case "off", "false", "0", "no":
			fmt.Println("Vim modal editing -> off (interactive TUI only)")
		default:
			fmt.Println("Vim modal editing -> on (interactive TUI only)")
		}
	case "/rewind":
		checkpoints := se.ListCheckpoints()
		if len(checkpoints) == 0 {
			fmt.Println("(No turn checkpoints yet)")
			return false
		}
		if arg == "" {
			for i := len(checkpoints) - 1; i >= 0; i-- {
				cp := checkpoints[i]
				fmt.Printf("  #%d %.10s %s\n", cp.Index, cp.GitTreeHash, strings.TrimSpace(strings.SplitN(cp.Prompt, "\n", 2)[0]))
			}
			fmt.Println("Use /rewind <checkpoint-index> to restore.")
			return false
		}
		idx, err := strconv.Atoi(arg)
		if err != nil {
			fmt.Println("Usage: /rewind [checkpoint-index]")
			return false
		}
		msg, rwErr := se.RewindToCheckpoint(context.Background(), idx)
		if rwErr != nil {
			fmt.Printf("Rewind error: %v\n", rwErr)
		} else {
			fmt.Println(msg)
		}
	case "/context":
		for _, line := range contextBreakdownLines(se.ContextBreakdown(), false) {
			if line != "" {
				fmt.Println(line)
			}
		}
	case "/doctor":
		for _, line := range renderReplDoctorLines(collectReplDoctorChecks(se), false) {
			if line != "" {
				fmt.Println(line)
			}
		}
	case "/undo":
		msg, err := se.UndoLastTurn(context.Background())
		if err != nil {
			fmt.Printf("Undo error: %v\n", err)
		} else {
			fmt.Println(msg)
		}
	case "/diff":
		d, err := se.WorkspaceDiff(context.Background())
		if err != nil {
			fmt.Printf("Diff error: %v\n", err)
		} else if strings.TrimSpace(d) == "" {
			fmt.Println("(No workspace file changes recorded since session start)")
		} else {
			fmt.Print(d)
		}
	case "/compact":
		did, before, after, err := se.CompactStatus(context.Background(), nil)
		if err != nil {
			fmt.Printf("Compact failed: %v\n", err)
		} else if !did {
			fmt.Printf("Conversation already compact (~%d tokens; nothing to summarize).\n", before)
		} else {
			fmt.Printf("Compacted %d -> %d tokens\n", before, after)
		}
	case "/cost":
		u, c := se.Totals()
		used, win, pct := se.ContextUsage()
		fmt.Printf("Context: %d%% (%d/%d) | In=%d CacheRead=%d Out=%d | Actual=$%.4f Saved=$%.4f (%.1f%%)\n",
			pct, used, win, u.InputTokens, u.CacheReadInputTokens, u.OutputTokens, c.ActualCostUSD, c.TotalSavedUSD(), c.SavedPercent())
	case "/todo":
		items := se.TodoTool.Items()
		if len(items) == 0 {
			fmt.Println("(No active tasks in checklist)")
		} else {
			for _, it := range items {
				fmt.Printf("  [%s] %s\n", it.Status, it.Content)
			}
		}
	case "/mcp":
		srvs := se.MCP.Status()
		if len(srvs) == 0 {
			fmt.Println("(No MCP servers connected)")
		} else {
			for _, s := range srvs {
				fmt.Printf("  %s: %s\n", s.Name, strings.Join(s.ToolNames, ", "))
			}
		}
		if resources := se.MCP.ListResources(); len(resources) > 0 {
			fmt.Printf("Resources (%d):\n", len(resources))
			for i, resource := range resources {
				if i >= 20 {
					fmt.Printf("  ... +%d more\n", len(resources)-i)
					break
				}
				fmt.Printf("  %s\n", remoteResourceSummary(resource))
			}
		}
		if prompts := se.MCP.ListPrompts(); len(prompts) > 0 {
			fmt.Printf("Prompts (%d):\n", len(prompts))
			for i, prompt := range prompts {
				if i >= 20 {
					fmt.Printf("  ... +%d more\n", len(prompts)-i)
					break
				}
				fmt.Printf("  %s\n", remotePromptSummary(prompt))
			}
		}
	case "/share":
		savedPath, _, _, serr := share.ExportSessionHTML(se.Cfg, se.Store, se.SessionID(), "")
		if serr != nil {
			fmt.Printf("Share failed: %v\n", serr)
		} else {
			fmt.Printf("Exported replay HTML: %s\n", savedPath)
		}
	case "/memory":
		files := se.MemoryFiles()
		if len(files) == 0 {
			fmt.Println("(No memory files yet; prefix a prompt with # to save a note to ./AGENTS.md)")
		}
		for _, f := range files {
			fmt.Printf("  %s\n", f)
		}
	case "/bashes":
		shells := se.Shells.List()
		if len(shells) == 0 {
			fmt.Println("(No background shells)")
		}
		for _, s := range shells {
			fmt.Printf("  %s [%s] %s\n", s.ID, s.Status, s.Command)
		}
	case "/clear":
	default:
		fmt.Printf("Unknown command %q\n", cmd)
	}
	return false
}

func formatCompactTokens(toks int) string {
	if toks >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(toks)/1_000_000.0)
	}
	if toks >= 1_000 {
		return fmt.Sprintf("%dk", toks/1_000)
	}
	return fmt.Sprintf("%d", toks)
}

func slashCommandArgs(cmdLine string) string {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmdLine), fields[0]))
}

func isReviewCommand(s string) bool {
	fields := strings.Fields(s)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/review")
}

func gitCommandOutput(workDir string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + fmt.Sprintf("\n… (truncated %d runes)", len(runes)-max)
}

// buildReviewPrompt packages the working tree's HEAD delta into a focused
// review instruction. `git diff HEAD` covers staged and unstaged tracked-file
// changes; the short status is included so untracked files are still visible.
func buildReviewPrompt(workDir, focus string) string {
	status := gitCommandOutput(workDir, "status", "--short")
	stat := gitCommandOutput(workDir, "diff", "--no-color", "--stat", "HEAD", "--")
	diff := gitCommandOutput(workDir, "diff", "--no-color", "HEAD", "--")
	if diff == "" {
		staged := gitCommandOutput(workDir, "diff", "--no-color", "--cached")
		unstaged := gitCommandOutput(workDir, "diff", "--no-color")
		diff = strings.TrimSpace(strings.TrimSpace(staged + "\n" + unstaged))
		if stat == "" {
			stat = gitCommandOutput(workDir, "diff", "--no-color", "--stat")
		}
	}

	var b strings.Builder
	b.WriteString("Act as a rigorous senior code reviewer. Review the current uncommitted/HEAD git changes for correctness bugs, regressions, security issues, data loss risks, missing edge-case handling, and inadequate tests. Prioritize concrete findings with file/line references; do not modify files unless a fix is clearly necessary.")
	if strings.TrimSpace(focus) != "" {
		b.WriteString("\n\nAdditional review focus from the user:\n")
		b.WriteString(strings.TrimSpace(focus))
	}
	b.WriteString("\n\n## git status --short\n")
	if status == "" {
		b.WriteString("(clean or unavailable)\n")
	} else {
		b.WriteString(status + "\n")
	}
	if stat != "" {
		b.WriteString("\n## diff stat\n" + stat + "\n")
	}
	b.WriteString("\n## git diff HEAD\n")
	if diff == "" {
		b.WriteString("(no tracked-file diff available; inspect untracked files from the status if needed)\n")
	} else {
		b.WriteString(truncateRunes(diff, 24000) + "\n")
	}
	return b.String()
}

// isMemoryShortcut reports whether input uses the `# note` memory shortcut (but not a `##` heading).
func isMemoryShortcut(s string) bool {
	return strings.HasPrefix(s, "#") && !strings.HasPrefix(s, "##") && strings.TrimSpace(s[1:]) != ""
}

func isInitCommand(s string) bool {
	fields := strings.Fields(s)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/init")
}

func customSlashCommands(se *engine.SessionEngine) []projectctx.CustomCommand {
	if se == nil || se.Compat == nil {
		return nil
	}
	return se.Compat.Commands
}

func isBuiltinSlash(name string) bool {
	for _, sc := range BuiltinSlashCommands {
		if strings.EqualFold(sc.Name, name) {
			return true
		}
	}
	return false
}

func findSlashCmd(name string, custom []projectctx.CustomCommand) (SlashCommand, bool) {
	for _, sc := range BuiltinSlashCommands {
		if strings.EqualFold(sc.Name, name) {
			return sc, sc.HasArg
		}
	}
	for _, cc := range custom {
		slashName := "/" + cc.Name
		if strings.EqualFold(slashName, name) {
			hasArg := strings.Contains(cc.Template, "$ARGUMENTS")
			return SlashCommand{Name: slashName, Description: cc.Description, HasArg: hasArg}, hasArg
		}
	}
	return SlashCommand{Name: name}, false
}

func resolveCustomSlashPrompt(se *engine.SessionEngine, cmdLine string) (string, string, bool) {
	custom := customSlashCommands(se)
	if len(custom) == 0 {
		return "", "", false
	}
	trimmed := strings.TrimSpace(cmdLine)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	rest := trimmed[1:]
	rawName := rest
	rawArgs := ""
	if idx := strings.IndexAny(rest, " \t\n"); idx >= 0 {
		rawName = rest[:idx]
		rawArgs = strings.TrimSpace(rest[idx+1:])
	}
	if isBuiltinSlash("/" + rawName) {
		return "", "", false
	}
	for _, cc := range custom {
		if strings.EqualFold(cc.Name, rawName) {
			return "/" + cc.Name, cc.Expand(rawArgs), true
		}
	}
	return "", "", false
}

func clampIdx(idx, length int) int {
	if length <= 0 {
		return 0
	}
	if idx < 0 {
		return 0
	}
	if idx >= length {
		return length - 1
	}
	return idx
}

func removeFirstString(slice []string, target string) []string {
	for i, s := range slice {
		if s == target {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}
