package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/proxystacksLab/pxs/internal/acp"
	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/engine"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/store"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tui"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

type cliOptions struct {
	printPrompt  string
	sawPrintFlag bool
	outputFormat string
	inputFormat  string
	resumeID     string
	continueLast bool
	useWorktree  bool
	worktreeName string
	positional   []string
}

const maxPipedStdinBytes = 256 * 1024

// parseCLIArgs parses interactive and headless flags into cfg plus positional prompt text.
// `-p` intentionally has an optional trailing argument so `echo ... | pxs -p` works.
func parseCLIArgs(cfg *config.Config, args []string) (cliOptions, error) {
	opts := cliOptions{outputFormat: "text", inputFormat: "text"}
	additionalDirStart := len(cfg.AdditionalDirs)
	var systemPromptFiles []string
	pendingSystemPromptFile := ""

	value := func(flag string, i int) (string, error) {
		if i+1 >= len(args) {
			return "", fmt.Errorf("%s requires a value", flag)
		}
		return args[i+1], nil
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-p", "--print":
			opts.sawPrintFlag = true
			// Treat a following dash-prefixed token as another flag, not as the prompt.
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				opts.printPrompt = args[i+1]
				i++
			}
		case "--output-format":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			opts.outputFormat = v
			i++
		case "--input-format":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			v = strings.ToLower(strings.TrimSpace(v))
			if v != "text" && v != "stream-json" {
				return opts, fmt.Errorf("unknown --input-format %q (available: text, stream-json)", v)
			}
			opts.inputFormat = v
			i++
		case "--preset":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			if !cfg.ApplyPreset(v) {
				return opts, fmt.Errorf("unknown preset %q (available: hybrid, flagship, codex-hybrid, turbo-cn)", v)
			}
			i++
		case "--model", "-m":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.Slots.Main = v
			i++
		case "--base-url":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.BaseURL = strings.TrimRight(v, "/")
			i++
		case "--wire":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.WireProtocol = v
			i++
		case "--mode", "--permission-mode":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			norm, ok := config.NormalizePermissionMode(v)
			if !ok {
				return opts, fmt.Errorf("unknown permission mode %q (available: default, auto-edit, plan, bypass)", v)
			}
			cfg.PermissionMode = norm
			i++
		case "--bypass", "--bypass-permissions", "--yolo", "--dangerously-skip-permissions":
			cfg.PermissionMode = config.PermYolo
		case "--auto-edit":
			cfg.PermissionMode = config.PermAutoEdit
		case "--plan":
			cfg.PermissionMode = config.PermPlanOnly
		case "--sandbox":
			cfg.Sandbox = true
		case "--no-sandbox":
			cfg.Sandbox = false
		case "--effort":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			norm, ok := config.NormalizeEffort(v)
			if !ok {
				return opts, fmt.Errorf("invalid --effort %q (available: low, medium, high, max, off, auto)", v)
			}
			cfg.ReasoningEffort = norm
			i++
		case "--json-schema":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			if !json.Valid([]byte(v)) {
				return opts, fmt.Errorf("invalid --json-schema: value must be valid JSON")
			}
			cfg.JSONSchema = v
			i++
		case "-c", "--continue":
			opts.continueLast = true
		case "--max-turns":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n <= 0 {
				return opts, fmt.Errorf("invalid --max-turns %q (must be a positive integer)", v)
			}
			cfg.MaxTurns = n
			i++
		case "--allowedTools", "--allowed-tools":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.AllowedTools = append(cfg.AllowedTools, splitToolRules(v)...)
			i++
		case "--disallowedTools", "--disallowed-tools":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.DisallowedTools = append(cfg.DisallowedTools, splitToolRules(v)...)
			i++
		case "--append-system-prompt":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.AppendSystemPrompt = v
			i++
		case "--system-prompt":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.SystemPromptOverride = v
			pendingSystemPromptFile = ""
			i++
		case "--system-prompt-file":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			if strings.TrimSpace(v) == "" {
				return opts, fmt.Errorf("--system-prompt-file requires a non-empty file path")
			}
			systemPromptFiles = append(systemPromptFiles, v)
			pendingSystemPromptFile = v
			i++
		case "--fork-session":
			cfg.ForkSession = true
		case "--agent":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			v = strings.TrimSpace(v)
			if v == "" {
				return opts, fmt.Errorf("--agent requires a non-empty agent name")
			}
			cfg.AgentName = v
			i++
		case "--tools":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			applyToolsFlag(cfg, v)
			i++
		case "-d", "--debug":
			cfg.Debug = true
		case "--debug-filter":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.Debug = true
			cfg.DebugFilter = strings.TrimSpace(v)
			i++
		case "-w", "--worktree":
			opts.useWorktree = true
		case "--resume", "-r":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			opts.resumeID = v
			i++
		case "--cwd", "-C":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.WorkDir = v
			i++
		case "--add-dir":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			cfg.AdditionalDirs = append(cfg.AdditionalDirs, strings.TrimSpace(v))
			i++
		case "--mcp-config":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			path, err := validateMCPConfigFile(v)
			if err != nil {
				return opts, err
			}
			cfg.MCPConfigPaths = append(cfg.MCPConfigPaths, path)
			i++
		case "--settings":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			path, err := filepath.Abs(v)
			if err != nil {
				return opts, fmt.Errorf("invalid --settings path %q: %w", v, err)
			}
			cfg.SettingsPaths = append(cfg.SettingsPaths, filepath.Clean(path))
			i++
		case "--fallback-model":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			v = strings.TrimSpace(v)
			if v == "" {
				return opts, fmt.Errorf("--fallback-model requires a non-empty model ID")
			}
			cfg.FallbackModel = v
			i++
		case "--verbose":
			cfg.Verbose = true
		case "--session-id":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			if !validUUID(strings.TrimSpace(v)) {
				return opts, fmt.Errorf("invalid --session-id %q (must be a UUID)", v)
			}
			cfg.SessionIDOverride = strings.ToLower(strings.TrimSpace(v))
			i++
		case "--permission-prompt-tool":
			v, err := value(a, i)
			if err != nil {
				return opts, err
			}
			v = strings.TrimSpace(v)
			if !validPermissionPromptToolName(v) {
				return opts, fmt.Errorf("invalid --permission-prompt-tool %q (expected mcp__server__tool)", v)
			}
			cfg.PermissionPromptTool = v
			i++
		default:
			switch {
			case strings.HasPrefix(a, "--debug="):
				cfg.Debug = true
				cfg.DebugFilter = strings.TrimSpace(strings.TrimPrefix(a, "--debug="))
			case strings.HasPrefix(a, "-d="):
				cfg.Debug = true
				cfg.DebugFilter = strings.TrimSpace(strings.TrimPrefix(a, "-d="))
			case strings.HasPrefix(a, "--debug-filter="):
				cfg.Debug = true
				cfg.DebugFilter = strings.TrimSpace(strings.TrimPrefix(a, "--debug-filter="))
			case strings.HasPrefix(a, "--worktree="):
				opts.useWorktree = true
				opts.worktreeName = strings.TrimSpace(strings.TrimPrefix(a, "--worktree="))
			case strings.HasPrefix(a, "-w="):
				opts.useWorktree = true
				opts.worktreeName = strings.TrimSpace(strings.TrimPrefix(a, "-w="))
			case strings.HasPrefix(a, "--system-prompt="):
				cfg.SystemPromptOverride = strings.TrimPrefix(a, "--system-prompt=")
				pendingSystemPromptFile = ""
			case strings.HasPrefix(a, "--system-prompt-file="):
				v := strings.TrimPrefix(a, "--system-prompt-file=")
				if strings.TrimSpace(v) == "" {
					return opts, fmt.Errorf("--system-prompt-file requires a non-empty file path")
				}
				systemPromptFiles = append(systemPromptFiles, v)
				pendingSystemPromptFile = v
			case strings.HasPrefix(a, "--agent="):
				v := strings.TrimSpace(strings.TrimPrefix(a, "--agent="))
				if v == "" {
					return opts, fmt.Errorf("--agent requires a non-empty agent name")
				}
				cfg.AgentName = v
			case strings.HasPrefix(a, "--tools="):
				applyToolsFlag(cfg, strings.TrimPrefix(a, "--tools="))
			case strings.HasPrefix(a, "-"):
				return opts, fmt.Errorf("unknown flag %q (run `pxs --help`)", a)
			default:
				opts.positional = append(opts.positional, a)
			}
		}
	}

	var lastSystemPromptFromFile string
	for _, p := range systemPromptFiles {
		loaded, err := readSystemPromptFile(cfg.WorkDir, p)
		if err != nil {
			return opts, err
		}
		lastSystemPromptFromFile = loaded
	}
	if pendingSystemPromptFile != "" {
		cfg.SystemPromptOverride = lastSystemPromptFromFile
	}

	for i := additionalDirStart; i < len(cfg.AdditionalDirs); i++ {
		dir, err := validateAdditionalDir(cfg.WorkDir, cfg.AdditionalDirs[i])
		if err != nil {
			return opts, err
		}
		cfg.AdditionalDirs[i] = dir
	}
	if cfg.FallbackModel != "" && cfg.Slots.Main != "" && cfg.FallbackModel == cfg.Slots.Main {
		return opts, fmt.Errorf("--fallback-model must differ from the main model %q", cfg.Slots.Main)
	}
	if cfg.ForkSession && strings.TrimSpace(cfg.SessionIDOverride) != "" {
		return opts, fmt.Errorf("--fork-session cannot be combined with --session-id")
	}
	if cfg.ForkSession && opts.resumeID == "" && !opts.continueLast {
		return opts, fmt.Errorf("--fork-session requires --resume or --continue")
	}
	if cfg.SessionIDOverride != "" && (opts.resumeID != "" || opts.continueLast) {
		return opts, fmt.Errorf("--session-id cannot be combined with --resume/-r or --continue/-c")
	}
	return opts, nil
}

