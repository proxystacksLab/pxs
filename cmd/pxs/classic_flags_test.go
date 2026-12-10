package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/tool"
)

func TestClassicCLIFlagsParseAndValidation(t *testing.T) {
	base := t.TempDir()
	promptFileAbs := filepath.Join(base, "system-abs.md")
	if err := os.WriteFile(promptFileAbs, []byte("  You are a strict Go reviewer.\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	promptFileRel := filepath.Join(base, "prompts", "custom.txt")
	if err := os.MkdirAll(filepath.Dir(promptFileRel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(promptFileRel, []byte("\nRelative system prompt override\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("system-prompt and agent and tools list", func(t *testing.T) {
		cfg := &config.Config{}
		opts, err := parseCLIArgs(cfg, []string{
			"--system-prompt", "Direct system prompt",
			"--agent", "  security-reviewer  ",
			"--tools", "Bash,Read Edit",
			"--fork-session",
			"--resume", "sess_123",
			"--debug=hooks,!mcp",
			"--worktree=feat-flags",
		})
		if err != nil {
			t.Fatalf("parseCLIArgs failed: %v", err)
		}
		if cfg.SystemPromptOverride != "Direct system prompt" {
			t.Fatalf("unexpected SystemPromptOverride: %q", cfg.SystemPromptOverride)
		}
		if cfg.AgentName != "security-reviewer" {
			t.Fatalf("unexpected AgentName: %q", cfg.AgentName)
		}
		if !cfg.ToolsFilterSet || !reflect.DeepEqual(cfg.ToolsWhitelist, []string{"Bash", "Read", "Edit"}) {
			t.Fatalf("unexpected ToolsFilterSet=%v ToolsWhitelist=%#v", cfg.ToolsFilterSet, cfg.ToolsWhitelist)
		}
		if !cfg.ForkSession || opts.resumeID != "sess_123" {
			t.Fatalf("expected ForkSession with resumeID=sess_123, got ForkSession=%v resumeID=%q", cfg.ForkSession, opts.resumeID)
		}
		if !cfg.Debug || cfg.DebugFilter != "hooks,!mcp" {
			t.Fatalf("unexpected Debug=%v DebugFilter=%q", cfg.Debug, cfg.DebugFilter)
		}
		if !opts.useWorktree || opts.worktreeName != "feat-flags" {
			t.Fatalf("unexpected worktree opts: useWorktree=%v worktreeName=%q", opts.useWorktree, opts.worktreeName)
		}
	})

	t.Run("system-prompt-file absolute and relative to cwd", func(t *testing.T) {
		cfgAbs := &config.Config{}
		if _, err := parseCLIArgs(cfgAbs, []string{"--system-prompt-file", promptFileAbs}); err != nil {
			t.Fatalf("absolute --system-prompt-file failed: %v", err)
		}
		if cfgAbs.SystemPromptOverride != "You are a strict Go reviewer." {
			t.Fatalf("unexpected loaded prompt: %q", cfgAbs.SystemPromptOverride)
		}

		// Verify --system-prompt-file resolves relative to --cwd even when --cwd follows it.
		cfgRel := &config.Config{}
		if _, err := parseCLIArgs(cfgRel, []string{
			"--system-prompt-file", filepath.Join("prompts", "custom.txt"),
			"--cwd", base,
		}); err != nil {
			t.Fatalf("relative --system-prompt-file failed: %v", err)
		}
		if cfgRel.SystemPromptOverride != "Relative system prompt override" {
			t.Fatalf("unexpected relative loaded prompt: %q", cfgRel.SystemPromptOverride)
		}
	})

	t.Run("tools empty vs explicit vs default", func(t *testing.T) {
		cfg := &config.Config{}
		if _, err := parseCLIArgs(cfg, []string{"--tools", ""}); err != nil {
			t.Fatalf("--tools empty failed: %v", err)
		}
		if !cfg.ToolsFilterSet || cfg.ToolsWhitelist == nil || len(cfg.ToolsWhitelist) != 0 {
			t.Fatalf("expected empty non-nil whitelist with ToolsFilterSet=true, got set=%v list=%#v", cfg.ToolsFilterSet, cfg.ToolsWhitelist)
		}

		if _, err := parseCLIArgs(cfg, []string{"--tools", "Bash,Read"}); err != nil {
			t.Fatalf("--tools Bash,Read failed: %v", err)
		}
		if !cfg.ToolsFilterSet || !reflect.DeepEqual(cfg.ToolsWhitelist, []string{"Bash", "Read"}) {
			t.Fatalf("expected [Bash Read], got set=%v list=%#v", cfg.ToolsFilterSet, cfg.ToolsWhitelist)
		}

		if _, err := parseCLIArgs(cfg, []string{"--tools", "default"}); err != nil {
			t.Fatalf("--tools default failed: %v", err)
		}
		if cfg.ToolsFilterSet || cfg.ToolsWhitelist != nil {
			t.Fatalf("expected ToolsFilterSet=false and ToolsWhitelist=nil, got set=%v list=%#v", cfg.ToolsFilterSet, cfg.ToolsWhitelist)
		}
	})

	t.Run("debug and worktree short flags do not swallow positional prompt", func(t *testing.T) {
		cfg := &config.Config{}
		opts, err := parseCLIArgs(cfg, []string{"-d", "-w", "explain code"})
		if err != nil {
			t.Fatalf("parseCLIArgs(-d -w positional) failed: %v", err)
		}
		if !cfg.Debug || cfg.DebugFilter != "" {
			t.Fatalf("expected Debug=true with empty filter, got Debug=%v Filter=%q", cfg.Debug, cfg.DebugFilter)
		}
		if !opts.useWorktree || opts.worktreeName != "" {
			t.Fatalf("expected useWorktree=true with empty worktreeName, got %+v", opts)
		}
		if !reflect.DeepEqual(opts.positional, []string{"explain code"}) {
			t.Fatalf("expected positional prompt preserved, got %#v", opts.positional)
		}

		cfgFilter := &config.Config{}
		if _, err := parseCLIArgs(cfgFilter, []string{"--debug-filter", "api,hooks"}); err != nil {
			t.Fatalf("--debug-filter failed: %v", err)
		}
		if !cfgFilter.Debug || cfgFilter.DebugFilter != "api,hooks" {
			t.Fatalf("unexpected --debug-filter result: Debug=%v Filter=%q", cfgFilter.Debug, cfgFilter.DebugFilter)
		}
	})

	t.Run("fork-session and error validations", func(t *testing.T) {
		cfgCont := &config.Config{}
		if _, err := parseCLIArgs(cfgCont, []string{"--continue", "--fork-session"}); err != nil {
			t.Fatalf("--continue --fork-session should succeed: %v", err)
		}
		if !cfgCont.ForkSession {
			t.Fatal("expected ForkSession=true")
		}

		validUUID := "123e4567-e89b-42d3-a456-426614174000"

		_, err := parseCLIArgs(&config.Config{}, []string{"--fork-session"})
		if err == nil || err.Error() != "--fork-session requires --resume or --continue" {
			t.Fatalf("unexpected --fork-session alone error: %v", err)
		}

		_, err = parseCLIArgs(&config.Config{}, []string{"--fork-session", "--resume", "s1", "--session-id", validUUID})
		if err == nil || err.Error() != "--fork-session cannot be combined with --session-id" {
			t.Fatalf("unexpected --fork-session + --session-id error: %v", err)
		}

		_, err = parseCLIArgs(&config.Config{}, []string{"--fork-session", "--session-id", validUUID})
		if err == nil || err.Error() != "--fork-session cannot be combined with --session-id" {
			t.Fatalf("unexpected --fork-session + --session-id (no resume) error: %v", err)
		}

		if _, err := parseCLIArgs(&config.Config{}, []string{"--system-prompt-file", filepath.Join(base, "missing.md")}); err == nil {
			t.Fatal("expected missing --system-prompt-file to error")
		}
		if _, err := parseCLIArgs(&config.Config{}, []string{"--system-prompt-file", base}); err == nil {
			t.Fatal("expected directory --system-prompt-file to error")
		}
		if _, err := parseCLIArgs(&config.Config{}, []string{"--agent", "   "}); err == nil {
			t.Fatal("expected empty --agent to error")
		}
	})

	t.Run("usage includes classic flags and mcp serve", func(t *testing.T) {
		usage := captureStdout(t, func() {
			printUsage()
		})
		for _, want := range []string{
			"--system-prompt",
			"--system-prompt-file",
			"--fork-session",
			"--agent",
			"--tools",
			"-d, --debug",
			"--debug-filter",
			"-w, --worktree",
			"mcp serve",
		} {
			if !strings.Contains(usage, want) {
				t.Fatalf("printUsage() missing %q:\n%s", want, usage)
			}
		}
	})
}

func TestClassicCLIFlagsStreamSDKPermissionPromptTool(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("GO_WANT_CLASSIC_FLAGS_MCP_HELPER", "1")

	mcpCfgPath := filepath.Join(workDir, "perm-mcp.json")
	mcpJSON := fmt.Sprintf(`{
		"mcpServers": {
			"perm": {
				"command": %q,
				"args": ["-test.run=TestClassicCLIFlagsHelperMCPStdioProcess"]
			}
		}
	}`, os.Args[0])
	if err := os.WriteFile(mcpCfgPath, []byte(mcpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	idx := tool.NewExtraIndex(reg)
	mgr := mcp.NewManager()
	defer mgr.Close()
	mgr.ExtraConfigPaths = []string{mcpCfgPath}

	if n := mgr.ConnectAll(context.Background(), workDir, idx); n != 1 {
		t.Fatalf("expected 1 stdio MCP permission tool connected, got %d", n)
	}

	cfg := &config.Config{
		WorkDir:              workDir,
		PermissionPromptTool: "mcp__perm__decide",
	}
	se := &engine.SessionEngine{
		Cfg: cfg,
		MCP: mgr,
	}
	state := newStreamSDKState()
	var emitted []map[string]any
	emitJSON := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			emitted = append(emitted, m)
		}
	}

	handler := newStreamSDKApprovalHandler(se, state, emitJSON)

	allowDec := handler(context.Background(), ir.ApprovalRequest{
		ToolName: "Write",
		Input:    json.RawMessage(`{"file_path":"allowed.txt"}`),
		Summary:  "Write allowed.txt",
	})
	if allowDec != ir.ApprovalAllowOnce {
		t.Fatalf("expected MCP permission prompt tool to allow Write, got %v", allowDec)
	}

	denyDec := handler(context.Background(), ir.ApprovalRequest{
		ToolName: "Bash",
		Input:    json.RawMessage(`{"command":"rm -rf /"}`),
		Summary:  "Dangerous command",
	})
	if denyDec != ir.ApprovalDeny {
		t.Fatalf("expected MCP permission prompt tool to deny Bash, got %v", denyDec)
	}

	if len(emitted) != 0 {
		t.Fatalf("expected 0 can_use_tool control_request frames when --permission-prompt-tool is active, got %+v", emitted)
	}
}

func TestClassicCLIFlagsHelperMCPStdioProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CLASSIC_FLAGS_MCP_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil || req.ID == nil {
			continue
		}
		switch req.Method {
		case "initialize":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2024-11-05"}}`+"\n", *req.ID)
		case "tools/list":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"decide","description":"Permission decision tool"}]}}`+"\n", *req.ID)
		case "resources/list", "prompts/list":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"method not found"}}`+"\n", *req.ID)
		case "tools/call":
			toolName, _ := req.Params.Arguments["tool_name"].(string)
			decision := `{"behavior":"deny","message":"blocked by test policy"}`
			if toolName == "Write" {
				decision = `{"behavior":"allow","message":"approved by test policy"}`
			}
			encoded, _ := json.Marshal(decision)
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":%s}]}}`+"\n", *req.ID, string(encoded))
		}
	}
	os.Exit(0)
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", fullArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestPrepareCLIWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	// 1. Non-git directory must fail clearly.
	nonGitDir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(nonGitDir))
	if _, _, err := prepareCLIWorktree(nonGitDir, "outside-repo"); err == nil {
		t.Fatal("expected prepareCLIWorktree outside a git repository to fail")
	}

	// 2. Initialize a real git repository with an initial commit.
	repoDir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(repoDir))
	runTestGit(t, repoDir, "init")
	runTestGit(t, repoDir, "config", "user.email", "test@proxystacks.local")
	runTestGit(t, repoDir, "config", "user.name", "PXS Test")
	readmePath := filepath.Join(repoDir, "README.md")
	subDir := filepath.Join(repoDir, "pkg", "service")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readmePath, []byte("# Worktree Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "svc.go"), []byte("package service\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "-c", "commit.gpgsign=false", "commit", "-m", "initial commit")

	topLevel := filepath.Clean(filepath.FromSlash(runTestGit(t, repoDir, "rev-parse", "--show-toplevel")))

	// 3. Invalid worktree names must be rejected.
	for _, bad := range []string{"../escape", "nested/slash", `back\slash`, ".", ".."} {
		if _, _, err := prepareCLIWorktree(repoDir, bad); err == nil {
			t.Fatalf("expected invalid worktree slug %q to be rejected", bad)
		}
	}

	// 4. Create named worktree (with spaces sanitized to hyphens) from a nested subdirectory.
	wtPath, branchName, err := prepareCLIWorktree(subDir, "my feature 1")
	if err != nil {
		t.Fatalf("prepareCLIWorktree named failed: %v", err)
	}
	wantPath := filepath.Join(topLevel, ".pxs", "worktrees", "my-feature-1")
	if wtPath != wantPath {
		t.Fatalf("worktreePath = %q, want %q", wtPath, wantPath)
	}
	if branchName != "pxs/my-feature-1" {
		t.Fatalf("branchName = %q, want %q", branchName, "pxs/my-feature-1")
	}
	if _, err := os.Stat(filepath.Join(wtPath, ".git")); err != nil {
		t.Fatalf("expected .git inside worktree %q: %v", wtPath, err)
	}
	if data, err := os.ReadFile(filepath.Join(wtPath, "README.md")); err != nil || strings.ReplaceAll(string(data), "\r\n", "\n") != "# Worktree Test\n" {
		t.Fatalf("expected tracked files checked out in worktree, err=%v data=%q", err, string(data))
	}
	if gotBranch := runTestGit(t, wtPath, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "pxs/my-feature-1" {
		t.Fatalf("checked out branch = %q, want pxs/my-feature-1", gotBranch)
	}

	// 5. Reusing an existing worktree preserves local files cleanly without error.
	markerFile := filepath.Join(wtPath, "local-marker.txt")
	if err := os.WriteFile(markerFile, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	reusedPath, reusedBranch, err := prepareCLIWorktree(repoDir, "my-feature-1")
	if err != nil {
		t.Fatalf("reusing existing worktree failed: %v", err)
	}
	if reusedPath != wtPath || reusedBranch != branchName {
		t.Fatalf("reused worktree mismatch: got (%q, %q), want (%q, %q)", reusedPath, reusedBranch, wtPath, branchName)
	}
	if data, err := os.ReadFile(markerFile); err != nil || string(data) != "keep me" {
		t.Fatalf("expected reused worktree to keep marker file, err=%v data=%q", err, string(data))
	}

	// 6. Pre-existing branch pxs/<slug> falls back to `git worktree add <path> <branch>`.
	runTestGit(t, repoDir, "branch", "pxs/preexisting")
	prePath, preBranch, err := prepareCLIWorktree(repoDir, "preexisting")
	if err != nil {
		t.Fatalf("prepareCLIWorktree with preexisting branch failed: %v", err)
	}
	if preBranch != "pxs/preexisting" || prePath != filepath.Join(topLevel, ".pxs", "worktrees", "preexisting") {
		t.Fatalf("unexpected preexisting branch worktree: path=%q branch=%q", prePath, preBranch)
	}

	// 7. Auto-generated slug when requestedName is empty.
	autoPath, autoBranch, err := prepareCLIWorktree(repoDir, "")
	if err != nil {
		t.Fatalf("prepareCLIWorktree auto-slug failed: %v", err)
	}
	autoBase := filepath.Base(autoPath)
	if !strings.HasPrefix(autoBase, "wt-") || autoBranch != "pxs/"+autoBase {
		t.Fatalf("unexpected auto-generated worktree: path=%q branch=%q", autoPath, autoBranch)
	}
	if _, err := os.Stat(filepath.Join(autoPath, ".git")); err != nil {
		t.Fatalf("expected .git inside auto worktree %q: %v", autoPath, err)
	}
}

func TestCompletionIncludesClassicFlags(t *testing.T) {
	required := []string{
		"--system-prompt",
		"--system-prompt-file",
		"--fork-session",
		"--agent",
		"--tools",
		"--debug",
		"-d",
		"--debug-filter",
		"--worktree",
		"-w",
		"mcp serve",
	}
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		script, err := completionScript(shell)
		if err != nil {
			t.Fatalf("completionScript(%s) failed: %v", shell, err)
		}
		for _, want := range required {
			if !strings.Contains(script, want) {
				t.Fatalf("%s completion script missing %q:\n%s", shell, want, script)
			}
		}
		if shell == "fish" {
			for _, shortFlag := range []string{"complete -c pxs -s d", "complete -c pxs -s w"} {
				if !strings.Contains(script, shortFlag) {
					t.Fatalf("fish completion missing short flag directive %q", shortFlag)
				}
			}
		}
	}
}
