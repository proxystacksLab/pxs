package store_test

import (
	"testing"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
)

func TestDAGStoreForkSessionPreservesHistoryWithoutMutatingSource(t *testing.T) {
	dag, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orig, err := dag.CreateSession("/tmp/ws", "Original Session", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}
	u1 := ir.NewUserText("m1", "hello")
	a1 := ir.Message{ID: "m2", Role: ir.RoleAssistant, Content: []ir.ContentBlock{ir.TextBlock("world")}}
	if _, err := dag.Append(orig.ID, store.Entry{Kind: ir.EntryMessage, Message: &u1, GitTreeHash: "tree1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dag.Append(orig.ID, store.Entry{Kind: ir.EntryMessage, Message: &a1}); err != nil {
		t.Fatal(err)
	}

	forked, err := dag.ForkSession(orig.ID, "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if forked.ID == orig.ID || forked.ParentID != orig.ID || forked.Title != "Original Session (fork)" {
		t.Fatalf("unexpected forked meta: %+v", forked)
	}

	u2 := ir.NewUserText("m3", "only in fork")
	if _, err := dag.Append(forked.ID, store.Entry{Kind: ir.EntryMessage, Message: &u2}); err != nil {
		t.Fatal(err)
	}

	origBranch, err := dag.LoadBranch(orig.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	forkBranch, err := dag.LoadBranch(forked.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(origBranch) != 2 {
		t.Fatalf("source session mutated: expected 2 entries, got %d", len(origBranch))
	}
	if len(forkBranch) != 3 || forkBranch[0].GitTreeHash != "tree1" || forkBranch[2].Message.PlainText() != "only in fork" {
		t.Fatalf("unexpected fork branch: %+v", forkBranch)
	}
}
