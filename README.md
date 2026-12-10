# ProxyStacks Code (`pxs`)

<p align="left">
  <strong>简体中文</strong> · <a href="./README.en.md">English</a> · <a href="https://proxystacks.com">ProxyStacks 官网</a> · <a href="https://github.com/proxystacksLab/pxs/releases">下载二进制 (Releases)</a>
</p>

<p align="left">
  <a href="https://github.com/proxystacksLab/pxs/actions/workflows/ci.yml"><img src="https://github.com/proxystacksLab/pxs/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <img src="https://img.shields.io/badge/Go-1.26%20stdlib%20(0%20deps)-00ADD8?logo=go&logoColor=white" alt="Go 1.26 Zero Dependencies" />
  <img src="https://img.shields.io/badge/binary-~8.6%20MB%20static%20(CGO__ENABLED%3D0)-0f766e" alt="Static Single Binary" />
  <img src="https://img.shields.io/badge/protocols-MCP%202025--06--18%20%7C%20ACP%20%7C%20LSP-1d4ed8" alt="Protocols" />
  <img src="https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows%20(amd64%20%26%20arm64)-374151" alt="Platforms" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-111827" alt="MIT License" /></a>
</p>

**ProxyStacks Code (`pxs`)** 是一款 **100% 基于 Go 标准库自研（`go.mod` 零第三方依赖，`CGO_ENABLED=0` 纯静态单文件）** 的开源终端智能编程 Agent。无需安装 Node.js、Bun 或 Python 运行时，单个 `~8.6 MB` 静态二进制即可在 macOS、Linux 与 Windows（`amd64` / `arm64`）终端毫秒级冷启动。

