package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/proxystacksLab/pxs/internal/pkg/glob"
)

type editorSnapshot struct {
	lines [][]rune
	row   int
	col   int
}

// Editor implements a multi-line Unicode-aware prompt composer with history and completion queries.
type Editor struct {
	lines   [][]rune
	row     int
	col     int
	history []string
	histIdx int
	draft   string

	vimEnabled        bool
	vimNormal         bool
	pendingOp         rune
	undoStack         []editorSnapshot
	vimInsertSnapshot bool

	pastedChunks map[string]string
	pasteOrder   []string
	nextPasteID  int
}

func NewEditor(history []string) *Editor {
	cp := append([]string(nil), history...)
	return &Editor{
		lines:   [][]rune{nil},
		history: cp,
		histIdx: len(cp),
	}
}

func (e *Editor) Lines() [][]rune {
	return e.lines
}

func (e *Editor) Cursor() (int, int) {
	return e.row, e.col
}

func (e *Editor) Text() string {
	parts := make([]string, len(e.lines))
	for i, ln := range e.lines {
		parts[i] = string(ln)
	}
	return strings.Join(parts, "\n")
}

// History returns a defensive copy of the prompt history, oldest first.
func (e *Editor) History() []string {
	return append([]string(nil), e.history...)
}

func (e *Editor) IsEmpty() bool {
	return len(e.lines) == 1 && len(e.lines[0]) == 0
}

func (e *Editor) IsBashMode() bool {
	return strings.HasPrefix(strings.TrimLeft(e.Text(), " \t"), "!")
}

func (e *Editor) Clear() {
	e.lines = [][]rune{nil}
	e.row = 0
	e.col = 0
	e.histIdx = len(e.history)
	e.draft = ""
	e.vimNormal = false
	e.pendingOp = 0
	e.vimInsertSnapshot = false
	e.pastedChunks = nil
	e.pasteOrder = nil
	e.nextPasteID = 0
}

func (e *Editor) SetText(s string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	raw := strings.Split(s, "\n")
	e.lines = make([][]rune, len(raw))
	for i, l := range raw {
		e.lines[i] = []rune(l)
	}
	e.row = len(e.lines) - 1
	e.col = len(e.lines[e.row])
}

func cloneEditorLines(lines [][]rune) [][]rune {
	cp := make([][]rune, len(lines))
	for i, ln := range lines {
		cp[i] = append([]rune(nil), ln...)
	}
	return cp
}

func (e *Editor) pushUndo() {
	const maxUndoSnapshots = 64
	snap := editorSnapshot{lines: cloneEditorLines(e.lines), row: e.row, col: e.col}
	if len(e.undoStack) >= maxUndoSnapshots {
		e.undoStack = e.undoStack[1:]
	}
	e.undoStack = append(e.undoStack, snap)
}

func (e *Editor) popUndo() bool {
	if len(e.undoStack) == 0 {
		return false
	}
	snap := e.undoStack[len(e.undoStack)-1]
	e.undoStack = e.undoStack[:len(e.undoStack)-1]
	e.lines = cloneEditorLines(snap.lines)
	if len(e.lines) == 0 {
		e.lines = [][]rune{nil}
	}
	e.row = snap.row
	if e.row < 0 {
		e.row = 0
	}
	if e.row >= len(e.lines) {
		e.row = len(e.lines) - 1
	}
	e.col = snap.col
	if e.col < 0 {
		e.col = 0
	}
	if e.col > len(e.lines[e.row]) {
		e.col = len(e.lines[e.row])
	}
	e.pendingOp = 0
	e.vimInsertSnapshot = false
	return true
}

func (e *Editor) VimEnabled() bool {
	return e.vimEnabled
}

func (e *Editor) SetVimEnabled(enabled bool) {
	e.vimEnabled = enabled
	e.vimNormal = false
	e.pendingOp = 0
	e.vimInsertSnapshot = false
}

