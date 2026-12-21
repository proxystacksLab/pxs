package tool_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

type mockTimedTool struct {
	name  string
	safe  bool
	dur   time.Duration
	onRun func()
}

func (m mockTimedTool) Name() string                                         { return m.name }
func (m mockTimedTool) Description() string                                  { return m.name }
func (m mockTimedTool) InputSchema() json.RawMessage                         { return json.RawMessage(`{"type":"object"}`) }
func (m mockTimedTool) IsConcurrencySafe(json.RawMessage) bool               { return m.safe }
func (m mockTimedTool) IsMutating(json.RawMessage) bool                      { return !m.safe }
func (m mockTimedTool) Summarize(json.RawMessage) string                     { return m.name }
func (m mockTimedTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (m mockTimedTool) Execute(context.Context, tool.CallContext, json.RawMessage) tool.Result {
	time.Sleep(m.dur)
	if m.onRun != nil {
		m.onRun()
	}
	return tool.Result{Output: "ok:" + m.name}
}

func TestStreamingExecutorParallelReadsAndMutatingBarrier(t *testing.T) {
	var (
		mu    sync.Mutex
		order []string
	)
	record := func(tag string) {
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
	}

	readTool := mockTimedTool{
		name:  "SlowRead",
		safe:  true,
		dur:   70 * time.Millisecond,
		onRun: func() { record("read_done") },
	}
	writeTool := mockTimedTool{
		name:  "ExclusiveWrite",
		safe:  false,
		dur:   15 * time.Millisecond,
		onRun: func() { record("write_done") },
	}

	reg := tool.NewRegistry(readTool, writeTool)
	pol := permission.NewPolicy(config.PermYolo, t.TempDir())
	exec := tool.NewStreamingExecutor(context.Background(), reg, pol, nil, tool.CallContext{}, nil, nil)

	start := time.Now()
	exec.Submit(ir.ToolUse("c1", "SlowRead", nil))
	exec.Submit(ir.ToolUse("c2", "SlowRead", nil))
	exec.Submit(ir.ToolUse("c3", "ExclusiveWrite", nil))
	results := exec.WaitAll()
	elapsed := time.Since(start)

	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	// Two 70ms reads in parallel + 15ms write should finish well under 140ms sequential!
	if elapsed >= 145*time.Millisecond {
		t.Fatalf("expected SlowRead tools to run concurrently (<145ms), took %v", elapsed)
	}
	// Barrier invariant: both reads MUST finish before ExclusiveWrite runs!
	if len(order) != 3 || order[0] != "read_done" || order[1] != "read_done" || order[2] != "write_done" {
		t.Fatalf("RWMutex barrier violated! execution completion order: %v", order)
	}
}

func TestReadBeforeEditAndApplyPatchV4A(t *testing.T) {
	workDir := t.TempDir()
	tracker := tool.NewFileStateTracker()
	cctx := tool.CallContext{WorkDir: workDir, Tracker: tracker}

	fPath := filepath.Join(workDir, "service.go")
	_ = os.WriteFile(fPath, []byte("package svc\n\nfunc Port() int {\n\treturn 8080\n}\n"), 0o644)

	edit := builtin.EditTool{}
	read := builtin.ReadTool{}

	// 1. Edit before Read must fail cleanly!
	editInput, _ := json.Marshal(map[string]any{
		"file_path":  "service.go",
		"old_string": "return 8080",
		"new_string": "return 9090",
	})
	res1 := edit.Execute(context.Background(), cctx, editInput)
	if !res1.IsError || !strings.Contains(res1.Output, "Read") {
		t.Fatalf("expected Read-Before-Edit guard error, got: %+v", res1)
	}

	// 2. Read file, then Edit succeeds and generates Myers diff!
	readInput, _ := json.Marshal(map[string]any{"file_path": "service.go"})
	if rRes := read.Execute(context.Background(), cctx, readInput); rRes.IsError {
		t.Fatalf("Read failed: %s", rRes.Output)
	}
	res2 := edit.Execute(context.Background(), cctx, editInput)
	if res2.IsError || !strings.Contains(res2.Diff, "+	return 9090") {
		t.Fatalf("Edit after Read failed: %+v", res2)
	}

	// 3. ApplyPatch V4A multi-file Add + Update + Delete
	patchText := `*** Begin Patch
*** Add File: added.txt
+hello proxystacks
*** Update File: service.go
@@
 func Port() int {
-	return 9090
+	return 7070
 }
*** End Patch`
	patchInput, _ := json.Marshal(map[string]string{"patch": patchText})
	ap := builtin.ApplyPatchTool{}
	pRes := ap.Execute(context.Background(), cctx, patchInput)
	if pRes.IsError {
		t.Fatalf("ApplyPatch failed: %s", pRes.Output)
	}
	addedBytes, err := os.ReadFile(filepath.Join(workDir, "added.txt"))
	if err != nil || string(addedBytes) != "hello proxystacks\n" {
		t.Fatalf("unexpected added.txt content: %q (err=%v)", string(addedBytes), err)
	}
	svcBytes, _ := os.ReadFile(fPath)
	if !strings.Contains(string(svcBytes), "return 7070") {
		t.Fatalf("service.go not updated by ApplyPatch: %s", string(svcBytes))
	}

	// 4. ExtraIndex CJK + camelCase search & activation
	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	idx.Add(mockTimedTool{name: "mcp__feishu__sendCardMessage", safe: true})
	searchTool := &tool.SearchExtraToolsTool{Index: idx}
	sInput, _ := json.Marshal(map[string]string{"query": "feishu card"})
	sOut := searchTool.Execute(context.Background(), cctx, sInput)
	if sOut.IsError || !strings.Contains(sOut.Output, "mcp__feishu__sendCardMessage") {
		t.Fatalf("ExtraIndex search failed: %+v", sOut)
	}
	if len(reg.ActiveSpecs(false)) != 1 {
		t.Fatalf("expected activated extra tool in ActiveSpecs")
	}
}

func TestRegistryActiveSpecsDeterministicOrder(t *testing.T) {
	reg := tool.NewRegistry(mockTimedTool{name: "Read", safe: true})
	names := []string{
		"mcp__z__zebra",
		"mcp__a__alpha",
		"mcp__m__middle",
		"mcp__b__beta",
		"mcp__k__kappa",
	}
	for _, n := range names {
		reg.RegisterExtra(mockTimedTool{name: n, safe: true})
		if !reg.ActivateExtra(n) {
			t.Fatalf("failed activating %s", n)
		}
	}

	first := reg.ActiveSpecs(false)
	if len(first) != 6 {
		t.Fatalf("expected 6 active specs, got %d", len(first))
	}
	want := []string{"Read", "mcp__a__alpha", "mcp__b__beta", "mcp__k__kappa", "mcp__m__middle", "mcp__z__zebra"}
	for i, w := range want {
		if first[i].Name != w {
			t.Fatalf("spec[%d] = %q, want %q", i, first[i].Name, w)
		}
	}
	for iter := 0; iter < 20; iter++ {
		got := reg.ActiveSpecs(false)
		for i := range want {
			if got[i].Name != want[i] {
				t.Fatalf("iter %d: spec[%d] = %q, want %q", iter, i, got[i].Name, want[i])
			}
		}
	}
}

func TestRegistryDisableAndApplyPatchProfileFiltering(t *testing.T) {
	reg := tool.NewRegistry(
		mockTimedTool{name: "Read", safe: true},
		mockTimedTool{name: "Edit"},
		mockTimedTool{name: "MultiEdit"},
		mockTimedTool{name: "ApplyPatch"},
		mockTimedTool{name: "Bash"},
	)
	reg.Disable("Bash")
	names := func(useApplyPatch bool) string {
		var out []string
		for _, s := range reg.ActiveSpecs(useApplyPatch) {
			out = append(out, s.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(false); got != "Read,Edit,MultiEdit" {
		t.Fatalf("unexpected specs without ApplyPatch: %s", got)
	}
	if got := names(true); got != "Read,ApplyPatch" {
		t.Fatalf("unexpected specs with ApplyPatch profile: %s", got)
	}
	if _, ok := reg.Lookup("Bash"); ok {
		t.Fatal("disabled tool must not be resolvable")
	}
}

func TestSearchExtraToolsDeferAndExecuteExtraTool(t *testing.T) {
	readCore := mockTimedTool{name: "Read", safe: true}
	reg := tool.NewRegistry(readCore)
	idx := tool.NewExtraIndex(reg)
	searchTool := &tool.SearchExtraToolsTool{Index: idx, DeferActivation: true}
	execProxy := &tool.ExecuteExtraTool{Registry: reg}
	reg.RegisterCore(searchTool)
	reg.RegisterCore(execProxy)

	idx.Add(mockTimedTool{name: "mcp__demo__writeIssue", safe: false})
	idx.Add(mockTimedTool{name: "mcp__demo__readIssue", safe: true})

	beforeSpecs := len(reg.ActiveSpecs(false))
	sRes := searchTool.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"query":"issue"}`))
	if sRes.IsError {
		t.Fatalf("SearchExtraTools failed: %s", sRes.Output)
	}
	if len(reg.ActiveSpecs(false)) != beforeSpecs {
		t.Fatalf("DeferActivation=true must keep ActiveSpecs stable for prompt caching (before=%d after=%d)", beforeSpecs, len(reg.ActiveSpecs(false)))
	}
	if !strings.Contains(sRes.Output, "ExecuteExtraTool") || !strings.Contains(sRes.Output, "input_schema:") {
		t.Fatalf("expected ExecuteExtraTool hint and input_schema in search output:\n%s", sRes.Output)
	}

	// Concurrency/mutation delegation
	if !execProxy.IsConcurrencySafe(json.RawMessage(`{"tool_name":"mcp__demo__readIssue","params":{}}`)) {
		t.Fatal("expected ExecuteExtraTool to delegate IsConcurrencySafe=true for read-only MCP tool")
	}
	if execProxy.IsMutating(json.RawMessage(`{"tool_name":"mcp__demo__readIssue","params":{}}`)) {
		t.Fatal("expected ExecuteExtraTool to delegate IsMutating=false for read-only MCP tool")
	}
	if execProxy.IsConcurrencySafe(json.RawMessage(`{"tool_name":"mcp__demo__writeIssue","params":{}}`)) {
		t.Fatal("expected ExecuteExtraTool to delegate IsConcurrencySafe=false for mutating MCP tool")
	}
	if !execProxy.IsMutating(json.RawMessage(`{"tool_name":"mcp__demo__writeIssue","params":{}}`)) {
		t.Fatal("expected ExecuteExtraTool to delegate IsMutating=true for mutating MCP tool")
	}

	// Core tool wrapping must be refused
	coreRes := execProxy.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"tool_name":"Read","params":{"file_path":"a.go"}}`))
	if !coreRes.IsError || !strings.Contains(coreRes.Output, "core tool") {
		t.Fatalf("expected ExecuteExtraTool to refuse core tool Read, got %+v", coreRes)
	}

	// Unknown deferred tool must error cleanly
	unkRes := execProxy.Execute(context.Background(), tool.CallContext{}, json.RawMessage(`{"tool_name":"mcp__demo__missing","params":{}}`))
	if !unkRes.IsError {
		t.Fatalf("expected error for unknown deferred tool, got %+v", unkRes)
	}

	// Mutating deferred tool is denied in Plan mode via StreamingExecutor
	pol := permission.NewPolicy(config.PermPlanOnly, t.TempDir())
	exec := tool.NewStreamingExecutor(context.Background(), reg, pol, nil, tool.CallContext{}, nil, nil)
	exec.Submit(ir.ToolUse("e1", "ExecuteExtraTool", json.RawMessage(`{"tool_name":"mcp__demo__writeIssue","params":{}}`)))
	exec.Submit(ir.ToolUse("e2", "ExecuteExtraTool", json.RawMessage(`{"tool_name":"mcp__demo__readIssue","params":{}}`)))
	results := exec.WaitAll()
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if !results[0].IsError || !strings.Contains(results[0].ResultText(), "Plan mode") {
		t.Fatalf("expected mutating deferred tool blocked in Plan mode, got %+v", results[0])
	}
	if results[1].IsError {
		t.Fatalf("expected read-only deferred tool allowed in Plan mode, got %+v", results[1])
	}
}
