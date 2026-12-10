package tui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// MarkdownStreamer incrementally converts streaming LLM text deltas into the
// `⏺ <first line>` + 2-space hanging-indent ANSI Markdown lines while tracking a clean
// live preview for the current incomplete line.
type MarkdownStreamer struct {
	PlainMode    bool
	width        int
	seenVisible  bool
	emittedFirst bool
	buf          strings.Builder
	inCode       bool
	codeLang     string
}

func NewMarkdownStreamer(width int) *MarkdownStreamer {
	if width <= 0 {
		width = 96
	}
	return &MarkdownStreamer{width: width}
}

func (m *MarkdownStreamer) SetWidth(width int) {
	if width > 20 {
		m.width = width
	}
}

// Feed ingests a delta chunk and returns newly completed rendered lines ready to commit.
func (m *MarkdownStreamer) Feed(delta string) []string {
	if delta == "" {
		return nil
	}
	delta = strings.ReplaceAll(delta, "\r\n", "\n")

	if !m.seenVisible {
		delta = strings.TrimLeft(delta, "\n\r")
		if delta == "" {
			return nil
		}
		m.seenVisible = true
	}

	m.buf.WriteString(delta)
	content := m.buf.String()
	var committed []string

	for {
		nl := strings.IndexByte(content, '\n')
		if nl < 0 {
			break
		}
		line := content[:nl]
		content = content[nl+1:]
		committed = append(committed, m.prefixLines(m.renderCompletedLine(line))...)
	}

	m.buf.Reset()
	m.buf.WriteString(content)
	return committed
}

// Flush drains any remaining buffered incomplete line and closes open code fences.
func (m *MarkdownStreamer) Flush() []string {
	var out []string
	rem := m.buf.String()
	m.buf.Reset()
	if rem != "" {
		out = append(out, m.prefixLines(m.renderCompletedLine(rem))...)
	}
	if m.inCode {
		m.inCode = false
		m.codeLang = ""
		closeLine := ColBorder + "╰" + strings.Repeat("─", minInt(m.innerWidth()-2, 60)) + ColReset
		out = append(out, m.prefixLines([]string{closeLine})...)
	}
	m.seenVisible = false
	m.emittedFirst = false
	return out
}

// LivePreview renders the currently buffered partial line without mutating streamer state.
func (m *MarkdownStreamer) LivePreview(width int) []string {
	rem := m.buf.String()
	if rem == "" {
		return nil
	}
	if width <= 20 {
		width = m.width
	}
	innerW := maxInt(width-2, 20)
	var wrapped []string
	if m.inCode {
		styled := ColBorder + "│ " + ColReset + highlightCodeLine(rem, m.codeLang)
		wrapped = WrapANSI(styled, innerW)
	} else {
		wrapped = WrapANSI(renderInlineMarkdown(rem), innerW)
	}
	if m.PlainMode {
		return wrapped
	}
	out := make([]string, len(wrapped))
	firstDone := m.emittedFirst
	for i, wl := range wrapped {
		if !firstDone {
			out[i] = ColText + "⏺ " + ColReset + wl
			firstDone = true
		} else {
			out[i] = "  " + wl
		}
	}
	return out
}

func (m *MarkdownStreamer) innerWidth() int {
	if m.PlainMode {
		return maxInt(m.width, 24)
	}
	return maxInt(m.width-2, 24)
}

func (m *MarkdownStreamer) prefixLines(lines []string) []string {
	if m.PlainMode {
		return lines
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		if l == "" {
			out[i] = ""
			continue
		}
		if !m.emittedFirst {
			out[i] = ColText + "⏺ " + ColReset + l
			m.emittedFirst = true
		} else {
			out[i] = "  " + l
		}
	}
	return out
}

