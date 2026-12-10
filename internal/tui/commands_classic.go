package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
)

var classicSlashCommandNames = map[string]bool{
	"/btw":            true,
	"/copy":           true,
	"/rename":         true,
	"/fork":           true,
	"/theme":          true,
	"/terminal-setup": true,
}

// clipboardTextWriter writes plain text to the host clipboard and can be
// overridden in unit tests.
var clipboardTextWriter = writeSystemClipboardText

// ghOutputRunner executes `gh` subcommands for `/pr-comments` and can be
// stubbed in unit tests.
var ghOutputRunner = defaultGHCommandOutput

func isClassicSlashCommand(cmd string) bool {
	return classicSlashCommandNames[strings.ToLower(strings.TrimSpace(cmd))]
}

func isBtwCommand(cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/btw")
}

func isClassicWorkflowCommand(cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(fields[0]) {
	case "/commit", "/pr-comments", "/security-review":
		return true
	default:
		return false
	}
}

func resolveClassicWorkflowPrompt(workDir, cmdLine, expandedArgs string) (string, bool) {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return "", false
	}
	switch strings.ToLower(fields[0]) {
	case "/commit":
		return buildCommitPrompt(workDir, expandedArgs), true
	case "/pr-comments":
		return buildPRCommentsPrompt(workDir, expandedArgs), true
	case "/security-review":
		return buildSecurityReviewPrompt(workDir, expandedArgs), true
	default:
		return "", false
	}
}

func handleClassicSlashCommandTTY(
	se *engine.SessionEngine,
	cmdLine string,
	renderer *InlineRenderer,
	keyCh <-chan KeyEvent,
	resizeCh <-chan os.Signal,
	stdoutFD int,
) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 || !isClassicSlashCommand(fields[0]) {
		return false
	}
	cmd := strings.ToLower(fields[0])
	args := slashCommandArgs(cmdLine)

	switch cmd {
	case "/btw":
		handleBtwTTY(se, args, renderer, keyCh, resizeCh, stdoutFD)
		return true

	case "/copy":
		msg, isErr := copySlashMessage(se, args)
		col := ColGreen
		if isErr {
			col = ColRed
		}
		renderer.Commit("  " + ColSubtle + "⎿  " + col + msg + ColReset)
		return true

	case "/rename":
		cleanTitle, msg, isErr := renameSlashAction(se, args)
		if isErr {
			renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + msg + ColReset)
			return true
		}
		if renderer != nil && renderer.out != nil {
			_, _ = io.WriteString(renderer.out, "\x1b]0;pxs — "+cleanTitle+"\x07")
		}
		renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + msg + ColReset)
		return true

	case "/fork":
		msg, isErr := forkSlashAction(se, args)
		col := ColGreen
		if isErr {
			col = ColRed
		}
		renderer.Commit("  " + ColSubtle + "⎿  " + col + msg + ColReset)
		return true

	case "/theme":
		if strings.TrimSpace(args) == "" {
			if keyCh == nil {
				renderer.Commit("  " + ColSubtle + "⎿  " + ColCyan + themeStatusSummary() + ColReset)
				return true
			}
			title := fmt.Sprintf("Color Theme (current: %s)", CurrentTheme())
			if chosen, ok := runSelectorModalTTY(title, themePopupItems(), renderer, keyCh, resizeCh, stdoutFD); ok {
				msg, _ := applyAndPersistTheme(se, chosen)
				renderer.Commit("  " + ColSubtle + "⎿  " + ColGreen + msg + ColReset)
			}
			return true
		}
		msg, isErr := applyAndPersistTheme(se, args)
		col := ColGreen
		if isErr {
			col = ColRed
		}
		renderer.Commit("  " + ColSubtle + "⎿  " + col + msg + ColReset)
		return true

	case "/terminal-setup":
		lines := terminalSetupLines(detectTerminalProgram())
		styled := make([]string, 0, len(lines))
		for i, l := range lines {
			if i == 0 {
				styled = append(styled, "  "+ColSubtle+"⎿  "+ColCyan+ColBold+l+ColReset)
			} else {
				styled = append(styled, "     "+ColText+l+ColReset)
			}
		}
		renderer.Commit(styled...)
		return true
	}
	return false
}

