package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

func runMCP(cfg *config.Config, args []string) int {
	if len(args) == 0 {
		printMCPUsage()
		return 1
	}

	switch strings.ToLower(args[0]) {
	case "list", "ls":
		servers := mcp.LoadConfigs(cfg.WorkDir)
		if len(servers) == 0 {
			fmt.Println("No MCP servers configured.")
			return 0
		}
		names := make([]string, 0, len(servers))
		for name := range servers {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Println("Configured MCP servers:")
		for _, name := range names {
			fmt.Printf("  %s  %s\n", name, mcpServerTarget(servers[name]))
		}
		return 0

	case "get":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "Usage: pxs mcp get <name>")
			return 1
		}
		name := args[1]
		server, ok := mcp.LoadConfigs(cfg.WorkDir)[name]
		if !ok {
			fmt.Fprintf(os.Stderr, "MCP server %q not found\n", name)
			return 1
		}
		raw, _ := json.MarshalIndent(server, "", "  ")
		fmt.Printf("%s: %s\n", name, string(raw))
		return 0

	case "add":
		scope, rest, err := parseMCPScope(args[1:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "Usage: pxs mcp add [--scope user|project] <name> <command-or-http-url> [args...]")
			return 1
		}
		name := strings.TrimSpace(rest[0])
		target := strings.TrimSpace(rest[1])
		if name == "" || target == "" {
			fmt.Fprintln(os.Stderr, "MCP server name and command/URL must be non-empty")
			return 1
		}
		server := mcp.ServerConfig{}
		if strings.HasPrefix(strings.ToLower(target), "http://") || strings.HasPrefix(strings.ToLower(target), "https://") {
			server.URL = target
		} else {
			server.Command = target
			if len(rest) > 2 {
				server.Args = append([]string(nil), rest[2:]...)
			}
		}
		path, err := mcp.SaveServerConfig(scope, cfg.WorkDir, name, server)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed saving MCP server: %v\n", err)
			return 1
		}
		fmt.Printf("Added MCP server %q (%s scope): %s\n", name, scope, path)
		return 0

	case "remove", "rm":
		scope, rest, err := parseMCPScope(args[1:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		if len(rest) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: pxs mcp remove [--scope user|project] <name>")
			return 1
		}
		path, err := mcp.RemoveServerConfig(scope, cfg.WorkDir, rest[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed removing MCP server: %v\n", err)
			return 1
		}
		fmt.Printf("Removed MCP server %q (%s scope): %s\n", rest[0], scope, path)
		return 0

	case "auth":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "Usage: pxs mcp auth <name>")
			return 1
		}
		name := args[1]
		server, ok := mcp.LoadConfigs(cfg.WorkDir)[name]
		if !ok {
			fmt.Fprintf(os.Stderr, "MCP server %q not found\n", name)
			return 1
		}
		if strings.TrimSpace(server.URL) == "" {
			fmt.Fprintf(os.Stderr, "MCP server %q is not a remote HTTP server\n", name)
			return 1
		}
		if _, err := mcp.AuthenticateOAuth(context.Background(), cfg.DataDir, name, server, nil, nil, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "OAuth authentication failed: %v\n", err)
			return 1
		}
		return 0

	case "logout":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "Usage: pxs mcp logout <name>")
			return 1
		}
		name := args[1]
		server, ok := mcp.LoadConfigs(cfg.WorkDir)[name]
		if !ok {
			fmt.Fprintf(os.Stderr, "MCP server %q not found\n", name)
			return 1
		}
		if strings.TrimSpace(server.URL) == "" {
			fmt.Fprintf(os.Stderr, "MCP server %q is not a remote HTTP server\n", name)
			return 1
		}
		if err := mcp.RemoveOAuthToken(cfg.DataDir, server.URL); err != nil {
			fmt.Fprintf(os.Stderr, "Failed removing OAuth token: %v\n", err)
			return 1
		}
		fmt.Printf("Removed OAuth token for MCP server %q\n", name)
		return 0

	case "serve":
		return runMCPServe(cfg, args[1:])

	case "help", "--help", "-h":
		printMCPUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "Unknown pxs mcp subcommand %q\n", args[0])
		printMCPUsage()
		return 1
	}
}

