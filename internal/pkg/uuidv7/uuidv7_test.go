package uuidv7_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/pkg/glob"
	"github.com/proxystacksLab/pxs/internal/pkg/udiff"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
)

func TestUUIDv7MonotonicAndFormat(t *testing.T) {
	prev := ""
	for i := 0; i < 2000; i++ {
		id := uuidv7.New()
		if len(id) != 36 {
			t.Fatalf("expected 36-char UUID, got %q", id)
		}
		if id[14] != '7' {
			t.Fatalf("expected version 7 nibble at index 14, got %q", id)
		}
		if id <= prev {
			t.Fatalf("UUIDv7 not strictly monotonic at iter %d: %s <= %s", i, id, prev)
		}
		prev = id
	}
}

func TestMyersUnifiedDiff(t *testing.T) {
	oldText := "package main\n\nfunc hello() string {\n\treturn \"old\"\n}\n"
	newText := "package main\n\nfunc hello() string {\n\treturn \"new\"\n}\n"

	d := udiff.Unified("a/main.go", "b/main.go", oldText, newText, 2)
	if !strings.Contains(d, "--- a/main.go") || !strings.Contains(d, "+++ b/main.go") {
		t.Fatalf("missing diff headers: %s", d)
	}
	if !strings.Contains(d, "-\treturn \"old\"") || !strings.Contains(d, "+\treturn \"new\"") {
		t.Fatalf("unexpected diff hunks:\n%s", d)
	}
	colored := udiff.Colorize(d)
	if !strings.Contains(colored, "\x1b[32m+") || !strings.Contains(colored, "\x1b[31m-") {
		t.Fatalf("expected ANSI colors in Colorize output")
	}
}

func TestGlobAndParallelGrep(t *testing.T) {
	if !glob.Match("src/**/*.{go,ts}", "src/internal/foo/bar.go") {
		t.Fatal("expected ** + brace alternation match")
	}
	if glob.Match("src/**/*.go", "src/internal/foo/bar.py") {
		t.Fatal("unexpected extension match")
	}

	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, ".gitignore"), []byte("ignored_dir/\n*.secret\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(tmp, "ignored_dir"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "pkg", "sub"), 0o755)

	_ = os.WriteFile(filepath.Join(tmp, "ignored_dir", "skip.go"), []byte("FINDME"), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "key.secret"), []byte("FINDME"), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "pkg", "sub", "keep.go"), []byte("package sub\n// FINDME_TOKEN\n"), 0o644)
	// Binary file with NUL byte should be skipped by Grep
	_ = os.WriteFile(filepath.Join(tmp, "pkg", "bin.dat"), []byte{0x00, 0x01, 'F', 'I', 'N', 'D', 'M', 'E'}, 0o644)

	files, err := glob.FindFiles(context.Background(), tmp, "**/*.go", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].RelPath != "pkg/sub/keep.go" {
		t.Fatalf("expected only pkg/sub/keep.go, got %+v", files)
	}

	hits, err := glob.Grep(context.Background(), tmp, regexp.MustCompile("FINDME"), "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].RelPath != "pkg/sub/keep.go" || hits[0].LineNum != 2 {
		t.Fatalf("unexpected grep hits: %+v", hits)
	}
}