func (m *MarkdownStreamer) renderCompletedLine(line string) []string {
	innerW := m.innerWidth()
	trimmed := strings.TrimSpace(line)

	// Handle fenced code block open/close
	if strings.HasPrefix(trimmed, "```") {
		if !m.inCode {
			m.inCode = true
			m.codeLang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			label := m.codeLang
			if label == "" {
				label = "code"
			}
			ruleLen := minInt(innerW-6-VisibleWidth(label), 54)
			if ruleLen < 4 {
				ruleLen = 4
			}
			return []string{
				fmt.Sprintf("%s╭─ %s%s %s%s%s", ColBorder, ColCyan, label, ColBorder, strings.Repeat("─", ruleLen), ColReset),
			}
		}
		m.inCode = false
		m.codeLang = ""
		return []string{
			ColBorder + "╰" + strings.Repeat("─", minInt(innerW-2, 60)) + ColReset,
		}
	}

	if m.inCode {
		styled := ColBorder + "│ " + ColReset + highlightCodeLine(line, m.codeLang)
		return WrapANSI(styled, innerW)
	}

	if trimmed == "" {
		return []string{""}
	}

	// Horizontal rule
	if trimmed == "---" || trimmed == "***" || trimmed == "___" {
		return []string{ColBorder + strings.Repeat("─", minInt(innerW-2, 68)) + ColReset}
	}

	// Headings
	if strings.HasPrefix(trimmed, "### ") {
		hdr := ColBold + ColCyan + renderInlineMarkdown(strings.TrimPrefix(trimmed, "### ")) + ColReset
		return WrapANSI(hdr, innerW)
	}
	if strings.HasPrefix(trimmed, "## ") {
		hdr := ColBold + ColBright + renderInlineMarkdown(strings.TrimPrefix(trimmed, "## ")) + ColReset
		return WrapANSI(hdr, innerW)
	}
	if strings.HasPrefix(trimmed, "# ") {
		hdr := ColBold + ColCoral + renderInlineMarkdown(strings.TrimPrefix(trimmed, "# ")) + ColReset
		return WrapANSI(hdr, innerW)
	}

	// Blockquote
	if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
		body := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
		styled := ColBorder + "▎ " + ColInactive + ColItalic + renderInlineMarkdown(body) + ColReset
		return WrapANSI(styled, innerW)
	}

	// Unordered list (- / * / +)
	if len(trimmed) >= 2 && (trimmed[0] == '-' || trimmed[0] == '*' || trimmed[0] == '+') && trimmed[1] == ' ' {
		indent := leadingSpaces(line)
		pad := strings.Repeat(" ", minInt(indent, 8))
		styled := pad + ColText + "• " + ColReset + renderInlineMarkdown(trimmed[2:])
		return WrapANSI(styled, innerW)
	}

	// Ordered list (1. ...)
	if dot := strings.Index(trimmed, ". "); dot > 0 && dot <= 3 && isAllDigits(trimmed[:dot]) {
		indent := leadingSpaces(line)
		pad := strings.Repeat(" ", minInt(indent, 8))
		styled := pad + ColCyan + trimmed[:dot+1] + " " + ColReset + renderInlineMarkdown(trimmed[dot+2:])
		return WrapANSI(styled, innerW)
	}

	// Markdown table row
	if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
		if strings.Contains(trimmed, "---") && strings.Trim(trimmed, "|:- ") == "" {
			return []string{ColBorder + TruncateANSI(trimmed, innerW-2, "") + ColReset}
		}
		return WrapANSI(ColText+renderInlineMarkdown(line)+ColReset, innerW)
	}

	return WrapANSI(renderInlineMarkdown(line), innerW)
}

func renderInlineMarkdown(s string) string {
	var out strings.Builder
	i := 0
	n := len(s)

	for i < n {
		// Inline code `...`
		if s[i] == '`' {
			end := strings.IndexByte(s[i+1:], '`')
			if end >= 0 {
				code := s[i+1 : i+1+end]
				out.WriteString(ColCyan + code + ColReset)
				i = i + 1 + end + 1
				continue
			}
		}

		// Bold **...**
		if i+1 < n && s[i] == '*' && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "**")
			if end > 0 {
				inner := s[i+2 : i+2+end]
				out.WriteString(ColBold + ColBright + inner + ColReset)
				i = i + 2 + end + 2
				continue
			}
		}

		// Markdown link [text](url)
		if s[i] == '[' {
			closeBr := strings.IndexByte(s[i+1:], ']')
			if closeBr > 0 && i+1+closeBr+1 < n && s[i+1+closeBr+1] == '(' {
				urlStart := i + 1 + closeBr + 2
				closePar := strings.IndexByte(s[urlStart:], ')')
				if closePar > 0 {
					label := s[i+1 : i+1+closeBr]
					url := s[urlStart : urlStart+closePar]
					out.WriteString(ColUnderline + ColBlue + label + ColReset + ColInactive + " (" + url + ")" + ColReset)
					i = urlStart + closePar + 1
					continue
				}
			}
		}

		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

var codeKeywords = map[string]bool{
	"func": true, "return": true, "if": true, "else": true, "for": true, "range": true,
	"switch": true, "case": true, "default": true, "type": true, "struct": true, "interface": true,
	"package": true, "import": true, "var": true, "const": true, "go": true, "defer": true,
	"select": true, "chan": true, "map": true, "nil": true, "true": true, "false": true,
	"def": true, "class": true, "async": true, "await": true, "export": true, "function": true,
	"let": true, "from": true, "fn": true, "pub": true, "impl": true, "match": true,
	"try": true, "catch": true, "finally": true, "throw": true, "err": true, "error": true,
}

