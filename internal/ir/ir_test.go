package ir_test

import (
	"encoding/json"
	"testing"

	"github.com/proxystacksLab/pxs/internal/ir"
)

func TestContentBlockCloneAndResultText(t *testing.T) {
	orig := ir.ContentBlock{
		Type:         ir.BlockToolResult,
		ToolUseID:    "tu_1",
		IsError:      true,
		CacheControl: ir.EphemeralCache(),
		Input:        json.RawMessage(`{"k":"v"}`),
		Content: []ir.ContentBlock{
			ir.TextBlock("line1"),
			ir.TextBlock("line2"),
		},
	}
	if got := orig.ResultText(); got != "line1\nline2" {
		t.Fatalf("unexpected ResultText: %q", got)
	}

	cp := orig.Clone()
	cp.CacheControl.Type = "mutated"
	cp.Input[2] = 'X'
	cp.Content[0].Text = "changed"

	if orig.CacheControl.Type != "ephemeral" {
		t.Fatalf("CacheControl mutated across Clone: %+v", orig.CacheControl)
	}
	if string(orig.Input) != `{"k":"v"}` {
		t.Fatalf("Input mutated across Clone: %s", string(orig.Input))
	}
	if orig.Content[0].Text != "line1" {
		t.Fatalf("nested Content mutated across Clone: %+v", orig.Content)
	}
}

func TestMessageUsageAndCostBreakdown(t *testing.T) {
	m := ir.Message{
		ID:   "m1",
		Role: ir.RoleAssistant,
		Content: []ir.ContentBlock{
			ir.ThinkingBlock("reasoning", "sig_1"),
			{Type: ir.BlockRedactedThinking, Data: "enc_blob"},
			ir.TextBlock("hello"),
			ir.ToolUse("t1", "Read", nil),
			ir.TextBlock("world"),
		},
	}
	if m.PlainText() != "hello\nworld" {
		t.Fatalf("unexpected PlainText: %q", m.PlainText())
	}
	if len(m.ToolUseBlocks()) != 1 || string(m.ToolUseBlocks()[0].Input) != "{}" {
		t.Fatalf("unexpected ToolUseBlocks: %+v", m.ToolUseBlocks())
	}
	mCopy := m.Clone()
	mCopy.Content[0].Thinking = "mut"
	if m.Content[0].Thinking != "reasoning" {
		t.Fatal("Message.Clone did not isolate Content slice")
	}

	u1 := ir.Usage{InputTokens: 100, CacheReadInputTokens: 900, OutputTokens: 50}
	u2 := ir.Usage{InputTokens: 50, CacheCreationInputTokens: 50, OutputTokens: 10}
	sum := u1.Add(u2)
	if sum.TotalInputTokens() != 1100 {
		t.Fatalf("unexpected TotalInputTokens: %d", sum.TotalInputTokens())
	}
	if u1.CacheHitRatio() != 0.9 {
		t.Fatalf("expected 0.9 cache hit ratio, got %v", u1.CacheHitRatio())
	}

	cost := ir.ComputeCost(u1, ir.ModelPricing{
		InputPerMillion:     3.0,
		OutputPerMillion:    15.0,
		CacheReadPerMillion: 0.30,
	})
	if cost.ActualCostUSD <= 0 || cost.SavedViaCacheUSD <= 0 || cost.SavedViaRoutingUSD <= 0 || cost.TotalSavedUSD() <= 0 || cost.SavedPercent() <= 50 {
		t.Fatalf("unexpected ComputeCost breakdown: %+v", cost)
	}
}
