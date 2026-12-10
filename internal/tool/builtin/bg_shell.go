package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/tool"
)

const maxBackgroundBufferBytes = 1 << 20

// ShellStatus describes the lifecycle state of a background shell.
type ShellStatus string

const (
	ShellRunning   ShellStatus = "running"
	ShellCompleted ShellStatus = "completed"
	ShellFailed    ShellStatus = "failed"
	ShellKilled    ShellStatus = "killed"
)

// ShellInfo is a point-in-time snapshot of a background shell.
type ShellInfo struct {
	ID        string
	Command   string
	Status    ShellStatus
	ExitCode  int
	StartedAt time.Time
}

type bgShell struct {
	id        string
	command   string
	cmd       *exec.Cmd
	startedAt time.Time
	done      chan struct{}

	mu         sync.Mutex
	buf        []byte
	dropped    int
	readOffset int
	exitCode   int
	killed     bool
	notified   bool
}

func (s *bgShell) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	if over := len(s.buf) - maxBackgroundBufferBytes; over > 0 {
		s.buf = append([]byte(nil), s.buf[over:]...)
		s.dropped += over
	}
	return len(p), nil
}

func (s *bgShell) statusLocked() ShellStatus {
	select {
	case <-s.done:
		if s.killed {
			return ShellKilled
		}
		if s.exitCode == 0 {
			return ShellCompleted
		}
		return ShellFailed
	default:
		return ShellRunning
	}
}

// ShellManager owns background shells started via Bash(run_in_background=true).
type ShellManager struct {
	mu     sync.Mutex
	seq    int
	shells map[string]*bgShell
	order  []string
}

func NewShellManager() *ShellManager {
	return &ShellManager{shells: make(map[string]*bgShell)}
}

// Start launches bin/args in its own process group and captures combined output.
func (m *ShellManager) Start(workDir, bin string, args []string, command string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = workDir
	cmd.Env = shellEnv()
	configureProcGroup(cmd)

	s := &bgShell{command: command, cmd: cmd, startedAt: time.Now(), done: make(chan struct{})}
	cmd.Stdout = s
	cmd.Stderr = s
	if err := cmd.Start(); err != nil {
		return "", err
	}

	m.mu.Lock()
	m.seq++
	s.id = fmt.Sprintf("bash_%d", m.seq)
	m.shells[s.id] = s
	m.order = append(m.order, s.id)
	id := s.id
	m.mu.Unlock()

	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			code = 1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			}
		}
		s.mu.Lock()
		s.exitCode = code
		s.mu.Unlock()
		close(s.done)
	}()
	return id, nil
}

func (m *ShellManager) get(id string) (*bgShell, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.shells[strings.TrimSpace(id)]
	return s, ok
}

// ReadNew returns output produced since the previous read, optionally filtered by a regex.
func (m *ShellManager) ReadNew(id, filter string) (ShellStatus, int, string, error) {
	s, ok := m.get(id)
	if !ok {
		return "", 0, "", fmt.Errorf("unknown background shell %q", id)
	}
	var re *regexp.Regexp
	if strings.TrimSpace(filter) != "" {
		var err error
		if re, err = regexp.Compile(filter); err != nil {
			return "", 0, "", fmt.Errorf("invalid filter regex: %w", err)
		}
	}

	s.mu.Lock()
	start := s.readOffset - s.dropped
	if start < 0 {
		start = 0
	}
	if start > len(s.buf) {
		start = len(s.buf)
	}
	chunk := string(s.buf[start:])
	s.readOffset = s.dropped + len(s.buf)
	st := s.statusLocked()
	code := s.exitCode
	s.mu.Unlock()

	if re != nil {
		var kept []string
		for _, line := range strings.Split(chunk, "\n") {
			if re.MatchString(line) {
				kept = append(kept, line)
			}
		}
		chunk = strings.Join(kept, "\n")
	}
	return st, code, chunk, nil
}

// Kill terminates a running background shell's whole process group.
func (m *ShellManager) Kill(id string) error {
	s, ok := m.get(id)
	if !ok {
		return fmt.Errorf("unknown background shell %q", id)
	}
	select {
	case <-s.done:
		return fmt.Errorf("background shell %s has already finished", s.id)
	default:
	}
	s.mu.Lock()
	s.killed = true
	s.notified = true
	s.mu.Unlock()
	killProcGroup(s.cmd)
	select {
	case <-s.done:
		return nil
	case <-time.After(3 * time.Second):
		return fmt.Errorf("timed out waiting for background shell %s to exit", s.id)
	}
}

// List returns snapshots of all background shells in start order.
func (m *ShellManager) List() []ShellInfo {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()

	out := make([]ShellInfo, 0, len(ids))
	for _, id := range ids {
		s, ok := m.get(id)
		if !ok {
			continue
		}
		s.mu.Lock()
		out = append(out, ShellInfo{
			ID:        s.id,
			Command:   s.command,
			Status:    s.statusLocked(),
			ExitCode:  s.exitCode,
			StartedAt: s.startedAt,
		})
		s.mu.Unlock()
	}
	return out
}

