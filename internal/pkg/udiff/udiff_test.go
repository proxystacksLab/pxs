package udiff_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
)

func TestUnifiedDiffMultiHunkIdenticalAndColorize(t *testing.T) {
	if d := udiff.Unified("a/x", "b/x", "same\n", "same\n", 3); d != "" {
		t.Fatalf("expected empty diff for identical content, got %q", d)
	}

	var oldLines, newLines []string
	for i := 1; i <= 20; i++ {
		line := fmt.Sprintf("line-%02d", i)
		oldLines = append(oldLines, line)
		if i == 2 {
			newLines = append(newLines, "line-02-edited")
		} else if i == 19 {
			newLines = append(newLines, "line-19-edited")
		} else {
			newLines = append(newLines, line)
		}
	}

	d := udiff.Unified("a/f.txt", "b/f.txt", strings.Join(oldLines, "\n")+"\n", strings.Join(newLines, "\n")+"\n", 2)
	if !strings.Contains(d, "--- a/f.txt") || !strings.Contains(d, "+++ b/f.txt") {
		t.Fatalf("missing diff headers:\n%s", d)
	}
	if strings.Count(d, "@@") < 4 {
		t.Fatalf("expected 2 separate hunks for distant edits:\n%s", d)
	}
	if !strings.Contains(d, "-line-02\n+line-02-edited") || !strings.Contains(d, "-line-19\n+line-19-edited") {
		t.Fatalf("missing expected diff edits:\n%s", d)
	}

	colored := udiff.Colorize(d)
	if !strings.Contains(colored, "\x1b[32m+line-02-edited") || !strings.Contains(colored, "\x1b[31m-line-02") {
		t.Fatalf("unexpected ANSI colorized diff:\n%q", colored)
	}
}

func TestUnifiedDiffLargeFallback(t *testing.T) {
	a := strings.Repeat("old line\n", 3500)
	b := strings.Repeat("new line\n", 3500)
	d := udiff.Unified("a/big", "b/big", a, b, 3)
	if !strings.Contains(d, "-old line") || !strings.Contains(d, "+new line") {
		t.Fatal("expected large diff fallback to produce valid diff output")
	}
}
