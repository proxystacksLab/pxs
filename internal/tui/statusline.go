package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/pkg/shell"
)

const customStatuslineMinInterval = time.Second

type statuslineModelPayload struct {
	ID string `json:"id"`
}

type statuslineWorkspacePayload struct {
	CurrentDir string `json:"current_dir"`
}

type statuslineCostPayload struct {
	TotalCostUSD float64 `json:"total_cost_usd"`
}

type statuslinePayload struct {
	SessionID      string                     `json:"session_id"`
	CWD            string                     `json:"cwd"`
	Model          statuslineModelPayload     `json:"model"`
	Workspace      statuslineWorkspacePayload `json:"workspace"`
	PermissionMode string                     `json:"permission_mode"`
	Cost           statuslineCostPayload      `json:"cost"`
}

type statuslineCacheEntry struct {
	lastRun time.Time
	output  string
	lastErr bool
}

var statuslineCache = struct {
	sync.Mutex
	entries map[string]*statuslineCacheEntry
}{entries: make(map[string]*statuslineCacheEntry)}

func buildStatuslinePayload(se *engine.SessionEngine, modelID string) statuslinePayload {
	_, cost := se.Totals()
	permissionMode := string(se.Policy.Mode())
	return statuslinePayload{
		SessionID:      se.SessionID(),
		CWD:            se.Cfg.WorkDir,
		Model:          statuslineModelPayload{ID: modelID},
		Workspace:      statuslineWorkspacePayload{CurrentDir: se.Cfg.WorkDir},
		PermissionMode: permissionMode,
		Cost:           statuslineCostPayload{TotalCostUSD: cost.ActualCostUSD},
	}
}

// cachedCustomStatusLine evaluates the configured status line at most once per second.
// Successful output is cached for repaints inside that window. A failing or empty
// command silently falls back to the default footer text.
func cachedCustomStatusLine(se *engine.SessionEngine, modelID string) string {
	if se == nil || se.Cfg == nil || se.Cfg.StatusLine == nil {
		return ""
	}
	sl := se.Cfg.StatusLine
	if !strings.EqualFold(strings.TrimSpace(sl.Type), "command") || strings.TrimSpace(sl.Command) == "" {
		return ""
	}

	key := se.SessionID() + "\x00" + sl.Command
	now := time.Now()
	statuslineCache.Lock()
	entry := statuslineCache.entries[key]
	if entry == nil {
		entry = &statuslineCacheEntry{}
		statuslineCache.entries[key] = entry
	}
	if now.Sub(entry.lastRun) < customStatuslineMinInterval {
		out := entry.output
		if entry.lastErr {
			out = ""
		}
		statuslineCache.Unlock()
		return out
	}
	// Reserve this slot before running the command so concurrent repaints cannot
	// spawn a burst of status-line processes.
	entry.lastRun = now
	statuslineCache.Unlock()

	out, err := runStatuslineCommand(se, modelID)
	statuslineCache.Lock()
	entry.lastErr = err != nil || out == ""
	if err == nil {
		entry.output = out
	}
	cached := entry.output
	if entry.lastErr {
		cached = ""
	}
	statuslineCache.Unlock()
	return cached
}

func runStatuslineCommand(se *engine.SessionEngine, modelID string) (string, error) {
	payload, err := json.Marshal(buildStatuslinePayload(se, modelID))
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	shellBin, shellArgsFor, _ := shell.Resolve()
	cmd := exec.CommandContext(ctx, shellBin, shellArgsFor(se.Cfg.StatusLine.Command)...)
	cmd.Dir = se.Cfg.WorkDir
	cmd.Stdin = bytes.NewReader(payload)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return firstStatuslineOutputLine(stdout.String()), nil
}

func firstStatuslineOutputLine(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	line = strings.TrimRight(line, "\r")
	return strings.TrimSpace(line)
}

func resetStatuslineCacheForTest() {
	statuslineCache.Lock()
	statuslineCache.entries = make(map[string]*statuslineCacheEntry)
	statuslineCache.Unlock()
}

func rewindStatuslineCacheForTest(se *engine.SessionEngine, d time.Duration) {
	if se == nil || se.Cfg == nil || se.Cfg.StatusLine == nil {
		return
	}
	key := se.SessionID() + "\x00" + se.Cfg.StatusLine.Command
	statuslineCache.Lock()
	if entry := statuslineCache.entries[key]; entry != nil {
		entry.lastRun = entry.lastRun.Add(-d)
	}
	statuslineCache.Unlock()
}