func handleClassicSlashCommandNonTTY(se *engine.SessionEngine, cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 || !isClassicSlashCommand(fields[0]) {
		return false
	}
	cmd := strings.ToLower(fields[0])
	args := slashCommandArgs(cmdLine)

	switch cmd {
	case "/btw":
		question := strings.TrimSpace(args)
		if question == "" {
			fmt.Println("Usage: /btw <question>")
			return true
		}
		if se == nil {
			fmt.Println("btw error: session engine is not initialized")
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		answer, err := se.SideQuestion(ctx, question)
		if err != nil {
			fmt.Printf("btw error: %v\n", err)
			return true
		}
		for _, line := range formatBtwSideNoteLines(answer, 96) {
			fmt.Println(StripANSI(line))
		}
		return true

	case "/copy":
		msg, _ := copySlashMessage(se, args)
		fmt.Println(msg)
		return true

	case "/rename":
		_, msg, _ := renameSlashAction(se, args)
		fmt.Println(msg)
		return true

	case "/fork":
		msg, _ := forkSlashAction(se, args)
		fmt.Println(msg)
		return true

	case "/theme":
		if strings.TrimSpace(args) == "" {
			fmt.Println(themeStatusSummary())
			return true
		}
		msg, _ := applyAndPersistTheme(se, args)
		fmt.Println(msg)
		return true

	case "/terminal-setup":
		for _, line := range terminalSetupLines(detectTerminalProgram()) {
			fmt.Println(StripANSI(line))
		}
		return true
	}
	return false
}

type btwResult struct {
	answer string
	err    error
}

func handleBtwTTY(
	se *engine.SessionEngine,
	question string,
	renderer *InlineRenderer,
	keyCh <-chan KeyEvent,
	resizeCh <-chan os.Signal,
	stdoutFD int,
) {
	question = strings.TrimSpace(question)
	if question == "" {
		renderer.Commit("  " + ColSubtle + "⎿  " + ColAmber + "Usage: /btw <question>" + ColReset)
		return
	}
	if se == nil {
		renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "btw error: session engine is not initialized" + ColReset)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	doneCh := make(chan btwResult, 1)
	go func() {
		ans, err := se.SideQuestion(ctx, question)
		doneCh <- btwResult{answer: ans, err: err}
	}()

	spinIdx := 0
	renderWaiting := func() {
		if keyCh == nil {
			return
		}
		c, _ := renderer.Size()
		glyph := spinnerFrames[spinIdx%len(spinnerFrames)]
		firstLine := strings.TrimSpace(strings.SplitN(question, "\n", 2)[0])
		preview := TruncateANSI(firstLine, maxInt(c-30, 16), "…")
		line := "  " + ColCyan + glyph + " btw: " + ColInactive + preview + " · esc to cancel" + ColReset
		renderer.Render([]string{line}, 0, 0, false)
	}
	renderWaiting()

	tick := time.NewTicker(80 * time.Millisecond)
	defer tick.Stop()

	for {
		select {
		case res := <-doneCh:
			renderer.ClearLive()
			if res.err != nil {
				if errors.Is(res.err, context.Canceled) {
					renderer.Commit("  " + ColSubtle + "⎿  " + ColInactive + "btw: cancelled" + ColReset)
				} else {
					renderer.Commit("  " + ColSubtle + "⎿  " + ColRed + "btw error: " + res.err.Error() + ColReset)
				}
				return
			}
			cols, _ := renderer.Size()
			renderer.Commit(formatBtwSideNoteLines(res.answer, cols)...)
			return

		case _, ok := <-resizeCh:
			if !ok {
				resizeCh = nil
				continue
			}
			nc, nr := TermSize(stdoutFD)
			renderer.SetSize(nc, nr)
			renderWaiting()

		case kev, ok := <-keyCh:
			if !ok {
				keyCh = nil
				cancel()
				continue
			}
			if kev.Kind == KeyEscape || kev.Kind == KeyCtrlC {
				cancel()
			}

		case <-tick.C:
			spinIdx++
			renderWaiting()
		}
	}
}

func formatBtwSideNoteLines(answer string, cols int) []string {
	answer = strings.TrimSpace(strings.ReplaceAll(answer, "\r\n", "\n"))
	if answer == "" {
		answer = "(empty response)"
	}
	maxW := maxInt(cols-12, 24)
	var wrapped []string
	for _, rawLine := range strings.Split(answer, "\n") {
		if strings.TrimSpace(rawLine) == "" {
			wrapped = append(wrapped, "")
			continue
		}
		wrapped = append(wrapped, WrapANSI(rawLine, maxW)...)
	}
	if len(wrapped) == 0 {
		wrapped = []string{answer}
	}

	lines := make([]string, 0, len(wrapped))
	for i, wl := range wrapped {
		if i == 0 {
			lines = append(lines, "  "+ColCyan+"⎿  btw: "+ColReset+ColDim+ColCyan+wl+ColReset)
		} else {
			lines = append(lines, "     "+ColCyan+"│ "+ColReset+ColDim+ColCyan+wl+ColReset)
		}
	}
	return lines
}

// extractFencedCodeBlocks returns the contents of all fenced Markdown code blocks
// (``` or ~~~ with >= 3 fence characters) in order of appearance.
func extractFencedCodeBlocks(md string) []string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	md = strings.ReplaceAll(md, "\r", "\n")
	rawLines := strings.Split(md, "\n")

	var blocks []string
	var cur []string
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for _, line := range rawLines {
		trimmedLeft := strings.TrimLeft(line, " \t")
		if !inFence {
			if len(trimmedLeft) >= 3 && (trimmedLeft[0] == '`' || trimmedLeft[0] == '~') {
				ch := trimmedLeft[0]
				n := 0
				for n < len(trimmedLeft) && trimmedLeft[n] == ch {
					n++
				}
				// CommonMark: backtick fence info strings cannot contain backticks on the same line.
				if n >= 3 && (ch != '`' || !strings.ContainsRune(trimmedLeft[n:], '`')) {
					inFence = true
					fenceChar = ch
					fenceLen = n
					cur = nil
					continue
				}
			}
			continue
		}

		trimmed := strings.TrimSpace(trimmedLeft)
		if len(trimmed) >= fenceLen {
			allFence := true
			for i := 0; i < len(trimmed); i++ {
				if trimmed[i] != fenceChar {
					allFence = false
					break
				}
			}
			if allFence {
				blocks = append(blocks, strings.Join(cur, "\n"))
				inFence = false
				cur = nil
				continue
			}
		}
		cur = append(cur, line)
	}

	if inFence && len(cur) > 0 {
		blocks = append(blocks, strings.Join(cur, "\n"))
	}
	return blocks
}