func highlightCodeLine(line, lang string) string {
	_ = lang
	var out strings.Builder
	i := 0
	n := len(line)
	for i < n {
		if (i+1 < n && line[i] == '/' && line[i+1] == '/') || (line[i] == '#' && (i == 0 || line[i-1] == ' ')) {
			out.WriteString(ColInactive + line[i:] + ColReset)
			break
		}
		if line[i] == '"' || line[i] == '\'' || line[i] == '`' {
			q := line[i]
			j := i + 1
			for j < n {
				if line[j] == '\\' && q != '`' {
					j += 2
					continue
				}
				if line[j] == q {
					j++
					break
				}
				j++
			}
			out.WriteString(ColGreen + line[i:j] + ColReset)
			i = j
			continue
		}
		if isIdentStart(line[i]) {
			j := i + 1
			for j < n && isIdentCont(line[j]) {
				j++
			}
			tok := line[i:j]
			if codeKeywords[tok] {
				out.WriteString(ColPurple + tok + ColReset)
			} else {
				out.WriteString(ColText + tok + ColReset)
			}
			i = j
			continue
		}
		if line[i] >= '0' && line[i] <= '9' {
			j := i + 1
			for j < n && ((line[j] >= '0' && line[j] <= '9') || line[j] == '.' || line[j] == 'x' || line[j] == '_') {
				j++
			}
			out.WriteString(ColAmber + line[i:j] + ColReset)
			i = j
			continue
		}
		out.WriteByte(line[i])
		i++
	}
	return out.String()
}

// FormatInlineDiff renders unified diff text in the numbered inline diff style.
func FormatInlineDiff(diffText string, width int) (lines []string, added int, removed int) {
	if strings.TrimSpace(diffText) == "" {
		return nil, 0, 0
	}
	if width <= 20 {
		width = 80
	}
	rule := "  " + ColSubtle + strings.Repeat("╌", minInt(width-6, 64)) + ColReset
	rawLines := strings.Split(strings.TrimRight(strings.ReplaceAll(diffText, "\r\n", "\n"), "\n"), "\n")

	oldLine := 1
	newLine := 1
	inHunk := false

	for _, raw := range rawLines {
		switch {
		case strings.HasPrefix(raw, "diff --git "), strings.HasPrefix(raw, "--- "), strings.HasPrefix(raw, "index "):
			continue
		case strings.HasPrefix(raw, "+++ "):
			target := strings.TrimPrefix(raw, "+++ ")
			target = strings.TrimPrefix(target, "b/")
			if target != "" && target != "/dev/null" {
				lines = append(lines, fmt.Sprintf("  %s%s%s", ColBold+ColCyan, target, ColReset))
			}
		case strings.HasPrefix(raw, "@@"):
			if o, n, ok := parseHunkHeader(raw); ok {
				oldLine = o
				newLine = n
			}
			if !inHunk {
				lines = append(lines, rule)
				inHunk = true
			} else {
				lines = append(lines, "  "+ColSubtle+"···"+ColReset)
			}
		case strings.HasPrefix(raw, "+"):
			added++
			body := ExpandTabs(raw[1:], 4)
			rendered := fmt.Sprintf("  %s%4d +%s  %s%s", ColBgAdd+ColGreen, newLine, ColReset+ColBgAdd+ColText, body, ColReset)
			lines = append(lines, TruncateANSI(rendered, width-1, "…"))
			newLine++
		case strings.HasPrefix(raw, "-"):
			removed++
			body := ExpandTabs(raw[1:], 4)
			rendered := fmt.Sprintf("  %s%4d -%s  %s%s", ColBgDel+ColRed, oldLine, ColReset+ColBgDel+ColText, body, ColReset)
			lines = append(lines, TruncateANSI(rendered, width-1, "…"))
			oldLine++
		case strings.HasPrefix(raw, " "):
			body := ExpandTabs(raw[1:], 4)
			rendered := fmt.Sprintf("  %s%4d    %s%s", ColInactive, newLine, body, ColReset)
			lines = append(lines, TruncateANSI(rendered, width-1, "…"))
			oldLine++
			newLine++
		}
	}
	if inHunk {
		lines = append(lines, rule)
	}
	return lines, added, removed
}

func parseHunkHeader(hunk string) (oldStart, newStart int, ok bool) {
	fields := strings.Fields(hunk)
	for _, f := range fields {
		if strings.HasPrefix(f, "-") && len(f) > 1 {
			num := strings.SplitN(f[1:], ",", 2)[0]
			if v, err := strconv.Atoi(num); err == nil {
				oldStart = v
			}
		}
		if strings.HasPrefix(f, "+") && len(f) > 1 {
			num := strings.SplitN(f[1:], ",", 2)[0]
			if v, err := strconv.Atoi(num); err == nil {
				newStart = v
				ok = true
			}
		}
	}
	return oldStart, newStart, ok
}

func leadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' {
			n++
		} else if r == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
