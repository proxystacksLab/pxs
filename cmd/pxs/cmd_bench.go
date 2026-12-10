package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
	"github.com/proxystacksLab/pxs/internal/provider"
)

type benchRow struct {
	Model        string
	TTFT         time.Duration
	TotalDur     time.Duration
	OutTokens    int
	TPS          float64
	ToolCallPass *bool
	CostPer1K    float64
	Err          error
}

// runBench implements `pxs bench` — running concurrent live coding micro-benchmarks
// (TTFT, throughput, and ToolCall accuracy) across ProxyStacks's multi-model catalog.
func runBench(cfg *config.Config, args []string) int {
	checkTools := true
	models := []string{
		cfg.Slots.Fast,
		cfg.Slots.Main,
		cfg.Slots.Plan,
	}

	var custom []string
	for _, a := range args {
		if a == "--no-tools" {
			checkTools = false
			continue
		}
		for _, m := range strings.Split(a, ",") {
			if strings.TrimSpace(m) != "" {
				custom = append(custom, strings.TrimSpace(m))
			}
		}
	}
	if len(custom) > 0 {
		models = custom
	}
	models = dedupeStrings(models)

	if cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, "No ProxyStacks API key configured. Run `pxs login --key <sk-...>` first.")
		return 1
	}

	fmt.Printf("\x1b[1;36m⚡ ProxyStacks Coding Latency, Throughput & ToolCall Arena (%s)\x1b[0m\n", cfg.BaseURL)
	fmt.Printf("   Benchmarking %d model(s) concurrently...\n\n", len(models))

	router := provider.NewRouter(cfg)
	prompt := "Write a thread-safe generic ring buffer in Go with Push and Pop methods in ~35 lines of code. No prose."

	readSpec := provider.ToolSpec{
		Name:        "Read",
		Description: "Read a file from the workspace",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}`),
	}

	var (
		mu   sync.Mutex
		rows []benchRow
		wg   sync.WaitGroup
	)

	for _, m := range models {
		wg.Add(1)
		go func(modelName string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			start := time.Now()
			var ttft time.Duration
			gotFirst := false

			resp, _, err := router.StreamChat(ctx, provider.ChatRequest{
				SessionID:    uuidv7.New(),
				Model:        modelName,
				SystemStatic: "You are a concise Go systems programmer.",
				Messages:     []ir.Message{ir.NewUserText(uuidv7.New(), prompt)},
				MaxTokens:    512,
			}, provider.StreamCallbacks{
				OnTextDelta: func(string) {
					if !gotFirst {
						gotFirst = true
						ttft = time.Since(start)
					}
				},
				OnThinkingDelta: func(string) {
					if !gotFirst {
						gotFirst = true
						ttft = time.Since(start)
					}
				},
			})

			totalDur := time.Since(start)
			prof := router.ProfileForModel(modelName)
			outTok := resp.Usage.OutputTokens
			if outTok == 0 && len(resp.PlainText()) > 0 {
				outTok = len(resp.PlainText()) / 4
			}
			genWindow := totalDur - ttft
			if genWindow <= 0 {
				genWindow = totalDur
			}
			var tps float64
			if genWindow > 0 {
				tps = float64(outTok) / genWindow.Seconds()
			}
			cost1k := prof.Pricing.OutputPerMillion / 1000.0

			var toolOK *bool
			if err == nil && checkTools {
				tCtx, tCancel := context.WithTimeout(ctx, 20*time.Second)
				tResp, _, tErr := router.StreamChat(tCtx, provider.ChatRequest{
					SessionID:    uuidv7.New(),
					Model:        modelName,
					SystemStatic: "Call tools accurately when instructed.",
					Tools:        []provider.ToolSpec{readSpec},
					Messages:     []ir.Message{ir.NewUserText(uuidv7.New(), "Call the Read tool on file_path 'go.mod'. Do not write text.")},
					MaxTokens:    128,
				}, provider.StreamCallbacks{})
				tCancel()
				ok := tErr == nil && len(tResp.ToolUseBlocks()) > 0 && tResp.ToolUseBlocks()[0].Name == "Read"
				toolOK = &ok
			}

			mu.Lock()
			rows = append(rows, benchRow{
				Model:        modelName,
				TTFT:         ttft,
				TotalDur:     totalDur,
				OutTokens:    outTok,
				TPS:          tps,
				ToolCallPass: toolOK,
				CostPer1K:    cost1k,
				Err:          err,
			})
			mu.Unlock()
		}(m)
	}
	wg.Wait()

	sort.Slice(rows, func(i, j int) bool {
		if (rows[i].Err == nil) != (rows[j].Err == nil) {
			return rows[i].Err == nil
		}
		return rows[i].TPS > rows[j].TPS
	})

	fmt.Println("┌─────────────────────────────┬───────────┬────────────┬──────────────┬───────────┬────────────────┐")
	fmt.Println("│ Model                       │ TTFT      │ Speed      │ Output       │ ToolCall  │ $/1K Out Toks  │")
	fmt.Println("├─────────────────────────────┼───────────┼────────────┼──────────────┼───────────┼────────────────┤")
	for _, r := range rows {
		name := r.Model
		if len(name) > 27 {
			name = name[:24] + "..."
		}
		if r.Err != nil {
			errShort := r.Err.Error()
			if len(errShort) > 60 {
				errShort = errShort[:57] + "..."
			}
			fmt.Printf("│ %-27s │ \x1b[31m%-66s\x1b[0m │\n", name, errShort)
			continue
		}
		tcLabel := "—        "
		if r.ToolCallPass != nil {
			if *r.ToolCallPass {
				tcLabel = "\x1b[32m✓ PASS\x1b[0m   "
			} else {
				tcLabel = "\x1b[31m✗ FAIL\x1b[0m   "
			}
		}
		fmt.Printf("│ %-27s │ %7dms │ %6.1f t/s │ %7d toks │ %s │ $%-13.4f │\n",
			name,
			r.TTFT.Milliseconds(),
			r.TPS,
			r.OutTokens,
			tcLabel,
			r.CostPer1K,
		)
	}
	fmt.Println("└─────────────────────────────┴───────────┴────────────┴──────────────┴───────────┴────────────────┘")
	fmt.Printf("\x1b[2mPowered by %s — Unified Multi-Model Coding Token Gateway\x1b[0m\n", cfg.BaseURL)
	return 0
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