func lastAssistantPlainText(se *engine.SessionEngine) (string, bool) {
	if se == nil {
		return "", false
	}
	msgs := se.RecentMessages(20)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != ir.RoleAssistant {
			continue
		}
		txt := strings.TrimSpace(msgs[i].PlainText())
		if txt != "" {
			return txt, true
		}
	}
	return "", false
}

func copySlashMessage(se *engine.SessionEngine, args string) (msg string, isErr bool) {
	arg := strings.TrimSpace(args)
	var mode string
	blockIdx := 0
	switch {
	case arg == "" || strings.EqualFold(arg, "all"):
		mode = "all"
	case strings.EqualFold(arg, "code"):
		mode = "last-code"
	default:
		n, err := strconv.Atoi(arg)
		if err != nil || n <= 0 {
			return "Usage: /copy [all|code|N]", true
		}
		mode = "nth-code"
		blockIdx = n
	}

	assistantText, ok := lastAssistantPlainText(se)
	if !ok {
		return "No assistant response available to copy", true
	}

	var target string
	var label string
	switch mode {
	case "all":
		target = assistantText
		label = "last assistant response"
	case "last-code":
		blocks := extractFencedCodeBlocks(assistantText)
		if len(blocks) == 0 {
			return "No fenced code blocks found in last assistant response", true
		}
		target = blocks[len(blocks)-1]
		label = fmt.Sprintf("code block #%d of %d", len(blocks), len(blocks))
	case "nth-code":
		blocks := extractFencedCodeBlocks(assistantText)
		if len(blocks) == 0 {
			return "No fenced code blocks found in last assistant response", true
		}
		if blockIdx > len(blocks) {
			return fmt.Sprintf("Code block #%d not found (last response has %d code block(s))", blockIdx, len(blocks)), true
		}
		target = blocks[blockIdx-1]
		label = fmt.Sprintf("code block #%d of %d", blockIdx, len(blocks))
	}

	if err := writeClipboardText(target); err != nil {
		return "Copy failed: " + err.Error(), true
	}
	chars := len([]rune(target))
	lines := 0
	if target != "" {
		lines = strings.Count(target, "\n") + 1
	}
	return fmt.Sprintf("Copied %s to clipboard (%d chars, %d lines)", label, chars, lines), false
}