func (e *Editor) IsVimNormal() bool {
	return e.vimEnabled && e.vimNormal
}

func (e *Editor) VimStatusBadge() string {
	if !e.vimEnabled {
		return ""
	}
	if e.vimNormal {
		return "NORMAL"
	}
	return "INSERT"
}

func vimMutatingKey(kev KeyEvent) bool {
	switch kev.Kind {
	case KeyRune, KeyPaste, KeyNewline, KeyEnter, KeyBackspace, KeyDelete, KeyCtrlD, KeyCtrlU, KeyCtrlK, KeyCtrlW, KeyCtrlV:
		return true
	default:
		return false
	}
}

func (e *Editor) enterVimInsertMode(pushUndo bool) {
	if pushUndo {
		e.pushUndo()
	}
	e.vimNormal = false
	e.pendingOp = 0
	e.vimInsertSnapshot = true
}

func (e *Editor) firstNonSpaceCol() int {
	ln := e.lines[e.row]
	for i, r := range ln {
		if !unicode.IsSpace(r) {
			return i
		}
	}
	return len(ln)
}

func (e *Editor) moveWordEnd() {
	for {
		ln := e.lines[e.row]
		if len(ln) == 0 {
			if e.row < len(e.lines)-1 {
				e.row++
				e.col = 0
				continue
			}
			e.col = 0
			return
		}
		if e.col >= len(ln) {
			if e.row < len(e.lines)-1 {
				e.row++
				e.col = 0
				continue
			}
			e.col = len(ln) - 1
			return
		}

		i := e.col
		if !unicode.IsSpace(ln[i]) {
			end := i
			for end+1 < len(ln) && !unicode.IsSpace(ln[end+1]) {
				end++
			}
			if end > i {
				e.col = end
				return
			}
		}

		next := i + 1
		for next < len(ln) && unicode.IsSpace(ln[next]) {
			next++
		}
		if next >= len(ln) {
			if e.row < len(e.lines)-1 {
				e.row++
				e.col = 0
				continue
			}
			e.col = len(ln) - 1
			return
		}
		for next+1 < len(ln) && !unicode.IsSpace(ln[next+1]) {
			next++
		}
		e.col = next
		return
	}
}

func (e *Editor) deleteWordForward() {
	ln := e.lines[e.row]
	if e.col >= len(ln) {
		return
	}
	end := e.col
	if unicode.IsSpace(ln[end]) {
		for end < len(ln) && unicode.IsSpace(ln[end]) {
			end++
		}
	} else {
		for end < len(ln) && !unicode.IsSpace(ln[end]) {
			end++
		}
		for end < len(ln) && unicode.IsSpace(ln[end]) {
			end++
		}
	}
	if end == e.col {
		return
	}
	e.lines[e.row] = append(ln[:e.col], ln[end:]...)
}

func (e *Editor) changeWordForward() {
	ln := e.lines[e.row]
	if e.col >= len(ln) {
		return
	}
	end := e.col
	if unicode.IsSpace(ln[end]) {
		for end < len(ln) && unicode.IsSpace(ln[end]) {
			end++
		}
	} else {
		for end < len(ln) && !unicode.IsSpace(ln[end]) {
			end++
		}
	}
	if end == e.col {
		return
	}
	e.lines[e.row] = append(ln[:e.col], ln[end:]...)
}

func (e *Editor) deleteCurrentLine() {
	if len(e.lines) == 1 {
		e.lines[0] = nil
		e.row = 0
		e.col = 0
		return
	}
	e.lines = append(e.lines[:e.row], e.lines[e.row+1:]...)
	if e.row >= len(e.lines) {
		e.row = len(e.lines) - 1
	}
	e.col = e.firstNonSpaceCol()
}

func (e *Editor) clearCurrentLine() {
	e.lines[e.row] = nil
	e.col = 0
}

