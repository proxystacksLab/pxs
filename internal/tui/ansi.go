package tui

import (
	"os"
	"strings"
	"unicode/utf8"
)

const (
	ColReset     = "\x1b[0m"
	ColBold      = "\x1b[1m"
	ColDim       = "\x1b[2m"
	ColItalic    = "\x1b[3m"
	ColUnderline = "\x1b[4m"
)

// Adaptive theme palette (TrueColor RGB with 256-color fallback).
var (
	currentTheme = "dark"

	ColCoral        string
	ColCoralShimmer string
	ColMascotBg     string

	ColPromptBorder string
	ColBashBorder   string
	ColBorder       string

	ColText       string
	ColBright     string
	ColInactive   string
	ColMuted      string
	ColSubtle     string
	ColSuggestion string
	ColPermission string
	ColAutoAccept string
	ColPlanMode   string

	ColCyan   string
	ColBlue   string
	ColGreen  string
	ColRed    string
	ColPurple string
	ColAmber  string

	ColUserMsgBg string
	ColBgCode    string
	ColBgSel     string
	ColBgAdd     string
	ColBgDel     string
)

func init() {
	ApplyTheme("dark")
	if envTheme := strings.TrimSpace(os.Getenv("PXS_THEME")); envTheme != "" {
		ApplyTheme(envTheme)
	}
}

func detectTrueColor() bool {
	ct := strings.ToLower(os.Getenv("COLORTERM"))
	return (strings.Contains(ct, "truecolor") || strings.Contains(ct, "24bit")) &&
		os.Getenv("TERM_PROGRAM") != "Apple_Terminal"
}

// CurrentTheme returns the active TUI color theme ("dark", "light", or "daltonized").
func CurrentTheme() string {
	return currentTheme
}

