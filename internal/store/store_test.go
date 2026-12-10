package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
)

func TestDAGStoreAppendRewindAndCrashRecovery(t *testing.T) {
	dataDir := t.TempDir()
	dag, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := dag.CreateSession("/workspace/demo", "Test DAG", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}

	m1 := ir.NewUserText("m1", "first turn")
	e1, err := dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &m1, CostUSD: 0.01, SavedUSD: 0.04})
	if err != nil {
		t.Fatal(err)
	}

	m2 := ir.NewUserText("m2", "second turn")
	e2, err := dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &m2, CostUSD: 0.02, SavedUSD: 0.08})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate torn crash line appended to NDJSON file
	ndjsonPath := filepath.Join(dataDir, "sessions", sess.ID+".ndjson")
	f, err := os.OpenFile(ndjsonPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"id":"corrupt","partial_json`)
	_ = f.Close()

	branch, err := dag.LoadBranch(sess.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(branch) != 2 || branch[0].ID != e1.ID || branch[1].ID != e2.ID {
		t.Fatalf("expected 2 clean entries despite trailing crash fragment, got %d", len(branch))
	}

	// Rewind head to e1 and branch off with m3 without losing e2!
	if err := dag.RewindHead(sess.ID, e1.ID); err != nil {
		t.Fatal(err)
	}
	m3 := ir.NewUserText("m3", "alternate branch turn")
	e3, err := dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &m3})
	if err != nil {
		t.Fatal(err)
	}

	activeBranch, err := dag.LoadBranch(sess.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(activeBranch) != 2 || activeBranch[0].ID != e1.ID || activeBranch[1].ID != e3.ID {
		t.Fatalf("unexpected rewound branch: %+v", activeBranch)
	}

	// Original leaf e2 is still retrievable via explicit leafID!
	oldBranch, err := dag.LoadBranch(sess.ID, e2.ID)
	if err != nil || len(oldBranch) != 2 || oldBranch[1].ID != e2.ID {
		t.Fatalf("expected historical branch e2 intact, got %+v (err=%v)", oldBranch, err)
	}

	blobPath, err := dag.WriteBlob("oversized output payload")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("expected blob file on disk: %v", err)
	}
}

func TestShadowGitCaptureDiffRestoreWithoutTouchingWorkspaceGit(t *testing.T) {
	dataDir := t.TempDir()
	workDir := t.TempDir()

	target := filepath.Join(workDir, "hello.go")
	if err := os.WriteFile(target, []byte("package hello\nconst V = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sg := store.NewShadowGit(dataDir, workDir)
	ctx := context.Background()

	snap1, err := sg.Capture(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap1 == "" {
		t.Skip("git binary not available in test environment")
	}

	// Ensure ShadowGit NEVER polluted workDir with a .git directory!
	if _, err := os.Stat(filepath.Join(workDir, ".git")); !os.IsNotExist(err) {
		t.Fatal("ShadowGit must NOT create .git inside user workDir")
	}

	// Mutate file and create a brand new file inside a new subdirectory
	if err := os.WriteFile(target, []byte("package hello\nconst V = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(workDir, "sub", "brand_new.go")
	if err := os.MkdirAll(filepath.Dir(newFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	diff, err := sg.Diff(ctx, snap1, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "-const V = 1") || !strings.Contains(diff, "+const V = 2") {
		t.Fatalf("expected diff between snapshots, got:\n%s", diff)
	}

	// Restore back to snap1: modified file reverts AND newly created file + empty subdir are cleaned up
	if err := sg.Restore(ctx, snap1); err != nil {
		t.Fatal(err)
	}
	restored, _ := os.ReadFile(target)
	if string(restored) != "package hello\nconst V = 1\n" {
		t.Fatalf("Restore failed, got: %q", string(restored))
	}
	if _, err := os.Stat(newFile); !os.IsNotExist(err) {
		t.Fatalf("expected brand_new.go to be removed on Restore, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(newFile)); !os.IsNotExist(err) {
		t.Fatalf("expected empty subdirectory to be removed on Restore, stat err=%v", err)
	}
}

func TestDAGStoreConcurrentInstancesPreserveIndex(t *testing.T) {
	dataDir := t.TempDir()
	s1, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	m1, err := s1.CreateSession("/w1", "First", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}
	m2, err := s2.CreateSession("/w2", "Second", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}
	s3, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	list := s3.ListSessions()
	if len(list) != 2 {
		t.Fatalf("expected both concurrent sessions preserved, got %d", len(list))
	}
	found := map[string]bool{}
	for _, m := range list {
		found[m.ID] = true
	}
	if !found[m1.ID] || !found[m2.ID] {
		t.Fatalf("missing session in merged index: found=%v m1=%s m2=%s", found, m1.ID, m2.ID)
	}
}

func TestLatestSessionForCWD(t *testing.T) {
	dag, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w1, w2, w3 := t.TempDir(), t.TempDir(), t.TempDir()
	if _, err := dag.CreateSession(w1, "older", "hybrid", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := dag.CreateSession(w2, "other dir", "hybrid", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	newest, err := dag.CreateSession(w1, "newer", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := dag.LatestSessionForCWD(w1); !ok || m.ID != newest.ID {
		t.Fatalf("expected newest session in w1, got %+v ok=%v", m, ok)
	}
	if _, ok := dag.LatestSessionForCWD(w3); ok {
		t.Fatal("expected no session for empty directory")
	}
}