func parseMCPScope(args []string) (scope string, rest []string, err error) {
	scope = "project"
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--scope":
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("--scope requires user or project")
			}
			scope = strings.ToLower(strings.TrimSpace(args[i+1]))
			i++
		case strings.HasPrefix(a, "--scope="):
			scope = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--scope=")))
		default:
			rest = append(rest, a)
		}
	}
	if scope != "user" && scope != "project" {
		return "", nil, fmt.Errorf("unknown MCP scope %q (available: user, project)", scope)
	}
	return scope, rest, nil
}

func mcpServerTarget(server mcp.ServerConfig) string {
	if server.URL != "" {
		return server.URL
	}
	parts := append([]string{server.Command}, server.Args...)
	return strings.Join(parts, " ")
}

func runMCPServe(cfg *config.Config, args []string) int {
	readOnly := false
	for _, a := range args {
		switch a {
		case "--read-only":
			readOnly = true
		case "--help", "-h":
			fmt.Println("Usage: pxs mcp serve [--read-only]")
			return 0
		default:
			fmt.Fprintln(os.Stderr, "Usage: pxs mcp serve [--read-only]")
			return 1
		}
	}

	shells := builtin.NewShellManager()
	defer shells.CloseAll()
	lspMgr := builtin.NewLSPManager()
	defer lspMgr.CloseAll()

	var (
		policy *permission.Policy
		tools  []tool.Tool
	)
	if readOnly {
		policy = permission.NewPolicy(config.PermPlanOnly, cfg.WorkDir)
		tools = []tool.Tool{
			builtin.ReadTool{},
			builtin.GlobTool{},
			builtin.GrepTool{},
			builtin.DiagnosticsTool{},
			builtin.LSPTool{Manager: lspMgr},
			builtin.WebFetchTool{},
			builtin.WebSearchTool{GatewayBaseURL: cfg.BaseURL, APIKey: cfg.APIKey},
		}
	} else {
		policy = permission.NewPolicy(cfg.PermissionMode, cfg.WorkDir)
		tools = []tool.Tool{
			builtin.ReadTool{},
			builtin.WriteTool{},
			builtin.EditTool{},
			builtin.MultiEditTool{},
			builtin.NotebookEditTool{},
			builtin.GlobTool{},
			builtin.GrepTool{},
			builtin.DiagnosticsTool{},
			builtin.LSPTool{Manager: lspMgr},
			&builtin.BashTool{EnableSandbox: cfg.Sandbox, Shells: shells},
			builtin.WebFetchTool{},
			builtin.WebSearchTool{GatewayBaseURL: cfg.BaseURL, APIKey: cfg.APIKey},
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := mcp.NewStdioServer(cfg.WorkDir, tools, policy, os.Stdin, os.Stdout)
	if err := srv.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "MCP server stopped: %v\n", err)
		return 1
	}
	return 0
}

func printMCPUsage() {
	fmt.Print(`Usage:
  pxs mcp list
  pxs mcp get <name>
  pxs mcp add [--scope user|project] <name> <command-or-http-url> [args...]
  pxs mcp remove [--scope user|project] <name>
  pxs mcp auth <name>
  pxs mcp logout <name>
  pxs mcp serve [--read-only]

Scopes:
  project  Write <workspace>/.mcp.json (default)
  user     Write ~/.pxs/mcp.json (or $PXS_HOME/mcp.json)
`)
}

type doctorCheck struct {
	level  string
	name   string
	detail string
}