// ApplyTheme switches the active ANSI palette to "dark", "light", or "daltonized".
// Returns false without modifying colors if name is unknown.
func ApplyTheme(name string) bool {
	norm := strings.ToLower(strings.TrimSpace(name))
	switch norm {
	case "dark", "light", "daltonized":
	default:
		return false
	}

	isTrueColor := detectTrueColor()
	switch norm {
	case "dark":
		if isTrueColor {
			ColCoral = "\x1b[38;2;56;189;248m"
			ColCoralShimmer = "\x1b[38;2;186;230;253m"
			ColMascotBg = "\x1b[48;2;0;0;0m"

			ColPromptBorder = "\x1b[38;2;136;136;136m"
			ColBashBorder = "\x1b[38;2;253;93;177m"
			ColBorder = "\x1b[38;2;110;110;110m"

			ColText = "\x1b[38;2;255;255;255m"
			ColBright = "\x1b[38;2;255;255;255m"
			ColInactive = "\x1b[38;2;153;153;153m"
			ColMuted = "\x1b[38;2;153;153;153m"
			ColSubtle = "\x1b[38;2;105;105;105m"
			ColSuggestion = "\x1b[38;2;177;185;249m"
			ColPermission = "\x1b[38;2;177;185;249m"
			ColAutoAccept = "\x1b[38;2;175;135;255m"
			ColPlanMode = "\x1b[38;2;72;150;140m"

			ColCyan = "\x1b[38;2;122;180;232m"
			ColBlue = "\x1b[38;2;106;155;204m"
			ColGreen = "\x1b[38;2;78;186;101m"
			ColRed = "\x1b[38;2;255;107;128m"
			ColPurple = "\x1b[38;2;175;135;255m"
			ColAmber = "\x1b[38;2;255;193;7m"

			ColUserMsgBg = "\x1b[48;2;55;55;55m"
			ColBgCode = "\x1b[48;2;40;44;52m"
			ColBgSel = "\x1b[48;2;44;50;62m"
			ColBgAdd = "\x1b[48;2;34;92;43m"
			ColBgDel = "\x1b[48;2;122;41;54m"
		} else {
			ColCoral = "\x1b[38;5;81m"
			ColCoralShimmer = "\x1b[38;5;159m"
			ColMascotBg = "\x1b[48;5;16m"

			ColPromptBorder = "\x1b[38;5;244m"
			ColBashBorder = "\x1b[38;5;205m"
			ColBorder = "\x1b[38;5;240m"

			ColText = "\x1b[97m"
			ColBright = "\x1b[97m"
			ColInactive = "\x1b[38;5;246m"
			ColMuted = "\x1b[38;5;246m"
			ColSubtle = "\x1b[38;5;242m"
			ColSuggestion = "\x1b[38;5;147m"
			ColPermission = "\x1b[38;5;147m"
			ColAutoAccept = "\x1b[38;5;141m"
			ColPlanMode = "\x1b[38;5;73m"

			ColCyan = "\x1b[38;5;110m"
			ColBlue = "\x1b[38;5;75m"
			ColGreen = "\x1b[38;5;78m"
			ColRed = "\x1b[38;5;203m"
			ColPurple = "\x1b[38;5;141m"
			ColAmber = "\x1b[38;5;214m"

			ColUserMsgBg = "\x1b[48;5;237m"
			ColBgCode = "\x1b[48;5;236m"
			ColBgSel = "\x1b[48;5;237m"
			ColBgAdd = "\x1b[48;5;22m"
			ColBgDel = "\x1b[48;5;52m"
		}

	case "light":
		if isTrueColor {
			ColCoral = "\x1b[38;2;2;132;199m"
			ColCoralShimmer = "\x1b[38;2;14;165;233m"
			ColMascotBg = "\x1b[48;2;241;245;249m"

			ColPromptBorder = "\x1b[38;2;148;163;184m"
			ColBashBorder = "\x1b[38;2;219;39;119m"
			ColBorder = "\x1b[38;2;161;161;170m"

			ColText = "\x1b[38;2;24;24;27m"
			ColBright = "\x1b[38;2;9;9;11m"
			ColInactive = "\x1b[38;2;100;116;139m"
			ColMuted = "\x1b[38;2;100;116;139m"
			ColSubtle = "\x1b[38;2;148;163;184m"
			ColSuggestion = "\x1b[38;2;79;70;229m"
			ColPermission = "\x1b[38;2;79;70;229m"
			ColAutoAccept = "\x1b[38;2;124;58;237m"
			ColPlanMode = "\x1b[38;2;13;148;136m"

			ColCyan = "\x1b[38;2;13;148;136m"
			ColBlue = "\x1b[38;2;37;99;235m"
			ColGreen = "\x1b[38;2;22;163;74m"
			ColRed = "\x1b[38;2;220;38;38m"
			ColPurple = "\x1b[38;2;124;58;237m"
			ColAmber = "\x1b[38;2;180;83;9m"

			ColUserMsgBg = "\x1b[48;2;228;228;231m"
			ColBgCode = "\x1b[48;2;244;244;245m"
			ColBgSel = "\x1b[48;2;224;231;255m"
			ColBgAdd = "\x1b[48;2;220;252;231m"
			ColBgDel = "\x1b[48;2;254;226;226m"
		} else {
			ColCoral = "\x1b[38;5;31m"
			ColCoralShimmer = "\x1b[38;5;39m"
			ColMascotBg = "\x1b[48;5;255m"

			ColPromptBorder = "\x1b[38;5;246m"
			ColBashBorder = "\x1b[38;5;162m"
			ColBorder = "\x1b[38;5;247m"

			ColText = "\x1b[30m"
			ColBright = "\x1b[30m"
			ColInactive = "\x1b[38;5;242m"
			ColMuted = "\x1b[38;5;242m"
			ColSubtle = "\x1b[38;5;246m"
			ColSuggestion = "\x1b[38;5;62m"
			ColPermission = "\x1b[38;5;62m"
			ColAutoAccept = "\x1b[38;5;92m"
			ColPlanMode = "\x1b[38;5;30m"

			ColCyan = "\x1b[38;5;30m"
			ColBlue = "\x1b[38;5;26m"
			ColGreen = "\x1b[38;5;28m"
			ColRed = "\x1b[38;5;160m"
			ColPurple = "\x1b[38;5;92m"
			ColAmber = "\x1b[38;5;130m"

			ColUserMsgBg = "\x1b[48;5;254m"
			ColBgCode = "\x1b[48;5;255m"
			ColBgSel = "\x1b[48;5;189m"
			ColBgAdd = "\x1b[48;5;194m"
			ColBgDel = "\x1b[48;5;224m"
		}

	case "daltonized":
		// Okabe-Ito colorblind-safe palette: blue/sky-cyan vs vermilion/orange
		// completely avoids red-green ambiguity across status glyphs and diffs.
		if isTrueColor {
			ColCoral = "\x1b[38;2;86;180;233m"
			ColCoralShimmer = "\x1b[38;2;186;230;253m"
			ColMascotBg = "\x1b[48;2;0;0;0m"

			ColPromptBorder = "\x1b[38;2;136;136;136m"
			ColBashBorder = "\x1b[38;2;204;121;167m"
			ColBorder = "\x1b[38;2;110;110;110m"

			ColText = "\x1b[38;2;255;255;255m"
			ColBright = "\x1b[38;2;255;255;255m"
			ColInactive = "\x1b[38;2;160;160;168m"
			ColMuted = "\x1b[38;2;160;160;168m"
			ColSubtle = "\x1b[38;2;110;110;118m"
			ColSuggestion = "\x1b[38;2;86;180;233m"
			ColPermission = "\x1b[38;2;86;180;233m"
			ColAutoAccept = "\x1b[38;2;204;121;167m"
			ColPlanMode = "\x1b[38;2;0;114;178m"

			ColCyan = "\x1b[38;2;110;205;245m"
			ColBlue = "\x1b[38;2;0;114;178m"
			ColGreen = "\x1b[38;2;86;180;233m"
			ColRed = "\x1b[38;2;213;94;0m"
			ColPurple = "\x1b[38;2;204;121;167m"
			ColAmber = "\x1b[38;2;230;159;0m"

			ColUserMsgBg = "\x1b[48;2;55;55;55m"
			ColBgCode = "\x1b[48;2;40;44;52m"
			ColBgSel = "\x1b[48;2;36;54;74m"
			ColBgAdd = "\x1b[48;2;14;64;98m"
			ColBgDel = "\x1b[48;2;112;52;10m"
		} else {
			ColCoral = "\x1b[38;5;75m"
			ColCoralShimmer = "\x1b[38;5;159m"
			ColMascotBg = "\x1b[48;5;16m"

			ColPromptBorder = "\x1b[38;5;244m"
			ColBashBorder = "\x1b[38;5;175m"
			ColBorder = "\x1b[38;5;240m"

			ColText = "\x1b[97m"
			ColBright = "\x1b[97m"
			ColInactive = "\x1b[38;5;247m"
			ColMuted = "\x1b[38;5;247m"
			ColSubtle = "\x1b[38;5;242m"
			ColSuggestion = "\x1b[38;5;117m"
			ColPermission = "\x1b[38;5;117m"
			ColAutoAccept = "\x1b[38;5;175m"
			ColPlanMode = "\x1b[38;5;32m"

			ColCyan = "\x1b[38;5;117m"
			ColBlue = "\x1b[38;5;32m"
			ColGreen = "\x1b[38;5;75m"
			ColRed = "\x1b[38;5;166m"
			ColPurple = "\x1b[38;5;175m"
			ColAmber = "\x1b[38;5;214m"

			ColUserMsgBg = "\x1b[48;5;237m"
			ColBgCode = "\x1b[48;5;236m"
			ColBgSel = "\x1b[48;5;237m"
			ColBgAdd = "\x1b[48;5;24m"
			ColBgDel = "\x1b[48;5;94m"
		}
	}

	currentTheme = norm
	return true
}