func applyToolsFlag(cfg *config.Config, v string) {
	trimmed := strings.TrimSpace(v)
	if strings.EqualFold(trimmed, "default") {
		cfg.ToolsFilterSet = false
		cfg.ToolsWhitelist = nil
		return
	}
	if trimmed == "" {
		cfg.ToolsFilterSet = true
		cfg.ToolsWhitelist = []string{}
		return
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	parsed := make([]string, 0, len(parts))
	for _, part := range parts {
		if t := strings.TrimSpace(part); t != "" {
			parsed = append(parsed, t)
		}
	}
	cfg.ToolsFilterSet = true
	cfg.ToolsWhitelist = parsed
}

func readSystemPromptFile(workDir, path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("--system-prompt-file requires a non-empty file path")
	}
	target := trimmed
	if !filepath.IsAbs(trimmed) && strings.TrimSpace(workDir) != "" {
		candidate := filepath.Join(workDir, trimmed)
		if _, err := os.Stat(candidate); err == nil {
			target = candidate
		} else if _, rawErr := os.Stat(trimmed); rawErr == nil {
			target = trimmed
		} else {
			target = candidate
		}
	}
	st, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("cannot read --system-prompt-file %q: %w", path, err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("--system-prompt-file %q is a directory", path)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", fmt.Errorf("cannot read --system-prompt-file %q: %w", path, err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func validateAdditionalDir(workDir, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("--add-dir requires a non-empty directory")
	}
	resolveFrom := path
	if !filepath.IsAbs(resolveFrom) && strings.TrimSpace(workDir) != "" {
		resolveFrom = filepath.Join(workDir, resolveFrom)
	}
	abs, err := filepath.Abs(resolveFrom)
	if err != nil {
		return "", fmt.Errorf("invalid --add-dir %q: %w", path, err)
	}
	abs = filepath.Clean(abs)
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--add-dir %q does not exist: %w", path, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("--add-dir %q is not a directory", path)
	}
	return abs, nil
}

