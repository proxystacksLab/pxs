# ProxyStacks Code (`pxs`)

<p align="left">
  <a href="./README.md">简体中文</a> · <strong>English</strong> · <a href="https://proxystacks.com">Website</a> · <a href="https://github.com/proxystacksLab/pxs/releases">Releases</a>
</p>

<p align="left">
  <a href="https://github.com/proxystacksLab/pxs/actions/workflows/ci.yml"><img src="https://github.com/proxystacksLab/pxs/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <img src="https://img.shields.io/badge/Go-1.26%20stdlib%20(0%20deps)-00ADD8?logo=go&logoColor=white" alt="Go 1.26 Zero Dependencies" />
  <img src="https://img.shields.io/badge/binary-~8.6%20MB%20static%20(CGO__ENABLED%3D0)-0f766e" alt="Static Single Binary" />
  <img src="https://img.shields.io/badge/protocols-MCP%202025--06--18%20%7C%20ACP%20%7C%20LSP-1d4ed8" alt="Protocols" />
  <img src="https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows%20(amd64%20%26%20arm64)-374151" alt="Platforms" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-111827" alt="MIT License" /></a>
</p>

**ProxyStacks Code (`pxs`)** is an open-source, **zero-dependency (`go.mod` has `0` external packages, `CGO_ENABLED=0` static binary)** terminal coding agent written purely in the Go 1.26 standard library. It ships as a single `~8.6 MB` native executable with `<10 ms` cold start across macOS, Linux, and Windows (`amd64` & `arm64`) — no Node.js, Bun, or Python runtime required.