func writeClipboardText(text string) error {
	return clipboardTextWriter(text)
}

func writeSystemClipboardText(text string) error {
	type candidate struct {
		name string
		args []string
	}
	var candidates []candidate
	switch runtime.GOOS {
	case "darwin":
		candidates = []candidate{{name: "pbcopy"}}
	case "linux":
		candidates = []candidate{
			{name: "wl-copy"},
			{name: "xclip", args: []string{"-selection", "clipboard"}},
			{name: "xsel", args: []string{"--clipboard", "--input"}},
		}
	case "windows":
		candidates = []candidate{
			{name: "clip.exe"},
			{name: "clip"},
			{name: "powershell", args: []string{"-NoProfile", "-Command", "$in = [Console]::In.ReadToEnd(); Set-Clipboard -Value $in"}},
		}
	default:
		return fmt.Errorf("clipboard copy is unsupported on %s", runtime.GOOS)
	}

	var lastErr error
	foundAny := false
	for _, c := range candidates {
		binPath, err := exec.LookPath(c.name)
		if err != nil {
			continue
		}
		foundAny = true
		cmd := exec.Command(binPath, c.args...)
		cmd.Stdin = strings.NewReader(text)
		if err := cmd.Run(); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if !foundAny {
		return errors.New("no system clipboard utility found on PATH")
	}
	return lastErr
}

func sanitizeTerminalTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func renameSlashAction(se *engine.SessionEngine, args string) (cleanTitle, msg string, isErr bool) {
	cleanTitle = sanitizeTerminalTitle(args)
	if cleanTitle == "" {
		return "", "Usage: /rename <title>", true
	}
	if se == nil {
		return "", "Rename failed: session engine is not initialized", true
	}
	if err := se.RenameSession(cleanTitle); err != nil {
		return "", "Rename failed: " + err.Error(), true
	}
	return cleanTitle, fmt.Sprintf("Renamed session -> %s", cleanTitle), false
}

func forkSlashAction(se *engine.SessionEngine, args string) (msg string, isErr bool) {
	if se == nil {
		return "Fork failed: session engine is not initialized", true
	}
	title := sanitizeTerminalTitle(args)
	meta, err := se.ForkCurrentSession(title)
	if err != nil {
		return "Fork failed: " + err.Error(), true
	}
	return fmt.Sprintf("Forked session -> %s (%s)", meta.ID, meta.Title), false
}

func themePopupItems() []PopupItem {
	return []PopupItem{
		{Label: "dark", Description: "Default high-contrast dark terminal palette", Value: "dark"},
		{Label: "light", Description: "High-contrast dark text & accents for light terminals", Value: "light"},
		{Label: "daltonized", Description: "Colorblind-safe Okabe-Ito blue/orange/cyan palette", Value: "daltonized"},
	}
}

func themeStatusSummary() string {
	return fmt.Sprintf("Current theme: %s (options: dark, light, daltonized)", CurrentTheme())
}

func applyAndPersistTheme(se *engine.SessionEngine, name string) (msg string, isErr bool) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if !ApplyTheme(norm) {
		return fmt.Sprintf("Unknown theme %q (available: dark, light, daltonized)", strings.TrimSpace(name)), true
	}
	active := CurrentTheme()
	if se != nil && se.Cfg != nil {
		se.Cfg.Theme = active
		_ = se.Cfg.Save()
	}
	return fmt.Sprintf("Theme switched to %s", active), false
}