func runDoctor(cfg *config.Config) int {
	checks := make([]doctorCheck, 0, 10)

	checks = append(checks, doctorCheck{
		level:  "ok",
		name:   "Go runtime",
		detail: fmt.Sprintf("%s on %s/%s", runtime.Version(), runtime.GOOS, runtime.GOARCH),
	})

	if gitPath, err := exec.LookPath("git"); err == nil {
		checks = append(checks, doctorCheck{level: "ok", name: "git", detail: gitPath})
	} else {
		checks = append(checks, doctorCheck{level: "fail", name: "git", detail: "not found on PATH"})
	}

	checks = append(checks, sandboxDoctorCheck(runtime.GOOS))

	if strings.TrimSpace(cfg.APIKey) != "" {
		checks = append(checks, doctorCheck{level: "ok", name: "API key", detail: "configured"})
	} else {
		checks = append(checks, doctorCheck{level: "warn", name: "API key", detail: "not configured (run `pxs login` or set PROXYSTACKS_API_KEY)"})
	}

	checks = append(checks, gatewayDoctorCheck(cfg))

	servers := mcp.LoadConfigs(cfg.WorkDir)
	if len(servers) == 0 {
		checks = append(checks, doctorCheck{level: "warn", name: "MCP servers", detail: "none configured"})
	} else {
		names := make([]string, 0, len(servers))
		for name := range servers {
			names = append(names, name)
		}
		sort.Strings(names)
		checks = append(checks, doctorCheck{level: "ok", name: "MCP servers", detail: fmt.Sprintf("%d configured: %s", len(names), strings.Join(names, ", "))})
	}

	bundle := projectctx.Load(cfg.WorkDir)
	if bundle != nil && strings.TrimSpace(bundle.Instructions) != "" {
		checks = append(checks, doctorCheck{level: "ok", name: "AGENTS.md", detail: "project instructions discovered"})
	} else {
		checks = append(checks, doctorCheck{level: "warn", name: "AGENTS.md", detail: "no project instructions discovered"})
	}
	if bundle != nil && len(bundle.Skills) > 0 {
		checks = append(checks, doctorCheck{level: "ok", name: "Skills", detail: fmt.Sprintf("%d discovered", len(bundle.Skills))})
	} else {
		checks = append(checks, doctorCheck{level: "warn", name: "Skills", detail: "none discovered"})
	}
	if n := countBundleHooks(bundle); n > 0 {
		checks = append(checks, doctorCheck{level: "ok", name: "Hooks", detail: fmt.Sprintf("%d configured", n)})
	} else {
		checks = append(checks, doctorCheck{level: "warn", name: "Hooks", detail: "none configured"})
	}

	if st, err := os.Stat(cfg.WorkDir); err == nil && st.IsDir() {
		abs, _ := filepath.Abs(cfg.WorkDir)
		checks = append(checks, doctorCheck{level: "ok", name: "Workspace", detail: abs})
	} else {
		checks = append(checks, doctorCheck{level: "fail", name: "Workspace", detail: fmt.Sprintf("%s is not accessible", cfg.WorkDir)})
	}

	fmt.Println("pxs doctor")
	for _, chk := range checks {
		fmt.Printf("[%s] %-12s %s\n", chk.level, chk.name, chk.detail)
	}
	return 0
}

func sandboxDoctorCheck(goos string) doctorCheck {
	switch goos {
	case "darwin":
		if path, err := exec.LookPath("sandbox-exec"); err == nil {
			return doctorCheck{level: "ok", name: "OS sandbox", detail: "sandbox-exec available at " + path}
		}
		return doctorCheck{level: "warn", name: "OS sandbox", detail: "sandbox-exec not found on PATH"}
	case "linux":
		if path, err := exec.LookPath("bwrap"); err == nil {
			return doctorCheck{level: "ok", name: "OS sandbox", detail: "bwrap available at " + path}
		}
		return doctorCheck{level: "warn", name: "OS sandbox", detail: "bwrap not found on PATH"}
	default:
		return doctorCheck{level: "warn", name: "OS sandbox", detail: "no built-in sandbox backend for " + goos}
	}
}

func gatewayDoctorCheck(cfg *config.Config) doctorCheck {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return doctorCheck{level: "fail", name: "Gateway", detail: "empty base URL"}
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/v1") {
		endpoint += "/v1"
	}
	endpoint += "/credits"
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return doctorCheck{level: "fail", name: "Gateway", detail: err.Error()}
	}
	req.Header.Set("User-Agent", "pxs-doctor/"+config.Version)
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return doctorCheck{level: "fail", name: "Gateway", detail: fmt.Sprintf("%s unreachable: %v", base, err)}
	}
	defer resp.Body.Close()
	return doctorCheck{level: "ok", name: "Gateway", detail: fmt.Sprintf("%s reachable (HTTP %d)", base, resp.StatusCode)}
}

func countBundleHooks(bundle *projectctx.Bundle) int {
	if bundle == nil {
		return 0
	}
	countHookCommands := func(entries []projectctx.HookEntry) int {
		n := 0
		for _, entry := range entries {
			for _, hook := range entry.Hooks {
				if strings.TrimSpace(hook.Command) != "" {
					n++
				}
			}
		}
		return n
	}
	return countHookCommands(bundle.PreToolUse) +
		countHookCommands(bundle.PostToolUse) +
		countHookCommands(bundle.StopHooks) +
		countHookCommands(bundle.UserPromptHooks) +
		countHookCommands(bundle.SessionStartHooks) +
		countHookCommands(bundle.PreCompactHooks) +
		countHookCommands(bundle.SubagentStopHooks) +
		countHookCommands(bundle.NotificationHooks)
}
