package tui

import (
	"fmt"
	"io"
	"strings"
	"sync"
)

// InlineRenderer implements a flicker-free, two-zone terminal renderer:
//   - Committed lines scroll permanently into the terminal's native scrollback buffer.
//   - Live lines sit below the committed log and are atomically redrawn in-place using
//     DEC Synchronized Output (\x1b[?2026h ... \x1b[?2026l) and exact cursor tracking.
type InlineRenderer struct {
	mu            sync.Mutex
	out           io.Writer
	cols          int
	rows          int
	prevLiveRows  int
	prevCursorRow int
}

func NewInlineRenderer(out io.Writer, cols, rows int) *InlineRenderer {
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}
	return &InlineRenderer{
		out:  out,
		cols: cols,
		rows: rows,
	}
}

func (r *InlineRenderer) SetSize(cols, rows int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cols > 0 {
		r.cols = cols
	}
	if rows > 0 {
		r.rows = rows
	}
}

func (r *InlineRenderer) Size() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cols, r.rows
}

// Commit permanently appends lines above the live region and clears the live region.
func (r *InlineRenderer) Commit(lines ...string) {
	r.CommitAndRender(lines, nil, 0, 0, true)
}

// Render updates the live bottom region in place without adding scrollback.
func (r *InlineRenderer) Render(live []string, cursorRow, cursorCol int, showCursor bool) {
	r.CommitAndRender(nil, live, cursorRow, cursorCol, showCursor)
}

// ClearLive erases the current live region cleanly and restores cursor visibility.
func (r *InlineRenderer) ClearLive() {
	r.CommitAndRender(nil, nil, 0, 0, true)
}

// CommitAndRender atomically erases the previous live region, emits committed scrollback lines,
// draws the new live region, and positions the hardware cursor cleanly inside it.
func (r *InlineRenderer) CommitAndRender(committed []string, live []string, cursorRow, cursorCol int, showCursor bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	maxCols := r.cols - 1
	if maxCols < 20 {
		maxCols = 20
	}
	maxLive := r.rows - 2
	if maxLive < 3 {
		maxLive = 3
	}

	// Sanitize live lines so no line ever triggers terminal xenl auto-wrap
	sanitized := make([]string, len(live))
	for i, l := range live {
		sanitized[i] = TruncateANSI(ExpandTabs(l, 4), maxCols, "…")
	}

	// Cap live height to terminal viewport while keeping cursorRow visible
	if len(sanitized) > maxLive {
		if showCursor {
			start := cursorRow - maxLive/2
			if start < 0 {
				start = 0
			}
			if start+maxLive > len(sanitized) {
				start = len(sanitized) - maxLive
			}
			sanitized = sanitized[start : start+maxLive]
			cursorRow -= start
		} else {
			sanitized = sanitized[len(sanitized)-maxLive:]
		}
	}

	var buf strings.Builder
	buf.WriteString("\x1b[?2026h") // Begin synchronized update

	// 1. Erase previous live region from top row down
	if r.prevLiveRows > 0 {
		buf.WriteByte('\r')
		if r.prevCursorRow > 0 {
			fmt.Fprintf(&buf, "\x1b[%dA", r.prevCursorRow)
		}
		buf.WriteString("\x1b[J")
	}

	// 2. Append newly committed scrollback lines
	for _, line := range committed {
		buf.WriteString(ExpandTabs(line, 4))
		buf.WriteString(ColReset)
		buf.WriteString("\r\n")
	}

	// 3. Draw new live region
	if len(sanitized) > 0 {
		for i, line := range sanitized {
			if i > 0 {
				buf.WriteString("\r\n")
			}
			buf.WriteString(line)
			buf.WriteString(ColReset)
		}

		if showCursor {
			if cursorRow < 0 {
				cursorRow = 0
			}
			if cursorRow >= len(sanitized) {
				cursorRow = len(sanitized) - 1
			}
			if cursorCol < 0 {
				cursorCol = 0
			}
			if cursorCol > maxCols {
				cursorCol = maxCols
			}
			up := (len(sanitized) - 1) - cursorRow
			buf.WriteByte('\r')
			if up > 0 {
				fmt.Fprintf(&buf, "\x1b[%dA", up)
			}
			if cursorCol > 0 {
				fmt.Fprintf(&buf, "\x1b[%dC", cursorCol)
			}
			buf.WriteString("\x1b[?25h")
			r.prevCursorRow = cursorRow
		} else {
			buf.WriteString("\x1b[?25l")
			r.prevCursorRow = len(sanitized) - 1
		}
		r.prevLiveRows = len(sanitized)
	} else {
		if showCursor {
			buf.WriteString("\x1b[?25h")
		} else {
			buf.WriteString("\x1b[?25l")
		}
		r.prevLiveRows = 0
		r.prevCursorRow = 0
	}

	buf.WriteString("\x1b[?2026l") // End synchronized update
	_, _ = io.WriteString(r.out, buf.String())
}