func detectTerminalProgram() string {
	if tp := strings.TrimSpace(os.Getenv("TERM_PROGRAM")); tp != "" {
		return tp
	}
	switch {
	case os.Getenv("KITTY_WINDOW_ID") != "":
		return "kitty"
	case os.Getenv("WEZTERM_EXECUTABLE") != "":
		return "WezTerm"
	case os.Getenv("GHOSTTY_RESOURCES_DIR") != "":
		return "ghostty"
	case os.Getenv("ALACRITTY_WINDOW_ID") != "":
		return "Alacritty"
	default:
		return ""
	}
}

func vscodeKeybindingsPath() string {
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "Library", "Application Support", "Code", "User", "keybindings.json")
		}
		return "~/Library/Application Support/Code/User/keybindings.json"
	case "windows":
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "Code", "User", "keybindings.json")
		}
		return `%APPDATA%\Code\User\keybindings.json`
	default:
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".config", "Code", "User", "keybindings.json")
		}
		return "~/.config/Code/User/keybindings.json"
	}
}

func terminalSetupLines(termProgram string) []string {
	tp := strings.TrimSpace(termProgram)
	norm := strings.ToLower(tp)

	universal := "Built-in multi-line shortcuts (work immediately everywhere): \\+Enter, Alt+Enter, or Ctrl+J"

	switch norm {
	case "vscode":
		return []string{
			"Terminal Setup — VS Code Integrated Terminal",
			universal,
			"To bind Shift+Enter in VS Code, add this entry to " + shortenHomePath(vscodeKeybindingsPath()) + ":",
			`  {`,
			`    "key": "shift+enter",`,
			`    "command": "workbench.action.terminal.sendSequence",`,
			`    "args": { "text": "\u001b[13;2u" },`,
			`    "when": "terminalFocus"`,
			`  }`,
		}

	case "apple_terminal":
		return []string{
			"Terminal Setup — macOS Terminal.app",
			universal,
			"Terminal.app does not forward raw Shift+Enter; enable Option+Enter by checking:",
			"  Settings -> Profiles -> Keyboard -> \"Use Option as Meta Key\" (sends ESC+CR)",
		}

	case "iterm.app":
		return []string{
			"Terminal Setup — iTerm2",
			universal,
			"To bind Shift+Enter in iTerm2:",
			"  Settings -> Profiles -> Keys -> Key Mappings -> + (Add)",
			"  Shortcut: Shift+Return · Action: Send Escape Sequence · Esc+: [13;2u",
		}

	case "ghostty":
		return []string{
			"Terminal Setup — Ghostty",
			universal,
			"Ghostty supports Kitty CSI-u Shift+Enter natively. If customized, add to ~/.config/ghostty/config:",
			`  keybind = shift+enter=text:\x1b[13;2u`,
		}

	case "wezterm":
		return []string{
			"Terminal Setup — WezTerm",
			universal,
			"Add this keybinding to ~/.wezterm.lua inside config.keys:",
			`  { key = "Enter", mods = "SHIFT", action = wezterm.action.SendString("\x1b[13;2u") },`,
		}

	case "kitty":
		return []string{
			"Terminal Setup — kitty",
			universal,
			"kitty supports CSI-u Shift+Enter natively. If customized, add to ~/.config/kitty/kitty.conf:",
			`  map shift+enter send_text all \x1b[13;2u`,
		}

	case "alacritty":
		return []string{
			"Terminal Setup — Alacritty",
			universal,
			"Add this binding to ~/.config/alacritty/alacritty.toml:",
			`  [[keyboard.bindings]]`,
			`  key = "Return"`,
			`  mods = "Shift"`,
			`  chars = "\u001b[13;2u"`,
		}

	default:
		detected := tp
		if detected == "" {
			detected = "generic terminal"
		}
		return []string{
			fmt.Sprintf("Terminal Setup — %s", detected),
			universal,
			`To bind Shift+Enter in your terminal emulator, map Shift+Return to send CSI-u "\x1b[13;2u" (or Alt+Enter "\x1b\r").`,
		}
	}
}