// RenderGlimmerText renders a sweeping 3-character highlight wave across `text`,
// matching the GlimmerMessage spinner animation.
func RenderGlimmerText(text string, glimmerPos int, baseCol, shimmerCol string) string {
	runes := []rune(text)
	if len(runes) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, r := range runes {
		if i >= glimmerPos-1 && i <= glimmerPos+1 {
			sb.WriteString(shimmerCol)
		} else {
			sb.WriteString(baseCol)
		}
		sb.WriteRune(r)
	}
	sb.WriteString(ColReset)
	return sb.String()
}

// ExpandTabs converts tab characters to spaces aligned to `stop` columns while ignoring ANSI escapes.
func ExpandTabs(s string, stop int) string {
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	if stop <= 0 {
		stop = 4
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	col := 0
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			seqEnd := scanANSISequenceEnd(s, i)
			sb.WriteString(s[i:seqEnd])
			i = seqEnd
			continue
		}
		if s[i] == '\t' {
			spaces := stop - (col % stop)
			sb.WriteString(strings.Repeat(" ", spaces))
			col += spaces
			i++
			continue
		}
		if s[i] == '\n' || s[i] == '\r' {
			sb.WriteByte(s[i])
			col = 0
			i++
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		sb.WriteString(s[i : i+w])
		col += RuneWidth(r)
		i += w
	}
	return sb.String()
}