`pxs` natively pairs **3-slot hybrid multi-model routing (`Fast` / `Main` / `Plan`)** and sticky KV prompt caching on **[ProxyStacks](https://proxystacks.com)** (or any Anthropic/OpenAI-compatible endpoint) with 22+ built-in engineering tools, a warm-pooled pure-Go **LSP** client, full **MCP (`2025-06-18`)** client & server support, an IDE-ready **ACP** server, and atomic conversation + workspace rollback via off-repo **Shadow Git** snapshots.

---

## Key Highlights

- **100% Pure Go Standard Library (`0` External Dependencies)**: Every subsystem — Unix `termios` & Windows Kernel32 VT raw console, RFC 9562 UUIDv7, Myers LCS unified diffs, pure-Go PDF text extraction, and OAuth 2.1 + S256 PKCE — is built directly on Go's standard library.
- **3-Slot Hybrid Routing & Sticky KV Caching**:
  - **`Fast` Slot**: Handles high-frequency codebase exploration (`Agent[Explore]`), web summarization, background compaction precomputation, and prompt-hook checks at minimal cost and latency;
  - **`Main` Slot**: Drives primary code editing, debugging, and command verification;
  - **`Plan` Slot**: Automatically activates in read-only Plan Mode and `Agent[Plan]` for deep architectural reasoning;
  - Includes `X-ProxyStacks-Session-ID` sticky cache routing, automatic `429/5xx` `--fallback-model` failover, and real-time USD savings attribution (`/cost`).
- **3 Native Streaming Wire Drivers**: Built-in SSE drivers for Anthropic `/v1/messages` (adaptive thinking + 4-breakpoint ephemeral prompt caching), OpenAI `/v1/chat/completions`, and OpenAI `/v1/responses` (automatic V4A `ApplyPatch` mode for GPT-5 / Codex models).
- **Mid-Stream Concurrent Execution & Pure-Go LSP**:
  - `StreamingExecutor` runs concurrency-safe read-only tools (`Read`, `Glob`, `Grep`, `LSP`, `Diagnostics`) immediately as tool blocks arrive mid-stream;
  - Multimodal `Read` supports line-ranged source files, PNG/JPEG/GIF/WebP images, pure-Go PDF extraction, and Jupyter `.ipynb` notebooks;
  - Warm-pooled `LSP` tool provides semantic `definition`, `references`, `hover`, `documentSymbol`, `workspaceSymbol`, `implementation`, `diagnostics`, and `rename_preview`.
- **Full Protocol Interoperability (MCP + ACP + Stream-JSON SDK)**:
  - **MCP `2025-06-18` Client & Server**: Supports `Stdio`, `StreamableHTTP`, legacy `HTTP+SSE`, OAuth 2.1 + PKCE, `roots`, explicit-approval `sampling`, `elicitation`, `resources`, and `prompts` — plus `pxs mcp serve [--read-only]` to expose `pxs` tools as an MCP server;
  - **ACP Server (`pxs acp`)**: JSON-RPC 2.0 Agent Client Protocol server for Zed, VS Code, and Neovim with `fs/*` unsaved buffer and `terminal/*` delegation;
  - **Bidirectional `stream-json` SDK**: `--input-format stream-json --output-format stream-json` NDJSON control plane for CI/CD and multi-agent orchestrators.
- **Atomic Time-Travel Rollback & 4-Stage Compaction**:
  - **CRC32 NDJSON DAG Store + Off-Repo Shadow Git**: Never pollutes your repository's `.git` history; supports `/undo` (`Ctrl+Z`), persistent `/rewind` across conversation & workspace files, and lossless `/fork` session branching;
  - **4-Stage Context Compaction**: `>30 KB` disk blob offload → stale tool microcompaction → async background precompute at `65%` capacity → `<analysis>`-verified structured summary at `85%`.
- **Defense-in-Depth Permissions & OS Sandboxing**: Shell AST static analyzer, `deny > ask > allow` rule precedence, protected `.git/hooks` & `.pxs/` governance guards (preventing cloned repos from silently enabling `bypass`), and OS sandboxes on macOS (`sandbox-exec` Seatbelt) and Linux (`bwrap`).

---

## Installation

### 1. One-Line Installer (Recommended)

**macOS & Linux (`amd64` / `arm64`)**:

```sh
curl -fsSL https://raw.githubusercontent.com/proxystacksLab/pxs/main/scripts/install.sh | sh
```

**Windows PowerShell (`amd64` / `arm64`)**:

```powershell
irm https://raw.githubusercontent.com/proxystacksLab/pxs/main/scripts/install.ps1 | iex
```

### 2. Install via `go install` (Go `1.26+`)

```bash
CGO_ENABLED=0 go install github.com/proxystacksLab/pxs/cmd/pxs@latest
```

### 3. Build from Source

```bash
git clone https://github.com/proxystacksLab/pxs.git
cd pxs
make build
./bin/pxs version
```

---

## Quick Start

```bash
# Authenticate via OAuth device flow or API key (saved with 0600 permissions to ~/.pxs/credentials.json)
pxs login
pxs login --key sk-pxs-...

# Or configure via environment variables
export PROXYSTACKS_API_KEY="sk-pxs-..."
export PROXYSTACKS_BASE_URL="https://proxystacks.com"

# Verify environment, sandbox backend, gateway connectivity, MCP, and AGENTS.md
pxs doctor

# Launch coding sessions
pxs                         # Start interactive terminal UI (TUI)
pxs -c                      # Continue most recent session in current directory
pxs -w feature-auth         # Launch inside an isolated Git worktree (.pxs/worktrees/feature-auth)
pxs -p "Run tests and fix failures"  # Headless mode (also accepts piped stdin)

# Ecosystem & operations subcommands
pxs connect                 # Configure Claude Code / OpenCode / Codex / Cline for ProxyStacks
pxs bench                   # Benchmark slot TTFT, tok/s throughput, and tool-call accuracy
pxs share --upload          # Export secret-redacted dark-theme HTML session replay
pxs mcp serve --read-only   # Expose pxs code & semantic tools over MCP stdio
pxs acp                     # Start JSON-RPC 2.0 ACP server over stdio for Zed / VS Code / Neovim
pxs update                  # Self-update with SHA-256 checksum verification
```

---

## 3-Slot Routing Presets (`--preset` / `/preset`)

| Preset | `Fast` Slot (Explore / Compact) | `Main` Slot (Coding) | `Plan` Slot (Architecture) | Best For |
| :--- | :--- | :--- | :--- | :--- |
| **`hybrid`** *(default)* | `deepseek-v4.1-flash` | `claude-sonnet-4-6` | `claude-opus-4-6` | Daily production coding with high cache & routing savings |
| **`flagship`** | `claude-haiku-4-5-20251001` | `claude-opus-4-6` | `claude-opus-4-6` | Deep complex refactoring across uniform Anthropic wire |
| **`codex-hybrid`** | `deepseek-v4.1-flash` | `gpt-5.3-codex` | `claude-opus-4-6` | OpenAI Responses API + V4A `ApplyPatch` multi-file workflows |
| **`turbo-cn`** | `deepseek-v4.1-flash` | `deepseek-v4` | `qwen3-coder-plus` | Ultra-low-cost high-throughput batch engineering |

---

## Open `AGENTS.md` & `.pxs/` Configuration

`pxs` adopts the cross-tool open **`AGENTS.md`** standard (`AGENT.md` supported as an alias, with recursive `@path/to/file.md` includes) and organizes project/user customizations cleanly under `.pxs/`:

- **Instructions**: `~/.pxs/AGENTS.md`, ancestor & workspace `AGENTS.md` / `AGENT.md`, `.pxs/rules/*.md`, `AGENTS.local.md`
- **Skills**: `~/.pxs/skills/<name>/SKILL.md` and `.pxs/skills/<name>/SKILL.md` (with `allowed-tools` frontmatter support)
- **Custom Slash Commands**: `~/.pxs/commands/*.md` and `.pxs/commands/*.md` (`$ARGUMENTS` expansion)
- **Custom Subagents**: `~/.pxs/agents/*.md` and `.pxs/agents/*.md` (per-agent `model`, `tools`, and `prompt`)
- **Output Styles**: `~/.pxs/output-styles/*.md` and `.pxs/output-styles/*.md` (`default`, `explanatory`, `learning`, or custom)
- **Permissions & 9 Lifecycle Hooks**: `~/.pxs/settings.json`, `.pxs/settings.json`, `.pxs/settings.local.json` (`PreToolUse`, `PostToolUse`, `UserPromptSubmit`, `SessionStart`, `SessionEnd`, `PreCompact`, `SubagentStop`, `Notification`, `Stop` — supporting both `command` and `prompt` hooks)
- **MCP Servers**: `~/.pxs/mcp.json`, `.mcp.json`, `.pxs/mcp.json`

---

## Development

```bash
make lint           # Verify gofmt formatting and CGO_ENABLED=0 go vet
make test           # Run full pure-Go test suite
make race           # Run test suite under Go race detector (-race)
make release-local  # Cross-compile 6 OS/Arch release binaries + SHA-256 checksums
```

---

## License

Released under the [MIT License](./LICENSE). Copyright © 2026 [ProxyStacks](https://proxystacks.com).
