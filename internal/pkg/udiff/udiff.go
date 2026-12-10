package udiff

import (
	"fmt"
	"strings"
)

type opKind uint8

const (
	opEqual opKind = iota
	opDelete
	opInsert
)

type diffOp struct {
	kind opKind
	line string
	oldN int // 1-based line number in old
	newN int // 1-based line number in new
}

// Unified computes a standard unified diff with `contextLines` around changes,
// implemented purely from scratch using Myers O(ND) shortest-edit-script algorithm.
func Unified(oldLabel, newLabel, oldText, newText string, contextLines int) string {
	if oldText == newText {
		return ""
	}
	if contextLines < 0 {
		contextLines = 3
	}
	a := splitLines(oldText)
	b := splitLines(newText)
	ops := myersDiff(a, b)
	if len(ops) == 0 {
		return ""
	}

	// Group operations into hunks separated by > 2*contextLines equal lines.
	type hunkRange struct{ start, end int }
	var changes []int
	for i, op := range ops {
		if op.kind != opEqual {
			changes = append(changes, i)
		}
	}
	if len(changes) == 0 {
		return ""
	}

	var hunks []hunkRange
	curStart := maxInt(0, changes[0]-contextLines)
	curEnd := minInt(len(ops)-1, changes[0]+contextLines)
	for _, idx := range changes[1:] {
		s := maxInt(0, idx-contextLines)
		e := minInt(len(ops)-1, idx+contextLines)
		if s <= curEnd+1 {
			if e > curEnd {
				curEnd = e
			}
		} else {
			hunks = append(hunks, hunkRange{curStart, curEnd})
			curStart, curEnd = s, e
		}
	}
	hunks = append(hunks, hunkRange{curStart, curEnd})

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", oldLabel, newLabel)

	for _, h := range hunks {
		oldStart, oldCount := 0, 0
		newStart, newCount := 0, 0
		for i := h.start; i <= h.end; i++ {
			op := ops[i]
			switch op.kind {
			case opEqual:
				if oldStart == 0 {
					oldStart = op.oldN
				}
				if newStart == 0 {
					newStart = op.newN
				}
				oldCount++
				newCount++
			case opDelete:
				if oldStart == 0 {
					oldStart = op.oldN
				}
				oldCount++
			case opInsert:
				if newStart == 0 {
					newStart = op.newN
				}
				newCount++
			}
		}
		if oldStart == 0 && len(a) > 0 {
			oldStart = 1
		}
		if newStart == 0 && len(b) > 0 {
			newStart = 1
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for i := h.start; i <= h.end; i++ {
			op := ops[i]
			switch op.kind {
			case opEqual:
				sb.WriteByte(' ')
			case opDelete:
				sb.WriteByte('-')
			case opInsert:
				sb.WriteByte('+')
			}
			sb.WriteString(op.line)
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

// Colorize applies clean ANSI terminal colors to a unified diff string.
func Colorize(diff string) string {
	if diff == "" {
		return ""
	}
	var sb strings.Builder
	for _, line := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ "):
			sb.WriteString("\x1b[1;37m" + line + "\x1b[0m\n")
		case strings.HasPrefix(line, "@@"):
			sb.WriteString("\x1b[36m" + line + "\x1b[0m\n")
		case strings.HasPrefix(line, "+"):
			sb.WriteString("\x1b[32m" + line + "\x1b[0m\n")
		case strings.HasPrefix(line, "-"):
			sb.WriteString("\x1b[31m" + line + "\x1b[0m\n")
		default:
			sb.WriteString("\x1b[2m" + line + "\x1b[0m\n")
		}
	}
	return sb.String()
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func myersDiff(a, b []string) []diffOp {
	n, m := len(a), len(b)
	maxD := n + m
	if maxD == 0 {
		return nil
	}
	// Guard huge files (>8000 lines) with fast prefix/suffix trimming + fallback
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < (n-prefix) && suffix < (m-prefix) && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}

	var ops []diffOp
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: opEqual, line: a[i], oldN: i + 1, newN: i + 1})
	}

	midA := a[prefix : n-suffix]
	midB := b[prefix : m-suffix]
	midOps := myersCore(midA, midB, prefix, prefix)
	ops = append(ops, midOps...)

	for i := 0; i < suffix; i++ {
		ai := n - suffix + i
		bi := m - suffix + i
		ops = append(ops, diffOp{kind: opEqual, line: a[ai], oldN: ai + 1, newN: bi + 1})
	}
	return ops
}

func myersCore(a, b []string, offA, offB int) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	if n+m > 6000 {
		// Linear fallback for massive hunks to prevent quadratic worst-case memory
		var out []diffOp
		for i, line := range a {
			out = append(out, diffOp{kind: opDelete, line: line, oldN: offA + i + 1})
		}
		for j, line := range b {
			out = append(out, diffOp{kind: opInsert, line: line, newN: offB + j + 1})
		}
		return out
	}

	maxD := n + m
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, 64)

	found := false
	for d := 0; d <= maxD; d++ {
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				found = true
				break
			}
		}
		if found {
			break
		}
	}

	// Backtrack
	var rev []diffOp
	x, y := n, m
	for d := len(trace) - 1; d >= 0; d-- {
		vPrev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && vPrev[offset+k-1] < vPrev[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := vPrev[offset+prevK]
		prevY := prevX - prevK

		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, diffOp{kind: opEqual, line: a[x], oldN: offA + x + 1, newN: offB + y + 1})
		}
		if d > 0 {
			if x == prevX {
				y--
				rev = append(rev, diffOp{kind: opInsert, line: b[y], newN: offB + y + 1})
			} else {
				x--
				rev = append(rev, diffOp{kind: opDelete, line: a[x], oldN: offA + x + 1})
			}
		}
	}

	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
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