// DrainCompletions returns one-time notices for shells that finished since the last call.
func (m *ShellManager) DrainCompletions() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()

	var notices []string
	for _, id := range ids {
		s, ok := m.get(id)
		if !ok {
			continue
		}
		s.mu.Lock()
		st := s.statusLocked()
		if st != ShellRunning && !s.notified {
			s.notified = true
			cmdPreview := s.command
			if len(cmdPreview) > 80 {
				cmdPreview = cmdPreview[:77] + "..."
			}
			notices = append(notices, fmt.Sprintf(
				"<background-shell-update>\nBackground shell %s (%s) %s with exit code %d. Use BashOutput(bash_id=%q) to read its remaining output.\n</background-shell-update>",
				s.id, cmdPreview, st, s.exitCode, s.id))
		}
		s.mu.Unlock()
	}
	return notices
}

// CloseAll kills every still-running background shell (called on session shutdown).
func (m *ShellManager) CloseAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	shells := make([]*bgShell, 0, len(m.shells))
	for _, s := range m.shells {
		shells = append(shells, s)
	}
	m.mu.Unlock()
	for _, s := range shells {
		select {
		case <-s.done:
			continue
		default:
		}
		s.mu.Lock()
		s.killed = true
		s.notified = true
		s.mu.Unlock()
		killProcGroup(s.cmd)
		select {
		case <-s.done:
		case <-time.After(time.Second):
		}
	}
}

// BashOutputTool reads incremental output from a background shell.
type BashOutputTool struct {
	Shells *ShellManager
}

func (*BashOutputTool) Name() string { return "BashOutput" }
func (*BashOutputTool) Description() string {
	return "Read new output (since the last read) and status from a background shell started with Bash(run_in_background=true)."
}
func (*BashOutputTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"bash_id": {"type": "string", "description": "ID of the background shell (e.g. bash_1)"},
			"filter": {"type": "string", "description": "Optional regex; only matching output lines are returned"}
		},
		"required": ["bash_id"]
	}`)
}
func (*BashOutputTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (*BashOutputTool) IsMutating(json.RawMessage) bool                      { return false }
func (*BashOutputTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (*BashOutputTool) Summarize(input json.RawMessage) string {
	var a struct {
		BashID string `json:"bash_id"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("BashOutput(%s)", a.BashID)
}

func (t *BashOutputTool) Execute(_ context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		BashID string `json:"bash_id"`
		Filter string `json:"filter"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.BashID) == "" {
		return tool.Result{Output: "Error: bash_id is required", IsError: true}
	}
	st, code, out, err := t.Shells.ReadNew(a.BashID, a.Filter)
	if err != nil {
		return tool.Result{Output: "Error: " + err.Error(), IsError: true}
	}
	const maxOut = 30_000
	if len(out) > maxOut {
		out = fmt.Sprintf("... [%d earlier bytes truncated] ...\n", len(out)-maxOut) + out[len(out)-maxOut:]
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Status: %s", st)
	if st != ShellRunning {
		fmt.Fprintf(&sb, " (exit code %d)", code)
	}
	sb.WriteString("\n")
	if strings.TrimSpace(out) == "" {
		sb.WriteString("(no new output)")
	} else {
		sb.WriteString(strings.TrimRight(out, "\n"))
	}
	return tool.Result{Output: sb.String()}
}

// KillShellTool terminates a background shell.
type KillShellTool struct {
	Shells *ShellManager
}

func (*KillShellTool) Name() string { return "KillShell" }
func (*KillShellTool) Description() string {
	return "Kill a running background shell (and its child processes) by ID."
}
func (*KillShellTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"shell_id": {"type": "string", "description": "ID of the background shell to kill (e.g. bash_1)"}
		},
		"required": ["shell_id"]
	}`)
}
func (*KillShellTool) IsConcurrencySafe(json.RawMessage) bool               { return false }
func (*KillShellTool) IsMutating(json.RawMessage) bool                      { return false }
func (*KillShellTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }
func (*KillShellTool) Summarize(input json.RawMessage) string {
	var a struct {
		ShellID string `json:"shell_id"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("KillShell(%s)", a.ShellID)
}

func (t *KillShellTool) Execute(_ context.Context, _ tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		ShellID string `json:"shell_id"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.ShellID) == "" {
		return tool.Result{Output: "Error: shell_id is required", IsError: true}
	}
	if err := t.Shells.Kill(a.ShellID); err != nil {
		return tool.Result{Output: "Error: " + err.Error(), IsError: true}
	}
	return tool.Result{Output: fmt.Sprintf("Killed background shell %s.", strings.TrimSpace(a.ShellID))}
}