func validateMCPConfigFile(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("--mcp-config requires a non-empty file path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("invalid --mcp-config path %q: %w", path, err)
	}
	abs = filepath.Clean(abs)
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--mcp-config %q does not exist: %w", path, err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("--mcp-config %q is a directory", path)
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return "", fmt.Errorf("cannot read --mcp-config %q: %w", path, err)
	}
	if !json.Valid(raw) {
		return "", fmt.Errorf("--mcp-config %q is not valid JSON", path)
	}
	return abs, nil
}

func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return false
			}
		}
	}
	return true
}

func validPermissionPromptToolName(name string) bool {
	if !strings.HasPrefix(name, "mcp__") {
		return false
	}
	rest := strings.TrimPrefix(name, "mcp__")
	idx := strings.Index(rest, "__")
	return idx > 0 && idx+2 < len(rest)
}

// mergePipedStdin consumes stdin only for -p/--print invocations. Piped input either
// becomes the entire prompt or is wrapped in explicit <stdin> tags ahead of it.
func mergePipedStdin(printPrompt string, enabled bool) string {
	if !enabled {
		return printPrompt
	}
	fi, err := os.Stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) != 0 {
		return printPrompt
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxPipedStdinBytes))
	if err != nil || len(raw) == 0 {
		return printPrompt
	}
	stdinText := string(raw)
	if printPrompt == "" {
		return stdinText
	}
	return "<stdin>\n" + stdinText + "\n</stdin>\n\n" + printPrompt
}