func defaultGHCommandOutput(workDir string, args ...string) string {
	if _, err := exec.LookPath("gh"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func buildCommitPrompt(workDir, hint string) string {
	branch := gitCommandOutput(workDir, "branch", "--show-current")
	if branch == "" {
		branch = detectGitBranch(workDir)
	}
	status := gitCommandOutput(workDir, "status", "--short")
	staged := gitCommandOutput(workDir, "diff", "--no-color", "--staged")
	unstaged := gitCommandOutput(workDir, "diff", "--no-color")
	recentLog := gitCommandOutput(workDir, "log", "-n", "5", "--oneline")

	var b strings.Builder
	b.WriteString("Inspect the pending git changes below and create a well-crafted git commit.\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Review staged, unstaged, and untracked files carefully; stage only logical, intended changes (never commit secrets, .env files, credentials, or stray artifacts).\n")
	b.WriteString("- Write a concise, clear commit message matching the repository's existing commit history style and explaining the purpose of the change.\n")
	b.WriteString("- Never pass `--no-verify`, never bypass git hooks, and never force-push.\n")
	if strings.TrimSpace(hint) != "" {
		b.WriteString("\nUser commit hint / instructions:\n")
		b.WriteString(strings.TrimSpace(hint) + "\n")
	}

	b.WriteString("\n## Current branch\n")
	if branch == "" {
		b.WriteString("(detached or unavailable)\n")
	} else {
		b.WriteString(branch + "\n")
	}

	b.WriteString("\n## git status --short\n")
	if status == "" {
		b.WriteString("(working tree clean or unavailable)\n")
	} else {
		b.WriteString(status + "\n")
	}

	b.WriteString("\n## Recent commits (git log -n 5 --oneline)\n")
	if recentLog == "" {
		b.WriteString("(no recent commits)\n")
	} else {
		b.WriteString(recentLog + "\n")
	}

	b.WriteString("\n## Staged diff (git diff --staged)\n")
	if staged == "" {
		b.WriteString("(nothing staged yet)\n")
	} else {
		b.WriteString(truncateRunes(staged, 14000) + "\n")
	}

	b.WriteString("\n## Unstaged diff (git diff)\n")
	if unstaged == "" {
		b.WriteString("(no unstaged tracked diff)\n")
	} else {
		b.WriteString(truncateRunes(unstaged, 14000) + "\n")
	}
	return b.String()
}

func buildPRCommentsPrompt(workDir, prArg string) string {
	branch := gitCommandOutput(workDir, "branch", "--show-current")
	if branch == "" {
		branch = detectGitBranch(workDir)
	}
	status := gitCommandOutput(workDir, "status", "--short")

	target := strings.TrimSpace(prArg)
	var viewArgs []string
	if target != "" {
		viewArgs = []string{"pr", "view", target, "--comments"}
	} else {
		viewArgs = []string{"pr", "view", "--comments"}
	}
	prComments := ghOutputRunner(workDir, viewArgs...)

	var b strings.Builder
	b.WriteString("Fetch and address open GitHub Pull Request review comments for this repository.\n")
	b.WriteString("Workflow:\n")
	if target != "" {
		fmt.Fprintf(&b, "1. Inspect PR %q using `gh pr view %s --comments` and fetch inline code review threads via `gh api` (e.g. `gh pr view %s --json number,title,url,headRefName,baseRefName,reviews,comments` and `gh api repos/{owner}/{repo}/pulls/<number>/comments`).\n", target, target, target)
	} else {
		b.WriteString("1. Inspect the current branch's PR using `gh pr view --comments` and fetch inline code review threads via `gh api` (e.g. `gh pr view --json number,title,url,headRefName,baseRefName,reviews,comments` and `gh api repos/{owner}/{repo}/pulls/<number>/comments`).\n")
	}
	b.WriteString("2. Summarize each unresolved/actionable review comment with its file and line context.\n")
	b.WriteString("3. Implement clean fixes for actionable feedback, verify with targeted tests, and report what was addressed.\n")

	b.WriteString("\n## Current branch\n")
	if branch == "" {
		b.WriteString("(detached or unavailable)\n")
	} else {
		b.WriteString(branch + "\n")
	}

	b.WriteString("\n## git status --short\n")
	if status == "" {
		b.WriteString("(clean or unavailable)\n")
	} else {
		b.WriteString(status + "\n")
	}

	if prComments != "" {
		b.WriteString("\n## gh pr view --comments\n")
		b.WriteString(truncateRunes(prComments, 18000) + "\n")
	}
	return b.String()
}

func buildSecurityReviewPrompt(workDir, scope string) string {
	status := gitCommandOutput(workDir, "status", "--short")
	diff := gitCommandOutput(workDir, "diff", "--no-color", "HEAD", "--")
	if diff == "" {
		staged := gitCommandOutput(workDir, "diff", "--no-color", "--cached")
		unstaged := gitCommandOutput(workDir, "diff", "--no-color")
		diff = strings.TrimSpace(staged + "\n" + unstaged)
	}

	var b strings.Builder
	b.WriteString("Perform a rigorous application security audit of the pending git changes.\n")
	b.WriteString("Audit checklist:\n")
	b.WriteString("- Injection flaws (command/shell injection, SQL injection, template injection, argument injection)\n")
	b.WriteString("- Server-Side Request Forgery (SSRF) and unvalidated outbound requests\n")
	b.WriteString("- Path traversal, symlink escapes, and unauthorized file read/write\n")
	b.WriteString("- Authentication/authorization bypass and broken access controls\n")
	b.WriteString("- Hardcoded secrets, tokens, API keys, or sensitive data exposure in logs\n")
	b.WriteString("- Race conditions, TOCTOU vulnerabilities, and resource exhaustion\n")
	b.WriteString("- Unsafe deserialization, integer overflow, and weak cryptography\n\n")
	b.WriteString("Reporting rules: Report ONLY high-confidence, concrete vulnerabilities backed by code evidence. For each finding, provide severity, exact `file:line`, exploitability scenario, and minimal remediation. Do not pad the report with speculative or purely stylistic nitpicks.\n")

	if strings.TrimSpace(scope) != "" {
		b.WriteString("\nAdditional audit scope / focus:\n")
		b.WriteString(strings.TrimSpace(scope) + "\n")
	}

	b.WriteString("\n## git status --short\n")
	if status == "" {
		b.WriteString("(clean or unavailable)\n")
	} else {
		b.WriteString(status + "\n")
	}

	b.WriteString("\n## git diff HEAD\n")
	if diff == "" {
		b.WriteString("(no tracked-file diff available; inspect untracked files from status if present)\n")
	} else {
		b.WriteString(truncateRunes(diff, 24000) + "\n")
	}
	return b.String()
}