func (e *Editor) clampCursor() {
	if len(e.lines) == 0 {
		e.lines = [][]rune{nil}
	}
	if e.row < 0 {
		e.row = 0
	}
	if e.row >= len(e.lines) {
		e.row = len(e.lines) - 1
	}
	if e.col < 0 {
		e.col = 0
	}
	if e.col > len(e.lines[e.row]) {
		e.col = len(e.lines[e.row])
	}
}

func (e *Editor) handleVimPending(r rune) {
	op := e.pendingOp
	e.pendingOp = 0
	switch op {
	case 'd':
		switch r {
		case 'd':
			e.pushUndo()
			e.deleteCurrentLine()
		case 'w':
			e.pushUndo()
			e.deleteWordForward()
		}
	case 'c':
		switch r {
		case 'c':
			e.pushUndo()
			e.clearCurrentLine()
			e.enterVimInsertMode(false)
		case 'w':
			e.pushUndo()
			e.changeWordForward()
			e.enterVimInsertMode(false)
		}
	case 'g':
		if r == 'g' {
			e.row = 0
			e.col = 0
		}
	}
	e.clampCursor()
}

func (e *Editor) HandleVimKey(kev KeyEvent) (handled bool, submit bool) {
	if !e.vimEnabled {
		return false, false
	}

	if !e.vimNormal {
		if kev.Kind == KeyEscape {
			e.vimNormal = true
			e.pendingOp = 0
			e.vimInsertSnapshot = false
			if e.col > 0 {
				e.col--
			}
			e.clampCursor()
			return true, false
		}
		if vimMutatingKey(kev) && !e.vimInsertSnapshot {
			e.pushUndo()
			e.vimInsertSnapshot = true
		}
		return false, false
	}

	switch kev.Kind {
	case KeyEnter:
		return true, true
	case KeyEscape:
		e.pendingOp = 0
		return true, false
	case KeyRune:
		r := kev.Rune
		if e.pendingOp != 0 {
			e.handleVimPending(r)
			return true, false
		}

		switch r {
		case 'h':
			e.MoveLeft()
		case 'l':
			e.MoveRight()
		case 'j':
			e.MoveDown()
		case 'k':
			e.MoveUp()
		case 'w':
			e.MoveWordRight()
		case 'b':
			e.MoveWordLeft()
		case 'e':
			e.moveWordEnd()
		case '0':
			e.MoveHome()
		case '^':
			e.col = e.firstNonSpaceCol()
		case '$':
			e.MoveEnd()
		case 'G':
			e.row = len(e.lines) - 1
			e.MoveEnd()
		case 'g':
			e.pendingOp = 'g'
		case 'i':
			e.enterVimInsertMode(true)
		case 'a':
			e.pushUndo()
			if e.col < len(e.lines[e.row]) {
				e.col++
			}
			e.enterVimInsertMode(false)
		case 'I':
			e.pushUndo()
			e.col = e.firstNonSpaceCol()
			e.enterVimInsertMode(false)
		case 'A':
			e.pushUndo()
			e.MoveEnd()
			e.enterVimInsertMode(false)
		case 'o':
			e.pushUndo()
			e.MoveEnd()
			e.InsertNewline()
			e.enterVimInsertMode(false)
		case 'O':
			e.pushUndo()
			e.MoveHome()
			e.InsertNewline()
			e.row--
			e.col = 0
			e.enterVimInsertMode(false)
		case 's':
			e.pushUndo()
			e.Delete()
			e.enterVimInsertMode(false)
		case 'S':
			e.pushUndo()
			e.clearCurrentLine()
			e.enterVimInsertMode(false)
		case 'C':
			e.pushUndo()
			e.KillToEnd()
			e.enterVimInsertMode(false)
		case 'x':
			e.pushUndo()
			e.Delete()
		case 'X':
			e.pushUndo()
			e.Backspace()
		case 'D':
			e.pushUndo()
			e.KillToEnd()
		case 'd':
			e.pendingOp = 'd'
		case 'c':
			e.pendingOp = 'c'
		case 'u':
			e.popUndo()
		}
		e.clampCursor()
		return true, false
	default:
		return false, false
	}
}