// StripANSI removes ANSI CSI and OSC escape sequences from s.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			i = scanANSISequenceEnd(s, i)
			continue
		}
		sb.WriteByte(s[i])
		i++
	}
	return sb.String()
}

// RuneWidth returns the terminal cell width (0, 1, or 2) of a Unicode rune.
func RuneWidth(r rune) int {
	if r < 0x20 || (r >= 0x7F && r < 0xA0) {
		return 0
	}
	if (r >= 0x0300 && r <= 0x036F) ||
		(r >= 0x1AB0 && r <= 0x1AFF) ||
		(r >= 0x1DC0 && r <= 0x1DFF) ||
		(r >= 0x200B && r <= 0x200F) ||
		(r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2060 && r <= 0x206F) ||
		(r >= 0x20D0 && r <= 0x20FF) ||
		(r >= 0xFE00 && r <= 0xFE0F) ||
		(r >= 0xFE20 && r <= 0xFE2F) ||
		r == 0xFEFF ||
		(r >= 0xE0100 && r <= 0xE01EF) {
		return 0
	}
	// Box drawing, arrows, geometric shapes, dingbats, block elements -> width 1
	if (r >= 0x2190 && r <= 0x23FF) ||
		(r >= 0x2500 && r <= 0x27BF) ||
		(r >= 0x2B00 && r <= 0x2BFF) {
		return 1
	}
	// Wide CJK, Hangul, Kana, Fullwidth, and Emoji blocks
	if (r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0xA4CF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE1F) ||
		(r >= 0xFE30 && r <= 0xFE6F) ||
		(r >= 0xFF01 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x20000 && r <= 0x3FFFF) {
		return 2
	}
	return 1
}

// VisibleWidth measures the display column width of s, ignoring ANSI escape sequences.
func VisibleWidth(s string) int {
	w := 0
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			i = scanANSISequenceEnd(s, i)
			continue
		}
		if s[i] == '\t' {
			w += 4 - (w % 4)
			i++
			continue
		}
		r, rw := utf8.DecodeRuneInString(s[i:])
		w += RuneWidth(r)
		i += rw
	}
	return w
}

// TruncateANSI clips s to at most maxCols visible columns, appending suffix when truncated.
func TruncateANSI(s string, maxCols int, suffix string) string {
	s = ExpandTabs(s, 4)
	if maxCols <= 0 {
		return ""
	}
	if VisibleWidth(s) <= maxCols {
		return s
	}
	sufW := VisibleWidth(suffix)
	if sufW >= maxCols {
		suffix = ""
		sufW = 0
	}
	limit := maxCols - sufW

	var sb strings.Builder
	col := 0
	hasANSI := false
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			seqEnd := scanANSISequenceEnd(s, i)
			sb.WriteString(s[i:seqEnd])
			hasANSI = true
			i = seqEnd
			continue
		}
		r, rw := utf8.DecodeRuneInString(s[i:])
		w := RuneWidth(r)
		if col+w > limit {
			break
		}
		sb.WriteString(s[i : i+rw])
		col += w
		i += rw
	}
	if hasANSI {
		sb.WriteString(ColReset)
	}
	sb.WriteString(suffix)
	return sb.String()
}

