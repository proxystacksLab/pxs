package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const acpTerminalOutputByteLimit = 1024 * 1024

var errClientTerminalUnsupported = errors.New("ACP client terminal capability is not enabled")

type acpTerminalExitStatus struct {
	ExitCode *int    `json:"exitCode"`
	Signal   *string `json:"signal"`
}

type acpTerminalOutput struct {
	Output     string                 `json:"output"`
	Truncated  bool                   `json:"truncated"`
	ExitStatus *acpTerminalExitStatus `json:"exitStatus"`
}

// RunCommand executes one foreground shell command through the embedding ACP
// client's terminal lifecycle. The command string is intentionally passed as
// terminal/create's command with no args; ACP clients run it with their shell.
func (f *acpClientFS) RunCommand(ctx context.Context, command, cwd string, timeout time.Duration) (string, int, error) {
	if f == nil || f.server == nil {
		return "", 1, errors.New("ACP client terminal is unavailable")
	}
	if !f.terminalEnabled {
		return "", 1, errClientTerminalUnsupported
	}
	if strings.TrimSpace(command) == "" {
		return "", 1, errors.New("command is required")
	}
	if cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil {
			cwd = abs
		}
	}

	createParams := map[string]any{
		"sessionId":       f.sessionID,
		"command":         command,
		"outputByteLimit": acpTerminalOutputByteLimit,
	}
	if cwd != "" {
		createParams["cwd"] = cwd
	}
	raw, err := f.server.callClient(ctx, "terminal/create", createParams)
	if err != nil {
		return "", 1, fmt.Errorf("terminal/create failed: %w", err)
	}
	var created struct {
		TerminalID string `json:"terminalId"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return "", 1, fmt.Errorf("invalid terminal/create response: %w", err)
	}
	terminalID := strings.TrimSpace(created.TerminalID)
	if terminalID == "" {
		return "", 1, errors.New("terminal/create response missing terminalId")
	}
	defer f.releaseTerminal(terminalID)

	waitCtx := ctx
	cancel := context.CancelFunc(func() {})
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	waitRaw, waitErr := f.server.callClient(waitCtx, "terminal/wait_for_exit", map[string]any{
		"sessionId":  f.sessionID,
		"terminalId": terminalID,
	})
	cancel()

	if waitErr != nil {
		if errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) {
			f.killTerminal(terminalID)
			output, _ := f.terminalOutput(terminalID)
			return output.Output, -1, waitErr
		}
		return "", -1, fmt.Errorf("terminal/wait_for_exit failed: %w", waitErr)
	}

	var waitStatus acpTerminalExitStatus
	if err := json.Unmarshal(waitRaw, &waitStatus); err != nil {
		return "", -1, fmt.Errorf("invalid terminal/wait_for_exit response: %w", err)
	}
	exitCode := -1
	if waitStatus.ExitCode != nil {
		exitCode = *waitStatus.ExitCode
	}

	output, err := f.terminalOutput(terminalID)
	if exitCode == -1 && output.ExitStatus != nil && output.ExitStatus.ExitCode != nil {
		exitCode = *output.ExitStatus.ExitCode
	}
	if err != nil {
		return output.Output, exitCode, fmt.Errorf("terminal/output failed: %w", err)
	}
	return output.Output, exitCode, nil
}

func (f *acpClientFS) terminalOutput(terminalID string) (acpTerminalOutput, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := f.server.callClient(ctx, "terminal/output", map[string]any{
		"sessionId":  f.sessionID,
		"terminalId": terminalID,
	})
	if err != nil {
		return acpTerminalOutput{}, err
	}
	var resp acpTerminalOutput
	if err := json.Unmarshal(raw, &resp); err != nil {
		return acpTerminalOutput{}, fmt.Errorf("invalid terminal/output response: %w", err)
	}
	return resp, nil
}

func (f *acpClientFS) killTerminal(terminalID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = f.server.callClient(ctx, "terminal/kill", map[string]any{
		"sessionId":  f.sessionID,
		"terminalId": terminalID,
	})
}

func (f *acpClientFS) releaseTerminal(terminalID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = f.server.callClient(ctx, "terminal/release", map[string]any{
		"sessionId":  f.sessionID,
		"terminalId": terminalID,
	})
}
