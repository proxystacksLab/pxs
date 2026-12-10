package glob_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/proxystacksLab/pxs/internal/pkg/glob"
)

func TestGlobMatchPatterns(t *testing.T) {
	cases := []struct {
		pat, target string
		want        bool
	}{
		{"**/*.go", "internal/mcp/client.go", true},
		{"**/*.go", "main.go", true},
		{"src/*.{ts,tsx}", "src/app.tsx", true},
		{"src/*.{ts,tsx}", "src/nested/app.tsx", false},
		{"cmd/?xs/*.go", "cmd/pxs/main.go", true},
	}
	for _, tc := range cases {
		if got := glob.Match(tc.pat, tc.target); got != tc.want {
			t.Fatalf("Match(%q, %q) = %v, want %v", tc.pat, tc.target, got, tc.want)
		}
	}
}

func TestFindFilesAndConcurrentGrep(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored_dir/\n*.log\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "ignored_dir"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "src"), 0o755)

	_ = os.WriteFile(filepath.Join(root, "ignored_dir", "secret.go"), []byte("NEEDLE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "debug.log"), []byte("NEEDLE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "src", "bin.dat"), []byte{0x00, 'N', 'E', 'E', 'D', 'L', 'E'}, 0o644)
	_ = os.WriteFile(filepath.Join(root, "src", "code.go"), []byte("package src\n// NEEDLE_ONE\n// needle_two\n"), 0o644)

	files, err := glob.FindFiles(context.Background(), root, "**/*", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if filepath.Base(f.RelPath) == "secret.go" || filepath.Base(f.RelPath) == "debug.log" {
			t.Fatalf("expected gitignored path to be skipped, got %q", f.RelPath)
		}
	}

	hits, err := glob.Grep(context.Background(), root, regexp.MustCompile("(?i)needle"), "*.go", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].RelPath != "src/code.go" || hits[0].LineNum != 2 || hits[1].LineNum != 3 {
		t.Fatalf("unexpected grep hits: %+v", hits)
	}
}