func run(args []string) int {
	cfg, err := config.Load("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed loading config: %v\n", err)
		return 1
	}

	// Subcommands first
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Printf("pxs %s (commit %s) — Zero-Dependency Go Coding Harness for ProxyStacks\n", config.Version, config.Commit)
			return 0
		case "help", "--help", "-h":
			printUsage()
			return 0
		case "login":
			return runLogin(cfg, args[1:])
		case "logout":
			return runLogout(cfg)
		case "config":
			return runConfig(cfg, args[1:])
		case "update":
			return runUpdate(cfg, args[1:])
		case "completion":
			return runCompletion(args[1:])
		case "connect":
			return runConnect(cfg, args[1:])
		case "bench":
			return runBench(cfg, args[1:])
		case "share":
			return runShare(cfg, args[1:])
		case "mcp":
			return runMCP(cfg, args[1:])
		case "doctor":
			return runDoctor(cfg)
		case "sessions":
			return runListSessions(cfg)
		case "acp":
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			srv := acp.NewServer(cfg, os.Stdin, os.Stdout)
			if err := srv.Serve(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "ACP server stopped: %v\n", err)
				return 1
			}
			return 0
		}
	}

	// Parse CLI flags for interactive TUI or `-p` headless execution
	opts, perr := parseCLIArgs(cfg, args)
	if perr != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", perr)
		return 1
	}

	origWorkDir := cfg.WorkDir
	continueResolved := false
	if opts.useWorktree {
		if opts.continueLast && opts.resumeID == "" && cfg.ForkSession {
			continueResolved = true
			if dag, derr := store.Open(cfg.DataDir); derr == nil {
				if m, ok := dag.LatestSessionForCWD(origWorkDir); ok {
					opts.resumeID = m.ID
				} else {
					fmt.Fprintln(os.Stderr, "No previous session found in this directory; starting a new session.")
				}
			}
		}
		wtPath, branchName, created, werr := prepareCLIWorktreeStatus(origWorkDir, opts.worktreeName)
		if werr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", werr)
			return 1
		}
		cfg.WorkDir = wtPath
		isInteractive := !opts.sawPrintFlag && !strings.EqualFold(opts.inputFormat, "stream-json")
		if cfg.Verbose || cfg.Debug || isInteractive {
			action := "Entered"
			if created {
				action = "Created"
			}
			fmt.Fprintf(os.Stderr, "%s git worktree: %s (%s)\n", action, wtPath, branchName)
		}
	}

	if !continueResolved && opts.continueLast && opts.resumeID == "" {
		if dag, derr := store.Open(cfg.DataDir); derr == nil {
			if m, ok := dag.LatestSessionForCWD(cfg.WorkDir); ok {
				opts.resumeID = m.ID
			} else {
				fmt.Fprintln(os.Stderr, "No previous session found in this directory; starting a new session.")
			}
		}
	}

	if strings.EqualFold(opts.inputFormat, "stream-json") {
		return runStreamJSONSDK(cfg, opts.printPrompt, opts.outputFormat, opts.resumeID, os.Stdin, os.Stdout, os.Stderr)
	}

	if opts.sawPrintFlag {
		opts.printPrompt = mergePipedStdin(opts.printPrompt, opts.sawPrintFlag)
		if opts.printPrompt == "" {
			fmt.Fprintln(os.Stderr, "Error: -p/--print requires a prompt argument or piped stdin.")
			return 1
		}
		return runHeadless(cfg, opts.printPrompt, opts.outputFormat, opts.resumeID)
	}

	initialPrompt := strings.Join(opts.positional, " ")
	se, err := engine.NewSessionEngine(cfg, engine.Options{
		ResumeSessionID: opts.resumeID,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed initializing engine: %v\n", err)
		return 1
	}
	defer se.Close()
	if err := tui.Run(se, initialPrompt); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

func runHeadless(cfg *config.Config, prompt, format, resumeID string) int {
	if cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, "Error: No API key configured. Set PROXYSTACKS_API_KEY or run `pxs login`.")
		return 1
	}

	// In non-interactive `-p` mode, default to auto-edit if user left default mode
	if cfg.PermissionMode == config.PermDefault {
		cfg.PermissionMode = config.PermAutoEdit
	}

	se, err := engine.NewSessionEngine(cfg, engine.Options{
		ResumeSessionID: resumeID,
		Title:           prompt,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed starting session: %v\n", err)
		return 1
	}
	defer se.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	streamJSON := strings.EqualFold(format, "stream-json")
	jsonResult := strings.EqualFold(format, "json")
	verboseText := cfg.Verbose && !streamJSON && !jsonResult
	startedAt := time.Now()
	numTurns := 0
	var finalText strings.Builder

	err = se.RunTurn(ctx, prompt, func(ev ir.EngineEvent) {
		switch ev.Type {
		case ir.EventRequestStart:
			numTurns++
			finalText.Reset()
		case ir.EventTextDelta:
			finalText.WriteString(ev.Delta)
		}
		if jsonResult {
			return
		}
		if streamJSON {
			if raw, merr := json.Marshal(ev); merr == nil {
				fmt.Println(string(raw))
			}
			return
		}
		switch ev.Type {
		case ir.EventRequestStart:
			if verboseText {
				fmt.Fprintf(os.Stderr, "\x1b[2m[verbose] turn %d started (model=%s slot=%s)\x1b[0m\n", ev.Turn, ev.Model, ev.Slot)
			}
		case ir.EventTextDelta:
			fmt.Print(ev.Delta)
		case ir.EventToolStart:
			fmt.Fprintf(os.Stderr, "\x1b[2m▶ %s\x1b[0m\n", ev.ToolSummary)
			if verboseText {
				fmt.Fprintf(os.Stderr, "\x1b[2m[verbose] tool call %s id=%s\x1b[0m\n", ev.ToolName, ev.ToolCallID)
			}
		case ir.EventToolEnd:
			if verboseText {
				state := "ok"
				if ev.IsError {
					state = "error"
				}
				fmt.Fprintf(os.Stderr, "\x1b[2m[verbose] tool %s finished (%s)\x1b[0m\n", ev.ToolName, state)
			}
		case ir.EventTurnDone:
			fmt.Println()
			if verboseText {
				fmt.Fprintf(os.Stderr, "\x1b[2m[verbose] turn %d complete (model=%s)\x1b[0m\n", ev.Turn, ev.Model)
			}
			if ev.Cost != nil {
				fmt.Fprintf(os.Stderr, "\x1b[2m[ProxyStacks: actual=$%.4f | saved=$%.4f (%.0f%%) | cache=%.0f%%]\x1b[0m\n",
					ev.Cost.ActualCostUSD,
					ev.Cost.TotalSavedUSD(),
					ev.Cost.SavedPercent(),
					ev.Usage.CacheHitRatio()*100.0,
				)
			}
		}
	}, permissionPromptApprovalHandler(se))

	if jsonResult {
		usage, cost := se.Totals()
		res := map[string]any{
			"type":           "result",
			"subtype":        "success",
			"is_error":       err != nil,
			"result":         strings.TrimSpace(finalText.String()),
			"session_id":     se.SessionID(),
			"num_turns":      numTurns,
			"duration_ms":    time.Since(startedAt).Milliseconds(),
			"total_cost_usd": cost.ActualCostUSD,
			"saved_cost_usd": cost.TotalSavedUSD(),
			"usage":          usage,
		}
		if err != nil {
			res["subtype"] = "error"
			res["error"] = err.Error()
		}
		if raw, merr := json.Marshal(res); merr == nil {
			fmt.Println(string(raw))
		}
	}

	if err != nil {
		if !streamJSON && !jsonResult {
			fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		}
		return 1
	}
	return 0
}

