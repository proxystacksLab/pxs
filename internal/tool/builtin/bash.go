package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/pkg/shell"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type BashTool struct {
	EnableSandbox bool
	// Shells enables `run_in_background` execution; nil disables background mode.
	Shells *ShellManager
}

func (BashTool) Name() string { return "Bash" }
func (BashTool) Description() string {
	desc := "Execute a shell command in the workspace with process-group isolation and timeout protection. " +
		"Set run_in_background=true for long-running servers or watchers, then read output with BashOutput and stop with KillShell."
	if runtime.GOOS == "windows" {
		_, _, kind := ResolveShell()
		desc += " (Windows: running via " + shell.KindLabel(kind) + ")"
	}
	return desc
}
func (BashTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"command": {"type": "string", "description": "Shell command to execute"},
			"description": {"type": "string", "description": "Concise 3-8 word summary of what the command does"},
			"timeout_ms": {"type": "integer", "description": "Timeout in milliseconds (default 120000, max 600000)"},
			"run_in_background": {"type": "boolean", "description": "Run in the background and return immediately with a shell ID (use BashOutput to read output)"}
		},
		"required": ["command"]
	}`)
}

func (BashTool) IsConcurrencySafe(input json.RawMessage) bool {
	var a struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(input, &a) != nil {
		return false
	}
	return permission.IsShellReadOnly(a.Command)
}

func (b BashTool) IsMutating(input json.RawMessage) bool {
	return !b.IsConcurrencySafe(input)
}

func (BashTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (BashTool) Summarize(input json.RawMessage) string {
	var a struct {
		Command         string `json:"command"`
		Description     string `json:"description"`
		RunInBackground bool   `json:"run_in_background"`
	}
	_ = json.Unmarshal(input, &a)
	cmd := strings.TrimSpace(a.Command)
	if len(cmd) > 72 {
		cmd = cmd[:69] + "..."
	}
	suffix := ""
	if a.RunInBackground {
		suffix = " [background]"
	}
	if a.Description != "" {
		return fmt.Sprintf("Bash(%s: %s)%s", a.Description, cmd, suffix)
	}
	return fmt.Sprintf("Bash(%s)%s", cmd, suffix)
}

func shellBinary() string {
	bin, _, _ := ResolveShell()
	return bin
}

func shellEnv() []string {
	return append(os.Environ(),
		"PAGER=cat",
		"GIT_PAGER=cat",
		"GIT_TERMINAL_PROMPT=0",
		"DEBIAN_FRONTEND=noninteractive",
		"CI=1",
	)
}

func truncateBashOutput(out string) string {
	const maxBytes = 64 * 1024
	if len(out) <= maxBytes {
		return out
	}
	half := maxBytes / 2
	return out[:half] + fmt.Sprintf("\n\n... [%d bytes middle output elided] ...\n\n", len(out)-maxBytes) + out[len(out)-half:]
}

func clientTerminalResult(out string, exitCode int, runErr error, ctx context.Context, timeout time.Duration) tool.Result {
	out = truncateBashOutput(out)
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return tool.Result{Output: out + "\n[Command aborted by user]", IsError: true}
		}
		if errors.Is(runErr, context.DeadlineExceeded) {
			return tool.Result{
				Output:  fmt.Sprintf("%s\n[Command timed out after %s; process group killed]", out, timeout),
				IsError: true,
			}
		}
		if strings.TrimSpace(out) == "" {
			out = runErr.Error()
		}
		return tool.Result{Output: strings.TrimRight(out, "\n"), IsError: true}
	}

	if exitCode != 0 {
		if strings.TrimSpace(out) == "" {
			out = fmt.Sprintf("exit code %d", exitCode)
		}
		return tool.Result{
			Output:  fmt.Sprintf("%s\n[exit code %d]", strings.TrimRight(out, "\n"), exitCode),
			IsError: true,
		}
	}
	if strings.TrimSpace(out) == "" {
		out = "(command completed with exit code 0 and no output)"
	}
	return tool.Result{Output: out}
}

func (b BashTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		Command         string `json:"command"`
		TimeoutMS       int    `json:"timeout_ms"`
		RunInBackground bool   `json:"run_in_background"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Command) == "" {
		return tool.Result{Output: "Error: command is required", IsError: true}
	}

	sandboxOn := b.EnableSandbox || os.Getenv("PXS_SANDBOX") == "1"
	shellBin, shellArgsFor, _ := ResolveShell()
	bin, args := permission.WrapSandbox(callCtx.WorkDir, shellBin, a.Command, sandboxOn, shellArgsFor)

	if a.RunInBackground {
		if b.Shells == nil {
			return tool.Result{Output: "Error: background execution is unavailable in this context", IsError: true}
		}
		id, err := b.Shells.Start(callCtx.WorkDir, bin, args, a.Command)
		if err != nil {
			return tool.Result{Output: fmt.Sprintf("Failed starting background shell: %v", err), IsError: true}
		}
		return tool.Result{Output: fmt.Sprintf(
			"Command running in background with ID: %s. Use BashOutput(bash_id=%q) to read its output and KillShell(shell_id=%q) to stop it. You will be notified when it finishes.",
			id, id, id)}
	}

	timeout := time.Duration(a.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}

	if clientTerminal, ok := callCtx.FS.(tool.ClientTerminal); ok && !sandboxOn {
		out, exitCode, runErr := clientTerminal.RunCommand(ctx, a.Command, callCtx.WorkDir, timeout)
		return clientTerminalResult(out, exitCode, runErr, ctx, timeout)
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(bin, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = callCtx.WorkDir
	cmd.Env = shellEnv()
	// Place child in its own process group so timeouts kill all spawned grandchildren cleanly!
	configureProcGroup(cmd)

	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined

	if err := cmd.Start(); err != nil {
		return tool.Result{Output: fmt.Sprintf("Failed starting shell: %v", err), IsError: true}
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-doneCh:
	case <-runCtx.Done():
		timedOut = true
		killProcGroup(cmd)
		waitErr = <-doneCh
	}

	out := truncateBashOutput(combined.String())

	if timedOut {
		if ctx.Err() != nil {
			return tool.Result{Output: out + "\n[Command aborted by user]", IsError: true}
		}
		return tool.Result{
			Output:  fmt.Sprintf("%s\n[Command timed out after %s; process group killed]", out, timeout),
			IsError: true,
		}
	}

	if waitErr != nil {
		exitCode := 1
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
		if strings.TrimSpace(out) == "" {
			out = waitErr.Error()
		}
		return tool.Result{
			Output:  fmt.Sprintf("%s\n[exit code %d]", strings.TrimRight(out, "\n"), exitCode),
			IsError: true,
		}
	}

	if strings.TrimSpace(out) == "" {
		out = "(command completed with exit code 0 and no output)"
	}
	return tool.Result{Output: out}
}