`pxs` 原生支持 **[ProxyStacks](https://proxystacks.com)** 的 `Fast / Main / Plan` **三槽位混合多模型路由** 与粘性 KV 提示词缓存（兼容任意 Anthropic / OpenAI 标准网关），内置 22+ 编程与语义工具、纯 Go **LSP** 语言服务器池、双向 **MCP (`2025-06-18`)** 客户端与服务端、面向 IDE 的 **ACP** 协议服务端，以及基于离仓 **Shadow Git** 的会话与文件原子回滚。

---

## 核心特性

- **零外部依赖 · 纯静态单二进制**：全仓 `0` 第三方依赖（连终端 Raw 模式、Windows Kernel32 VT 控制台、UUIDv7、Myers Diff、PDF 文本提取、OAuth 2.1 + PKCE 均由 Go 1.26 标准库原生实现），无供应链膨胀与运行时环境冲突。
- **三槽位混合模型路由与粘性 KV 缓存**：
  - **`Fast` 槽位**：自动承载代码库高频探索（`Agent[Explore]`）、网页摘要、上下文后台预压缩与 Prompt Hook 校验；
  - **`Main` 槽位**：承载主力代码读写、重构与命令验证；
  - **`Plan` 槽位**：在只读规划模式（`Plan Mode`）与架构设计子代理（`Agent[Plan]`）中自动切换至旗舰推理模型；
  - 支持 `X-ProxyStacks-Session-ID` 粘性前缀缓存断点、`--fallback-model` 故障自动降级（429/5xx）以及实时美元成本与节省归因统计（`/cost`）。
- **三大原生流式模型协议**：内置 Anthropic `/v1/messages`（含 Adaptive Thinking 与 4 断点 Ephemeral Cache）、OpenAI `/v1/chat/completions` 与 OpenAI `/v1/responses`（针对 GPT-5 / Codex 自动切换 V4A `ApplyPatch` 补丁模式）流式 SSE 驱动。
- **流中并发工具引擎与纯 Go LSP 代码智能**：
  - `StreamingExecutor` 在模型流式输出尚未结束时即可并发执行只读工具（`Read`、`Glob`、`Grep`、`LSP`、`Diagnostics`）；
  - 多模态 `Read` 原生支持代码行区间、PNG/JPEG/GIF/WebP 图像视觉输入、纯 Go PDF 文本解析与 Jupyter `.ipynb` 单元格读取；
  - 内置热驻 `LSP` 进程池，开箱支持 `definition`、`references`、`hover`、`documentSymbol`、`workspaceSymbol`、`implementation`、`diagnostics` 与 `rename_preview`。
- **全生态协议互通（MCP + ACP + Stream-JSON SDK）**：
  - **MCP 客户端与服务端**：完整支持 `Stdio`、`StreamableHTTP`、旧版 `HTTP+SSE`、OAuth 2.1 + S256 PKCE、`roots`、`sampling`（强制显式审批）、`elicitation`、`resources` 与 `prompts`；同时支持 `pxs mcp serve [--read-only]` 将 `pxs` 自身作为 MCP 服务端暴露给外部工具；
  - **ACP 服务端（`pxs acp`）**：供 Zed、VS Code、Neovim 等编辑器接入，支持 `fs/*` 未保存缓冲区读写委托与 `terminal/*` 终端托管；
  - **双向 `stream-json` SDK**：通过 `--input-format stream-json --output-format stream-json` 提供 NDJSON 双向流式控制面，便于 CI/CD 与上层编排器集成。
- **原子级时空回滚与 4 阶段无损上下文压缩**：
  - **DAG 会话存储 + 离仓 Shadow Git**：绝不污染项目自身的 `.git` 历史；支持 `/undo`（`Ctrl+Z`）、`/rewind` 任意历史检查点回滚（对话与工作区文件同步复原）以及 `/fork` 无损会话分叉；
  - **4 阶段上下文压缩流水线**：`>30 KB` 大输出自动落盘预览 → 陈旧工具结果微压缩（Microcompact）→ `65%` 水位后台异步预计算 → `85%` 水位 `<analysis>` 校验式结构化摘要。
- **纵深安全边界与操作系统沙箱**：内置 Bash/POSIX AST 命令静态分析器、`deny > ask > allow` 细粒度权限引擎、`.git/hooks` 与 `.pxs/` 治理目录写保护（禁止共享仓库配置静默开启 `bypass`），以及 macOS Seatbelt (`sandbox-exec`) 与 Linux Bubblewrap (`bwrap`) 内核沙箱。

---

## 安装指南

### 1. 一键脚本安装（推荐）

**macOS / Linux（`amd64` & `arm64`）**：

```sh
curl -fsSL https://raw.githubusercontent.com/proxystacksLab/pxs/main/scripts/install.sh | sh
```

**Windows PowerShell（`amd64` & `arm64`）**：

```powershell
irm https://raw.githubusercontent.com/proxystacksLab/pxs/main/scripts/install.ps1 | iex
```

> 安装脚本会自动拉取对应架构发行包并校验 `checksums.txt`（SHA-256）。可通过 `PXS_VERSION=v0.1.0` 或 `PXS_INSTALL_DIR` 自定义安装版本与目录。

### 2. 使用 `go install` 安装（需 Go `1.26+`）

```bash
CGO_ENABLED=0 go install github.com/proxystacksLab/pxs/cmd/pxs@latest
```

### 3. 从源码编译

```bash
git clone https://github.com/proxystacksLab/pxs.git
cd pxs
make build
./bin/pxs version
```

---

## 快速上手

### 1. 登录或配置网关密钥

```bash
# 方式 A：通过交互式命令或直接传入密钥登录（凭证以 0600 权限保存至 ~/.pxs/credentials.json）
pxs login
pxs login --key sk-pxs-...

# 方式 B：通过环境变量配置（兼容任意 OpenAI / Anthropic 标准网关）
export PROXYSTACKS_API_KEY="sk-pxs-..."
export PROXYSTACKS_BASE_URL="https://proxystacks.com"

# 运行环境与连通性一键体检
pxs doctor
```

### 2. 启动编码会话

```bash
pxs                         # 启动交互式 TUI 终端界面
pxs -c                      # 续接当前工作区最近一次会话（或 pxs -r <session_id>）
pxs -w feature-auth         # 在隔离的 Git Worktree (.pxs/worktrees/feature-auth) 中启动会话
pxs -p "分析项目架构并运行测试" # 无头单次执行模式（支持管道：git diff | pxs -p "审阅改动"）
```

### 3. 生态桥接与运维子命令

```bash
pxs connect                 # 一键将本机 Claude Code / OpenCode / Codex / Cline 接入网关（自动 .bak 备份）
pxs bench                   # 并发实测各槽位模型 TTFT 首字延迟、tok/s 吞吐率与工具调用准确率
pxs share --upload          # 导出自动脱敏的暗色 HTML 会话回放页面
pxs config list             # 查看/修改全局或项目级配置（支持 get / set / unset）
pxs mcp add fs npx -y @modelcontextprotocol/server-filesystem .
pxs mcp serve --read-only   # 将 pxs 核心代码检索与语义工具作为 MCP stdio 服务端暴露
pxs acp                     # 启动 JSON-RPC 2.0 ACP 服务端（接入 Zed / VS Code / Neovim）
pxs update                  # 检查 GitHub Releases 并验签原地自更新
pxs completion zsh          # 生成 bash / zsh / fish / powershell 自动补全脚本
```

---

## 三槽位混合路由预设（`--preset` / `/preset`）

| 预设名称 | `Fast` 槽位（探索 / 预压缩） | `Main` 槽位（主力编码） | `Plan` 槽位（架构规划） | 适用场景 |
| :--- | :--- | :--- | :--- | :--- |
| **`hybrid`**（默认） | `deepseek-v4.1-flash` | `claude-sonnet-4-6` | `claude-opus-4-6` | 兼顾顶级代码质量与极致探索性价比 |
| **`flagship`** | `claude-haiku-4-5-20251001` | `claude-opus-4-6` | `claude-opus-4-6` | 复杂核心模块攻坚与全系 Anthropic 缓存 |
| **`codex-hybrid`** | `deepseek-v4.1-flash` | `gpt-5.3-codex` | `claude-opus-4-6` | OpenAI Responses API + V4A `ApplyPatch` 多文件补丁流 |
| **`turbo-cn`** | `deepseek-v4.1-flash` | `deepseek-v4` | `qwen3-coder-plus` | 超低成本高吞吐批量重构与测试生成 |

可在启动时通过 `--preset <name>`、`-m <model>`、`--fallback-model <model>` 指定，或在 TUI 内随时通过 `/preset` 与 `/model [fast|main|plan] <id>` 热切换。

---

## 交互式终端（TUI）速查

### 快捷键与输入前缀

| 快捷键 / 前缀 | 功能说明 |
| :--- | :--- |
| `Shift+Tab` | 循环切换 4 种权限模式：`default`（默认审批）→ `auto-edit`（自动读写工作区）→ `plan`（只读规划）→ `bypass` |
| `Ctrl+R` | 历史提示词反向模糊搜索 |
| `Ctrl+G` | 调用外部编辑器（`$VISUAL` / `$EDITOR` / `vi` / Windows `notepad`）编辑长提示词 |
| `Ctrl+V` | 粘贴剪贴板中的 PNG 截图（自动作为多模态视觉块发送）或多行文本（自动折叠为 `[Pasted text #1 +N lines]` 芯片） |
| `Ctrl+O` | 实时展开 / 折叠模型推理思考流（Thinking Trace） |
| `Ctrl+Z` | 原子撤销上一轮对话及对应的工作区文件修改 |
| `! <cmd>` | 直接在当前工作区执行本地 Shell 命令并将输出注入会话上下文 |
| `@path` | 模糊搜索并补全工作区文件路径或图片 |
| `# <note>` | 将项目规范快速追加至工作区 `./AGENTS.md` |

### 常用斜杠命令

- **核心会话与上下文**：`/init`（扫描仓库生成 `AGENTS.md`）、`/mode`、`/preset`、`/model`、`/effort`、`/compact`、`/context`、`/cost`、`/btw <问题>`（零历史污染旁白快问）、`/copy [all|code|N]`、`/rename`、`/fork`、`/export`、`/share`、`/clear`、`/exit`
- **快照、代码审阅与工作流**：`/diff`、`/undo`、`/rewind`、`/review`、`/commit`、`/pr-comments`、`/security-review`、`/todo`、`/bashes`
- **个性化与系统运维**：`/vim [on|off]`（内置完整 Vim 模态编辑器与 64 步撤销栈）、`/theme [dark|light|daltonized]`、`/output-style`、`/statusline`、`/terminal-setup`、`/sandbox`、`/permissions`、`/hooks`、`/agents`、`/mcp`、`/add-dir`、`/memory`、`/status`、`/config`、`/doctor`、`/login`、`/logout`

---

## 开放标准 `AGENTS.md` 与 `.pxs/` 配置体系

`pxs` 原生遵循跨工具开放标准 **`AGENTS.md`**（兼容别名 `AGENT.md`，支持 `@path/to/doc.md` 递归引用），并将所有扩展配置收纳于清晰的 `.pxs/` 目录：

| 配置维度 | 用户全局路径（`~/.pxs/` 或 `$PXS_HOME`） | 项目级路径 |
| :--- | :--- | :--- |
| **项目规范指令** | `~/.pxs/AGENTS.md` | 工作区及祖先目录 `AGENTS.md`（或 `AGENT.md`）、`.pxs/rules/*.md`、`AGENTS.local.md` |
| **技能（Skills）** | `~/.pxs/skills/<name>/SKILL.md` | `.pxs/skills/<name>/SKILL.md`（支持 Frontmatter `allowed-tools` 动态授权） |
| **自定义斜杠命令** | `~/.pxs/commands/*.md` | `.pxs/commands/*.md`（支持 `$ARGUMENTS` 参数注入与子目录命名空间） |
| **自定义子代理** | `~/.pxs/agents/*.md` | `.pxs/agents/*.md`（可定制独立 `model`、`tools` 白名单与角色 `prompt`） |
| **输出风格** | `~/.pxs/output-styles/*.md` | `.pxs/output-styles/*.md`（内置 `default`、`explanatory`、`learning`） |
| **权限与生命周期 Hooks** | `~/.pxs/settings.json` | `.pxs/settings.json`、`.pxs/settings.local.json` |
| **MCP 服务器配置** | `~/.pxs/mcp.json` | `.mcp.json`、`.pxs/mcp.json` |

`.pxs/settings.json` 示例（支持 `PreToolUse`、`PostToolUse`、`UserPromptSubmit`、`SessionStart`、`SessionEnd`、`PreCompact`、`SubagentStop`、`Notification`、`Stop` 共 9 类生命周期事件，同时支持 `command` 脚本钩子与 `prompt` 模型判官钩子）：

```json
{
  "permissions": {
    "allow": ["Bash(go test:*)", "Bash(make lint)"],
    "ask": ["Bash(git commit:*)"],
    "deny": ["Bash(git push --force:*)", "Read(.env*)"],
    "defaultMode": "default",
    "additionalDirectories": ["../shared-proto"]
  },
  "model": "claude-sonnet-4-6",
  "outputStyle": "default",
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "Edit|MultiEdit|Write",
        "hooks": [{ "type": "command", "command": "gofmt -s -w ." }]
      }
    ]
  }
}
```

---

## 命令行参数参考

```text
--preset hybrid|flagship|codex-hybrid|turbo-cn   选择 Fast/Main/Plan 三槽位路由预设
-m, --model <id>                                 覆盖主槽位（Main）模型 ID
--fallback-model <id>                            主模型持续 429/5xx 时自动切换的备用模型
--base-url <url>                                 自定义 API 网关地址（默认 https://proxystacks.com）
--wire auto|anthropic|openai|responses           指定底层流式协议（默认 auto 自动识别）
--mode default|auto-edit|plan|bypass             设置会话权限模式（快捷标志：--auto-edit / --plan / --bypass）
--sandbox / --no-sandbox                         开启或关闭 OS 内核命令沙箱（macOS Seatbelt / Linux bwrap）
--effort low|medium|high|max|off|auto            控制模型思考预算强度
--json-schema '<json>'                           在 -p 无头模式下强制模型输出符合该 JSON Schema 的结构
--input-format text|stream-json                  输入协议；stream-json 启用双向 NDJSON SDK 控制流
--output-format text|json|stream-json            无头模式输出格式
-r, --resume <id> / -c, --continue               恢复指定历史会话 / 续接当前目录最近会话
--fork-session                                   配合 -r/-c 使用，在恢复时分叉出全新会话分支
--session-id <uuid>                              为新会话指定固定 UUID
-w, --worktree [ --worktree=<name> ]             在隔离的 Git Worktree (.pxs/worktrees/<slug>) 中工作
--agent <name>                                   使用指定的自定义 Agent 启动主会话
--tools <list>                                   限定启用的内置核心工具集（如 "Bash,Read,Edit"）
--allowedTools / --disallowedTools <rules>       追加会话级工具允许 / 拒绝规则
--permission-prompt-tool <mcp__server__tool>     在无头 / stream-json 模式下委托指定 MCP 工具执行权限审批
--system-prompt <text> / --system-prompt-file <p> 替换默认静态内核提示词
--append-system-prompt <text>                    追加自定义系统级指令
--add-dir <dir>                                  额外授权可访问的工作目录（可重复指定）
--mcp-config <file> / --settings <file>          加载额外的 MCP 或 settings 配置文件
--max-turns <n>                                  单次请求最大智能体循环轮数（默认 80）
--verbose / -d, --debug [ --debug=<filter> ]     输出详细执行过程或写入分类调试日志
-C, --cwd <dir>                                  切换目标工作目录后运行
```

---

## 代码架构概览

```text
pxs/
├── cmd/pxs/                 # CLI 入口、双向 stream-json SDK 与 login/connect/bench/mcp/acp/update 等子命令
├── internal/
│   ├── ir/                  # 超集消息与内容块 IR（保留 thinking 签名、cache_control 断点、多模态图像块）
│   ├── config/              # 三槽位预设、凭证加载、环境变量与实时 CostBreakdown 成本归因
│   ├── provider/            # Anthropic Messages / OpenAI Chat / OpenAI Responses 三协议原生 SSE 驱动与路由器
│   ├── engine/              # 会话主循环、双断点内核提示词、子代理编排（Explore / Plan / Fork / Worktree）
│   ├── compact/             # 4 阶段非破坏性上下文压缩流水线（大对象落盘、微压缩、异步预计算、结构化摘要）
│   ├── tool/                # StreamingExecutor 流中并发执行器、延迟工具按需检索索引与 built-in 22+ 内置工具（含纯 Go LSP）
│   ├── mcp/                 # MCP 2025-06-18 客户端（Stdio/StreamableHTTP/SSE/OAuth 2.1 PKCE）与 stdio 服务端
│   ├── acp/                 # 面向 IDE 的 JSON-RPC 2.0 Agent Client Protocol 服务端（含 fs/* 与 terminal/* 委托）
│   ├── permission/          # Shell AST 静态安全分析器、allow/ask/deny 规则引擎与 OS 沙箱封装
│   ├── projectctx/          # AGENTS.md 递归加载、Skills、自定义命令、子代理定义与 9 类生命周期 Hooks
│   ├── store/               # CRC32 校验型 NDJSON DAG 会话存储与离仓 Shadow Git 快照回滚引擎
│   ├── share/               # 敏感凭证自动脱敏与独立暗色 HTML 会话回放生成器
│   ├── tui/                 # 跨平台零依赖内联终端 UI（Unix termios + Windows Kernel32、/vim 编辑、粘贴折叠芯片）
│   └── pkg/                 # 纯标准库基础组件：uuidv7、udiff（Myers LCS）、glob（.gitignore 感知）、shell
└── scripts/                 # 跨平台 SHA-256 验签安装脚本（install.sh & install.ps1）
```

---

## 开发与验证

```bash
make lint           # 检查 gofmt 格式与 CGO_ENABLED=0 go vet 静态分析
make test           # 纯静态模式运行全量单元测试
make race           # 开启 Go 竞态检测器（-race）运行全量测试套件
make release-local  # 本地交叉编译 darwin/linux/windows × amd64/arm64 六平台产物与校验和
```

---

## 开源协议

本项目基于 [MIT License](./LICENSE) 开源。Copyright © 2026 [ProxyStacks](https://proxystacks.com).