func (e *Editor) AddHistory(entry string) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return
	}
	if len(e.history) == 0 || e.history[len(e.history)-1] != entry {
		e.history = append(e.history, entry)
	}
	e.histIdx = len(e.history)
	e.draft = ""
}

func (e *Editor) InsertRune(r rune) {
	ln := e.lines[e.row]
	next := make([]rune, len(ln)+1)
	copy(next, ln[:e.col])
	next[e.col] = r
	copy(next[e.col+1:], ln[e.col:])
	e.lines[e.row] = next
	e.col++
}

func (e *Editor) InsertNewline() {
	ln := e.lines[e.row]
	before := append([]rune(nil), ln[:e.col]...)
	after := append([]rune(nil), ln[e.col:]...)

	e.lines[e.row] = before
	newLines := make([][]rune, len(e.lines)+1)
	copy(newLines, e.lines[:e.row+1])
	newLines[e.row+1] = after
	copy(newLines[e.row+2:], e.lines[e.row+1:])
	e.lines = newLines
	e.row++
	e.col = 0
}

func (e *Editor) InsertText(text string) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	for _, r := range text {
		if r == '\n' {
			e.InsertNewline()
		} else if r == '\t' {
			for i := 0; i < 2; i++ {
				e.InsertRune(' ')
			}
		} else if !unicode.IsControl(r) {
			e.InsertRune(r)
		}
	}
}