// WrapANSI wraps text onto multiple lines within maxCols while preserving active SGR codes.
func WrapANSI(s string, maxCols int) []string {
	if maxCols <= 0 {
		maxCols = 80
	}
	s = ExpandTabs(strings.ReplaceAll(s, "\r\n", "\n"), 4)
	rawLines := strings.Split(s, "\n")
	var out []string
	for _, raw := range rawLines {
		wrapped := wrapSingleANSILine(raw, maxCols)
		out = append(out, wrapped...)
	}
	return out
}

func wrapSingleANSILine(s string, maxCols int) []string {
	if VisibleWidth(s) <= maxCols {
		return []string{s}
	}

	var lines []string
	var cur strings.Builder
	var activeSGR strings.Builder
	col := 0

	lastBreakLen := -1
	lastBreakIdx := -1

	i := 0
	for i < len(s) {
		if s[i] == '\x1b' {
			seqEnd := scanANSISequenceEnd(s, i)
			seq := s[i:seqEnd]
			cur.WriteString(seq)
			if seq == ColReset || seq == "\x1b[m" {
				activeSGR.Reset()
			} else if strings.HasSuffix(seq, "m") {
				activeSGR.WriteString(seq)
			}
			i = seqEnd
			continue
		}

		r, rw := utf8.DecodeRuneInString(s[i:])
		w := RuneWidth(r)

		if col+w > maxCols && col > 0 {
			if lastBreakLen > 0 && lastBreakIdx > 0 {
				lineStr := cur.String()[:lastBreakLen]
				if activeSGR.Len() > 0 {
					lineStr += ColReset
				}
				lines = append(lines, lineStr)
				cur.Reset()
				if activeSGR.Len() > 0 {
					cur.WriteString(activeSGR.String())
				}
				col = 0
				i = lastBreakIdx
				lastBreakLen = -1
				lastBreakIdx = -1
				continue
			}

			lineStr := cur.String()
			if activeSGR.Len() > 0 {
				lineStr += ColReset
			}
			lines = append(lines, lineStr)
			cur.Reset()
			if activeSGR.Len() > 0 {
				cur.WriteString(activeSGR.String())
			}
			col = 0
			lastBreakLen = -1
			lastBreakIdx = -1
		}

		cur.WriteString(s[i : i+rw])
		col += w
		if r == ' ' && col < maxCols {
			lastBreakLen = cur.Len() - 1
			lastBreakIdx = i + rw
		}
		i += rw
	}

	if cur.Len() > 0 {
		lineStr := cur.String()
		if activeSGR.Len() > 0 && !strings.HasSuffix(lineStr, ColReset) {
			lineStr += ColReset
		}
		lines = append(lines, lineStr)
	}
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}

// PadBetween renders left and right on one line of target width, right-aligning `right`.
func PadBetween(left, right string, width int) string {
	if width <= 0 {
		if right == "" {
			return left
		}
		return left + " " + right
	}
	if right == "" {
		return TruncateANSI(left, width, "…")
	}
	rw := VisibleWidth(right)
	if rw >= width-2 {
		return TruncateANSI(left+" "+right, width, "…")
	}
	maxLeft := width - rw - 1
	if VisibleWidth(left) > maxLeft {
		left = TruncateANSI(left, maxLeft, "…")
	}
	gap := width - VisibleWidth(left) - rw
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
}

// PadRightANSI pads or truncates s to exact visible column width.
func PadRightANSI(s string, width int) string {
	s = TruncateANSI(s, width, "…")
	w := VisibleWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func scanANSISequenceEnd(s string, start int) int {
	n := len(s)
	if start+1 >= n {
		return n
	}
	next := s[start+1]
	if next == '[' {
		j := start + 2
		for j < n {
			b := s[j]
			if b >= 0x40 && b <= 0x7E {
				return j + 1
			}
			j++
		}
		return n
	}
	if next == ']' {
		j := start + 2
		for j < n {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == '\x1b' && j+1 < n && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return n
	}
	return start + 2
}