func permissionPromptApprovalHandler(se *engine.SessionEngine) tool.ApprovalHandler {
	if se == nil || se.Cfg == nil || se.MCP == nil || strings.TrimSpace(se.Cfg.PermissionPromptTool) == "" {
		return nil
	}
	fullName := strings.TrimSpace(se.Cfg.PermissionPromptTool)
	return func(ctx context.Context, req ir.ApprovalRequest) ir.ApprovalDecision {
		var input any = map[string]any{}
		trimmed := strings.TrimSpace(string(req.Input))
		if trimmed != "" && trimmed != "null" {
			var decoded any
			if err := json.Unmarshal(req.Input, &decoded); err == nil {
				input = decoded
			} else {
				input = string(req.Input)
			}
		}
		args, err := json.Marshal(map[string]any{
			"tool_name": req.ToolName,
			"input":     input,
			"summary":   req.Summary,
		})
		if err != nil {
			return ir.ApprovalDeny
		}
		text, isError, err := se.MCP.CallTool(ctx, fullName, args)
		if err != nil || isError {
			return ir.ApprovalDeny
		}
		return permissionPromptDecisionFromText(text)
	}
}

func permissionPromptDecisionFromText(text string) ir.ApprovalDecision {
	var payload struct {
		Behavior string `json:"behavior"`
		Message  string `json:"message"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &payload) != nil {
		return ir.ApprovalDeny
	}
	if strings.EqualFold(strings.TrimSpace(payload.Behavior), "allow") {
		return ir.ApprovalAllowOnce
	}
	return ir.ApprovalDeny
}

func runListSessions(cfg *config.Config) int {
	dag, err := store.Open(cfg.DataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	list := dag.ListSessions()
	if len(list) == 0 {
		fmt.Println("No saved sessions yet.")
		return 0
	}
	fmt.Println("Recent pxs Sessions:")
	for i, m := range list {
		if i >= 20 {
			break
		}
		fmt.Printf("  %s  %-12s  $%.4f (saved $%.4f)  %s\n",
			m.ID,
			"["+m.PresetMode+"]",
			m.TotalCostUSD,
			m.SavedCostUSD,
			m.Title,
		)
	}
	return 0
}

// splitToolRules splits "--allowedTools" values on commas/whitespace outside parentheses,
// so `Bash(go test *),Read Edit(src/**)` yields three rules.
func splitToolRules(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	for _, r := range s {
		switch {
		case r == '(':
			depth++
			cur.WriteRune(r)
		case r == ')':
			if depth > 0 {
				depth--
			}
			cur.WriteRune(r)
		case (r == ',' || r == ' ' || r == '\t' || r == '\n') && depth == 0:
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

func printUsage() {
	fmt.Printf(`pxs %s — High-Performance Zero-Dependency Go Coding Harness for ProxyStacks

Usage:
  pxs [flags] [initial prompt]       Start interactive terminal REPL
  pxs -p "<prompt>" [flags]          Run headless non-interactive task (CI/scripting)
  echo "context" | pxs -p [flags]    Use piped stdin as the prompt (or tagged context before it)
  pxs login [--key <sk-...>]         Authenticate via OAuth device flow or API key
  pxs logout                         Remove saved ProxyStacks credentials
  pxs config <list|get|set|unset>    Read or edit user/project settings.json values
  pxs update [--check] [--version vX.Y.Z] Self-update from GitHub releases
  pxs completion <bash|zsh|fish|powershell> Print shell completion script
  pxs connect [claude|opencode|codex|cline] Wire installed coding tools to ProxyStacks (with .bak backup)
  pxs bench [model1,model2,...]      Benchmark TTFT, token/s & tool-call reliability across models
  pxs share [session_id] [-o file]   Export dark-mode HTML replay & upload share link
  pxs mcp <list|get|add|remove|serve> Manage MCP servers or expose pxs tools over stdio (pxs mcp serve)
  pxs doctor                         Check runtime, sandbox, gateway, MCP & project health
  pxs sessions                       List saved DAG sessions & cumulative savings
  pxs acp                            Run JSON-RPC 2.0 Agent Client Protocol server over stdio

Flags:
  --preset <name>          3-slot routing preset: hybrid (default), flagship, codex-hybrid, turbo-cn
  -m, --model <id>         Override primary (main) slot model ID
  --base-url <url>         Override gateway base URL (default: https://proxystacks.com)
  --wire <kind>            Wire protocol: auto (default), anthropic, openai
  --mode <mode>            Permission mode: default, auto-edit, plan, bypass (alias: --permission-mode)
  --auto-edit              Allow workspace file edits without prompting
  --plan                   Read-only architecture planning mode (routes to Plan slot)
  --bypass, --yolo         Bypass confirmation prompts (protected governance paths still guarded)
  --output-format <fmt>    Output format for -p: text (default), json (final result object), or stream-json (events)
  --input-format <fmt>     Input format: text (default) or stream-json (bidirectional NDJSON SDK mode)
  --sandbox / --no-sandbox Enable or disable OS command sandboxing for this invocation
  --effort <level>         Reasoning effort: low, medium, high, max, off, auto
  --json-schema <json>     Require structured output matching this JSON schema in -p mode
  -r, --resume <id>        Resume an existing DAG session by ID
  -c, --continue           Continue the most recent session in this directory
  --fork-session           Fork into a new session ID when combined with --resume or --continue
  --max-turns <n>          Maximum agent loop iterations per prompt (default 80)
  --tools <list>           Built-in tool whitelist ("default", "" to disable all, or "Bash,Read,...")
  --allowedTools <rules>   Extra allow rules, e.g. "Bash(go test *),Edit(src/**),WebFetch(domain:go.dev)"
  --disallowedTools <rules> Deny rules; bare tool names (e.g. "WebFetch") hide the tool entirely
  --system-prompt <text>   Replace the default system prompt with custom text
  --system-prompt-file <file> Load replacement system prompt text from a file
  --append-system-prompt <text> Append extra instructions to the system prompt
  --agent <name>           Run the session using a named custom agent profile
  -C, --cwd <dir>          Run inside target workspace directory
  -w, --worktree[=<name>]  Run inside an isolated git worktree under .pxs/worktrees/<name>
  --add-dir <dir>          Allow an additional existing working directory (repeatable)
  --mcp-config <file>      Load extra MCP servers from a valid JSON file (repeatable)
  --settings <file>        Load an additional settings JSON file (repeatable)
  --fallback-model <id>    Fallback model ID if the main model fails (must differ from --model)
  --verbose                In -p text mode, print turn and tool-call details to stderr
  -d, --debug[=<filter>]   Enable debug logging (optional category filter, e.g. --debug=hooks,!mcp)
  --debug-filter <filter>  Enable debug logging with an explicit category filter
  --session-id <uuid>      Use a specific new session UUID (cannot be combined with -r/-c)
  --permission-prompt-tool <mcp__server__tool> Ask an MCP tool to allow/deny approvals in -p/SDK mode
`, config.Version)
}