// PasteText inserts s into the composer, collapsing multi-line pastes (>= 4 lines,
// or >= 2 lines with >= 200 runes) into an inline "[Pasted text #N +M lines]" chip.
func (e *Editor) PasteText(s string) {
	if s == "" {
		return
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lineCount := strings.Count(s, "\n") + 1
	if lineCount >= 4 || (lineCount >= 2 && len([]rune(s)) >= 200) {
		e.nextPasteID++
		chip := fmt.Sprintf("[Pasted text #%d +%d lines]", e.nextPasteID, lineCount)
		if e.pastedChunks == nil {
			e.pastedChunks = make(map[string]string)
		}
		e.pastedChunks[chip] = s
		e.pasteOrder = append(e.pasteOrder, chip)
		e.InsertText(chip)
		return
	}
	e.InsertText(s)
}

// ExpandedText expands any inline "[Pasted text #N +M lines]" chips in Text()
// back to their full pasted payloads.
func (e *Editor) ExpandedText() string {
	txt := e.Text()
	if len(e.pastedChunks) == 0 {
		return txt
	}
	pairs := make([]string, 0, len(e.pastedChunks)*2)
	seen := make(map[string]bool, len(e.pastedChunks))
	for _, chip := range e.pasteOrder {
		if orig, ok := e.pastedChunks[chip]; ok && !seen[chip] {
			pairs = append(pairs, chip, orig)
			seen[chip] = true
		}
	}
	for chip, orig := range e.pastedChunks {
		if !seen[chip] {
			pairs = append(pairs, chip, orig)
		}
	}
	if len(pairs) == 0 {
		return txt
	}
	return strings.NewReplacer(pairs...).Replace(txt)
}

// TrailingBackslashNewline implements the `\` + Enter line continuation.
func (e *Editor) TrailingBackslashNewline() bool {
	ln := e.lines[e.row]
	if e.col == 0 || e.col != len(ln) {
		return false
	}
	slashes := 0
	for i := len(ln) - 1; i >= 0 && ln[i] == '\\'; i-- {
		slashes++
	}
	if slashes%2 == 1 {
		e.lines[e.row] = ln[:len(ln)-1]
		e.col--
		e.InsertNewline()
		return true
	}
	return false
}

func (e *Editor) Backspace() {
	if e.col > 0 {
		ln := e.lines[e.row]
		e.lines[e.row] = append(ln[:e.col-1], ln[e.col:]...)
		e.col--
		return
	}
	if e.row > 0 {
		prevLen := len(e.lines[e.row-1])
		e.lines[e.row-1] = append(e.lines[e.row-1], e.lines[e.row]...)
		e.lines = append(e.lines[:e.row], e.lines[e.row+1:]...)
		e.row--
		e.col = prevLen
	}
}

func (e *Editor) Delete() {
	ln := e.lines[e.row]
	if e.col < len(ln) {
		e.lines[e.row] = append(ln[:e.col], ln[e.col+1:]...)
		return
	}
	if e.row < len(e.lines)-1 {
		e.lines[e.row] = append(ln, e.lines[e.row+1]...)
		e.lines = append(e.lines[:e.row+1], e.lines[e.row+2:]...)
	}
}

func (e *Editor) KillToStart() {
	if e.col > 0 {
		e.lines[e.row] = append([]rune(nil), e.lines[e.row][e.col:]...)
		e.col = 0
	}
}

func (e *Editor) KillToEnd() {
	e.lines[e.row] = append([]rune(nil), e.lines[e.row][:e.col]...)
}

func (e *Editor) DeleteWord() {
	if e.col == 0 {
		e.Backspace()
		return
	}
	ln := e.lines[e.row]
	i := e.col
	for i > 0 && unicode.IsSpace(ln[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(ln[i-1]) {
		i--
	}
	e.lines[e.row] = append(ln[:i], ln[e.col:]...)
	e.col = i
}

func (e *Editor) MoveLeft() {
	if e.col > 0 {
		e.col--
		return
	}
	if e.row > 0 {
		e.row--
		e.col = len(e.lines[e.row])
	}
}

func (e *Editor) MoveRight() {
	if e.col < len(e.lines[e.row]) {
		e.col++
		return
	}
	if e.row < len(e.lines)-1 {
		e.row++
		e.col = 0
	}
}

func (e *Editor) MoveHome() {
	e.col = 0
}

func (e *Editor) MoveEnd() {
	e.col = len(e.lines[e.row])
}

func (e *Editor) MoveWordLeft() {
	if e.col == 0 {
		e.MoveLeft()
		return
	}
	ln := e.lines[e.row]
	i := e.col
	for i > 0 && unicode.IsSpace(ln[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(ln[i-1]) {
		i--
	}
	e.col = i
}

func (e *Editor) MoveWordRight() {
	ln := e.lines[e.row]
	if e.col >= len(ln) {
		e.MoveRight()
		return
	}
	i := e.col
	for i < len(ln) && !unicode.IsSpace(ln[i]) {
		i++
	}
	for i < len(ln) && unicode.IsSpace(ln[i]) {
		i++
	}
	e.col = i
}

// MoveUp moves cursor to the line above, or steps backward in prompt history at row 0.
func (e *Editor) MoveUp() {
	if e.row > 0 {
		e.row--
		if e.col > len(e.lines[e.row]) {
			e.col = len(e.lines[e.row])
		}
		return
	}
	if len(e.history) == 0 || e.histIdx <= 0 {
		return
	}
	if e.histIdx == len(e.history) {
		e.draft = e.Text()
	}
	e.histIdx--
	e.SetText(e.history[e.histIdx])
}

// MoveDown moves cursor to the line below, or steps forward in prompt history at bottom row.
func (e *Editor) MoveDown() {
	if e.row < len(e.lines)-1 {
		e.row++
		if e.col > len(e.lines[e.row]) {
			e.col = len(e.lines[e.row])
		}
		return
	}
	if e.histIdx >= len(e.history) {
		return
	}
	e.histIdx++
	if e.histIdx == len(e.history) {
		e.SetText(e.draft)
		return
	}
	e.SetText(e.history[e.histIdx])
}

// SlashQuery returns the active slash-command prefix when the prompt begins with `/cmd`.
func (e *Editor) SlashQuery() (string, bool) {
	if len(e.lines) != 1 || e.row != 0 {
		return "", false
	}
	line := string(e.lines[0])
	if !strings.HasPrefix(line, "/") || strings.ContainsAny(line, " \t") {
		return "", false
	}
	return line[1:], true
}

// AtMentionQuery extracts an active `@path` token immediately preceding the cursor.
func (e *Editor) AtMentionQuery() (query string, startCol int, ok bool) {
	ln := e.lines[e.row]
	if e.col == 0 || e.col > len(ln) {
		return "", 0, false
	}
	for i := e.col - 1; i >= 0; i-- {
		r := ln[i]
		if unicode.IsSpace(r) {
			return "", 0, false
		}
		if r == '@' {
			if i == 0 || unicode.IsSpace(ln[i-1]) {
				return string(ln[i+1 : e.col]), i, true
			}
			return "", 0, false
		}
	}
	return "", 0, false
}

// ReplaceAtMention substitutes `@query` ending at cursor with `@selectedPath `.
func (e *Editor) ReplaceAtMention(startCol int, selectedPath string) {
	ln := e.lines[e.row]
	if startCol < 0 || startCol > e.col || e.col > len(ln) {
		return
	}
	rep := []rune("@" + selectedPath + " ")
	next := make([]rune, 0, len(ln)-(e.col-startCol)+len(rep))
	next = append(next, ln[:startCol]...)
	next = append(next, rep...)
	next = append(next, ln[e.col:]...)
	e.lines[e.row] = next
	e.col = startCol + len(rep)
}

// FileIndex caches workspace relative file paths for instant `@file` autocomplete.
type FileIndex struct {
	mu       sync.Mutex
	workDir  string
	files    []string
	loadedAt time.Time
	loading  bool
}

func NewFileIndex(workDir string) *FileIndex {
	return &FileIndex{workDir: workDir}
}

func (fi *FileIndex) EnsureLoadedAsync(onReady func()) {
	fi.mu.Lock()
	if fi.loading || (len(fi.files) > 0 && time.Since(fi.loadedAt) < 10*time.Second) {
		fi.mu.Unlock()
		return
	}
	fi.loading = true
	dir := fi.workDir
	fi.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		entries, err := glob.FindFiles(ctx, dir, "**/*", 1500)
		fi.mu.Lock()
		fi.loading = false
		if err == nil {
			list := make([]string, len(entries))
			for i, ent := range entries {
				list[i] = ent.RelPath
			}
			fi.files = list
			fi.loadedAt = time.Now()
		}
		fi.mu.Unlock()
		if onReady != nil {
			onReady()
		}
	}()
}

func (fi *FileIndex) Match(query string, limit int) []string {
	if limit <= 0 {
		limit = 6
	}
	fi.mu.Lock()
	files := append([]string(nil), fi.files...)
	fi.mu.Unlock()

	if len(files) == 0 {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		if len(files) > limit {
			return files[:limit]
		}
		return files
	}

	type scored struct {
		path  string
		score int
	}
	var hits []scored
	for _, f := range files {
		lf := strings.ToLower(f)
		if idx := strings.Index(lf, q); idx >= 0 {
			s := 100 - idx
			if strings.HasSuffix(lf, "/"+q) || lf == q {
				s += 50
			}
			hits = append(hits, scored{path: f, score: s})
		} else if fuzzySubseq(q, lf) {
			hits = append(hits, scored{path: f, score: 20})
		}
	}
	// Simple insertion sort by descending score (list is small)
	for i := 1; i < len(hits); i++ {
		for j := i; j > 0 && hits[j].score > hits[j-1].score; j-- {
			hits[j], hits[j-1] = hits[j-1], hits[j]
		}
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.path
	}
	return out
}

func fuzzySubseq(needle, haystack string) bool {
	ni := 0
	for hi := 0; hi < len(haystack) && ni < len(needle); hi++ {
		if haystack[hi] == needle[ni] {
			ni++
		}
	}
	return ni == len(needle)
}
