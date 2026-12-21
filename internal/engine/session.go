package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/compact"
	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/mcp"
	"github.com/proxystacksLab/pxs/internal/permission"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/store"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

const (
	continuationNudge      = "Your previous response hit max_tokens before completing. Continue directly from exact point of cutoff without repeating completed parts."
	promptHookSystemPrompt = "You are a strict lifecycle hook evaluator for a coding agent. Evaluate the hook prompt against the JSON event input and respond with ONLY a single JSON object: {\"ok\": true} to allow, or {\"ok\": false, \"reason\": \"...\"} to block."
)

// SessionEngine owns the full lifecycle of an interactive, headless, or ACP coding session.
type SessionEngine struct {
	Cfg        *config.Config
	Store      *store.DAGStore
	Shadow     *store.ShadowGit
	Router     *provider.Router
	Policy     *permission.Policy
	Tracker    *tool.FileStateTracker
	Registry   *tool.Registry
	ExtraIndex *tool.ExtraIndex
	TodoTool   *builtin.TodoTool
	Compat     *projectctx.Bundle
	Compactor  *compact.Pipeline
	MCP        *mcp.Manager
	Shells     *builtin.ShellManager
	LSP        *builtin.LSPManager

	bashTool        *builtin.BashTool
	mu              sync.Mutex
	sessionMeta     *store.SessionMeta
	steerQueue      []string
	totalUsage      ir.Usage
	totalCost       ir.CostBreakdown
	initialSnap     string
	turnSnapshots   []turnCheckpoint
	mcpCancel       context.CancelFunc
	askUserHandler  func(ctx context.Context, question string, options []string) (string, error)
	clientFS        tool.ClientFS
	sessionStarted  bool
	sessionEndFired bool
	resumed         bool
	subagentMu      sync.Mutex
	subagents       map[string]*subagentRun
	debugMu         sync.Mutex
}

type turnCheckpoint struct {
	prevHeadEntryID string
	gitTreeHash     string
	promptPreview   string
}

// Options configures a new or resumed SessionEngine.
type Options struct {
	ResumeSessionID string
	Title           string
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func normalizeAdditionalDir(workDir, dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(workDir, dir)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return filepath.Clean(dir)
}

func applySettingsToConfig(cfg *config.Config, settings projectctx.Settings) {
	if len(settings.Env) > 0 {
		if cfg.Env == nil {
			cfg.Env = make(map[string]string, len(settings.Env))
		}
		for key, value := range settings.Env {
			if strings.TrimSpace(key) == "" {
				continue
			}
			cfg.Env[key] = value
			if _, exists := os.LookupEnv(key); !exists {
				_ = os.Setenv(key, value)
			}
		}
	}

	// PermDefault is also the zero/default value, so it cannot represent an explicit
	// CLI choice in the current CLI parser; treat it as unset for settings precedence.
	if cfg.PermissionMode == config.PermDefault && settings.Permissions.DefaultMode != "" {
		if mode, ok := config.NormalizePermissionMode(settings.Permissions.DefaultMode); ok {
			cfg.PermissionMode = mode
		}
	}

	if settings.Model != "" && mainSlotIsPresetDefault(cfg.Slots.Main) {
		cfg.Slots.Main = settings.Model
	}
	if cfg.OutputStyle == "" && settings.OutputStyle != "" {
		cfg.OutputStyle = settings.OutputStyle
	}
	if cfg.StatusLine == nil && settings.StatusLine != nil {
		cp := *settings.StatusLine
		cfg.StatusLine = &cp
	}
	for _, dir := range settings.Permissions.AdditionalDirectories {
		if normalized := normalizeAdditionalDir(cfg.WorkDir, dir); normalized != "" {
			cfg.AdditionalDirs = appendUniqueString(cfg.AdditionalDirs, normalized)
		}
	}
}

func mainSlotIsPresetDefault(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return true
	}
	for _, preset := range config.BuiltinPresets {
		if model == preset.Main {
			return true
		}
	}
	return false
}

func looksLikeUUID(s string) bool {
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
			if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
				return false
			}
		}
	}
	return true
}

func prepareSessionIDOverride(dataDir, workDir, title, preset, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	if !looksLikeUUID(sessionID) {
		return fmt.Errorf("session id override %q does not look like a UUID", sessionID)
	}
	sessDir := filepath.Join(dataDir, "sessions")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return err
	}
	indexPath := filepath.Join(sessDir, "index.json")
	var list []*store.SessionMeta
	if raw, err := os.ReadFile(indexPath); err == nil {
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, meta := range list {
		if meta != nil && meta.ID == sessionID {
			return fmt.Errorf("session id %q already exists", sessionID)
		}
	}
	now := time.Now().UTC()
	if title == "" {
		title = "Untitled Session"
	}
	list = append([]*store.SessionMeta{{
		ID:         sessionID,
		CWD:        workDir,
		Title:      title,
		PresetMode: preset,
		CreatedAt:  now,
		UpdatedAt:  now,
	}}, list...)
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", indexPath, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, indexPath)
}

func NewSessionEngine(cfg *config.Config, opts Options) (*SessionEngine, error) {
	settings := projectctx.LoadSettings(cfg.WorkDir, cfg.SettingsPaths)
	applySettingsToConfig(cfg, settings)
	usingSessionOverride := opts.ResumeSessionID == "" && strings.TrimSpace(cfg.SessionIDOverride) != ""
	if usingSessionOverride {
		if err := prepareSessionIDOverride(cfg.DataDir, cfg.WorkDir, opts.Title, cfg.Preset, strings.TrimSpace(cfg.SessionIDOverride)); err != nil {
			return nil, err
		}
	}

	dag, err := store.Open(cfg.DataDir)
	if err != nil {
		return nil, err
	}

	var meta *store.SessionMeta
	if opts.ResumeSessionID != "" {
		if existing, ok := dag.GetSession(opts.ResumeSessionID); ok {
			if cfg.ForkSession {
				forkedMeta, ferr := dag.ForkSession(opts.ResumeSessionID, opts.Title)
				if ferr != nil {
					return nil, ferr
				}
				meta = forkedMeta
			} else {
				meta = existing
			}
		} else {
			return nil, fmt.Errorf("session %q not found", opts.ResumeSessionID)
		}
	} else if usingSessionOverride {
		if existing, ok := dag.GetSession(strings.TrimSpace(cfg.SessionIDOverride)); ok {
			meta = existing
		} else {
			return nil, fmt.Errorf("session id override %q was not initialized", cfg.SessionIDOverride)
		}
	} else {
		meta, err = dag.CreateSession(cfg.WorkDir, opts.Title, cfg.Preset, "")
		if err != nil {
			return nil, err
		}
	}

	router := provider.NewRouter(cfg)
	router.RefreshCatalogAsync(context.Background())

	todoTool := builtin.NewTodoTool()
	shells := builtin.NewShellManager()
	lspMgr := builtin.NewLSPManager()
	bashTool := &builtin.BashTool{EnableSandbox: cfg.Sandbox, Shells: shells}
	reg := tool.NewRegistry(
		builtin.ReadTool{},
		builtin.WriteTool{},
		builtin.EditTool{},
		builtin.MultiEditTool{},
		builtin.ApplyPatchTool{},
		builtin.NotebookEditTool{},
		builtin.GlobTool{},
		builtin.GrepTool{},
		bashTool,
		&builtin.BashOutputTool{Shells: shells},
		&builtin.KillShellTool{Shells: shells},
		builtin.WebSearchTool{GatewayBaseURL: cfg.BaseURL, APIKey: cfg.APIKey},
		builtin.DiagnosticsTool{},
		builtin.LSPTool{Manager: lspMgr},
		builtin.AskUserTool{},
		todoTool,
	)
	extraIdx := tool.NewExtraIndex(reg)
	reg.RegisterCore(&tool.SearchExtraToolsTool{Index: extraIdx, DeferActivation: true})
	reg.RegisterCore(&tool.ExecuteExtraTool{Registry: reg})

	mcpMgr := mcp.NewManager()
	mcpMgr.ExtraConfigPaths = append([]string(nil), cfg.MCPConfigPaths...)
	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 6*time.Second)

	se := &SessionEngine{
		Cfg:         cfg,
		Store:       dag,
		Shadow:      store.NewShadowGit(cfg.DataDir, cfg.WorkDir),
		Router:      router,
		Policy:      permission.NewPolicy(cfg.PermissionMode, cfg.WorkDir),
		Tracker:     tool.NewFileStateTracker(),
		Registry:    reg,
		ExtraIndex:  extraIdx,
		TodoTool:    todoTool,
		Compat:      projectctx.LoadWithSettingsPaths(cfg.WorkDir, cfg.SettingsPaths),
		Compactor:   compact.NewPipeline(dag, router),
		MCP:         mcpMgr,
		Shells:      shells,
		LSP:         lspMgr,
		bashTool:    bashTool,
		mcpCancel:   mcpCancel,
		sessionMeta: meta,
		resumed:     opts.ResumeSessionID != "",
		subagents:   make(map[string]*subagentRun),
	}
	reg.RegisterCore(builtin.WebFetchTool{Summarizer: se.summarizeWebContent})
	reg.RegisterCore(builtin.EnterPlanModeTool{Policy: se.Policy})
	reg.RegisterCore(builtin.ExitPlanModeTool{Policy: se.Policy})
	reg.RegisterCore(builtin.SkillTool{Policy: se.Policy})
	reg.RegisterCore(&AgentTool{Parent: se})

	if se.Compat != nil {
		se.Compat.PromptEvaluator = se.evaluatePromptHook
	}
	if cfg.ToolsFilterSet {
		se.Registry.KeepOnly(cfg.ToolsWhitelist)
	}
	if strings.TrimSpace(cfg.AgentName) != "" {
		ag, ok := se.findAgent(cfg.AgentName)
		if !ok {
			_ = se.Close()
			return nil, fmt.Errorf("agent %q not found", cfg.AgentName)
		}
		if agPrompt := strings.TrimSpace(ag.Prompt); agPrompt != "" {
			if existing := strings.TrimSpace(cfg.AppendSystemPrompt); existing != "" {
				cfg.AppendSystemPrompt = agPrompt + "\n\n" + existing
			} else {
				cfg.AppendSystemPrompt = agPrompt
			}
		}
		if agModel := strings.TrimSpace(ag.Model); agModel != "" && mainSlotIsPresetDefault(cfg.Slots.Main) {
			switch strings.ToLower(agModel) {
			case "haiku", "fast":
				if cfg.Slots.Fast != "" {
					cfg.Slots.Main = cfg.Slots.Fast
				}
			case "opus", "plan":
				if cfg.Slots.Plan != "" {
					cfg.Slots.Main = cfg.Slots.Plan
				}
			case "inherit", "sonnet":
				// preserve default Main slot model
			default:
				cfg.Slots.Main = agModel
			}
		}
		if len(ag.Tools) > 0 && !cfg.ToolsFilterSet {
			se.Registry.KeepOnly(ag.Tools)
		}
	}

	se.Policy.AddRules(settings.Permissions.Allow, settings.Permissions.Deny)
	se.Policy.AddAskRules(settings.Permissions.Ask)
	for _, dir := range cfg.AdditionalDirs {
		se.Policy.AddWorkDir(dir)
	}
	se.Policy.AddRules(cfg.AllowedTools, cfg.DisallowedTools)
	for _, rule := range cfg.DisallowedTools {
		if r := strings.TrimSpace(rule); r != "" && !strings.Contains(r, "(") {
			reg.Disable(r)
		}
	}
	se.Compactor.OnBeforeCompact = func(ctx context.Context, sid, trigger string) {
		if se.Compat != nil {
			se.Compat.RunPreCompact(ctx, sid, trigger)
		}
	}

	if opts.ResumeSessionID != "" {
		se.restoreSessionMetricsLocked(meta)
	}
	se.wireMCPHandlers()
	go func() {
		defer mcpCancel()
		mcpMgr.ConnectAll(mcpCtx, cfg.WorkDir, extraIdx)
	}()

	se.debugf("session.start", "session=%s cwd=%s model=%s resumed=%t forked=%t", se.SessionID(), cfg.WorkDir, cfg.Slots.Main, se.resumed, opts.ResumeSessionID != "" && cfg.ForkSession)
	return se, nil
}

// Close terminates background shells, MCP connections, and subprocesses cleanly.
func (se *SessionEngine) Close() error {
	if se == nil {
		return nil
	}

	se.mu.Lock()
	fireSessionEnd := se.sessionStarted && !se.sessionEndFired && se.Compat != nil && se.sessionMeta != nil
	sessionID := ""
	if fireSessionEnd {
		se.sessionEndFired = true
		sessionID = se.sessionMeta.ID
	}
	se.mu.Unlock()
	if fireSessionEnd {
		hookCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		se.Compat.RunSessionEnd(hookCtx, sessionID, "exit")
		cancel()
	}

	se.cancelBackgroundSubagents()
	if se.Shells != nil {
		se.Shells.CloseAll()
	}
	if se.LSP != nil {
		se.LSP.CloseAll()
	}
	if se.mcpCancel != nil {
		se.mcpCancel()
	}
	if se.MCP != nil {
		return se.MCP.Close()
	}
	return nil
}

// SetSandbox toggles sandboxed bash execution for subsequent commands.
func (se *SessionEngine) SetSandbox(enabled bool) {
	if se == nil {
		return
	}
	se.mu.Lock()
	se.Cfg.Sandbox = enabled
	if se.bashTool != nil {
		se.bashTool.EnableSandbox = enabled
	}
	se.mu.Unlock()
}

func (se *SessionEngine) SessionID() string {
	se.mu.Lock()
	defer se.mu.Unlock()
	return se.sessionMeta.ID
}

// AddWorkDir permits an additional existing directory to be read and written like the workspace.
func (se *SessionEngine) AddWorkDir(dir string) error {
	normalized := normalizeAdditionalDir(se.Cfg.WorkDir, dir)
	if normalized == "" {
		return errors.New("work directory cannot be empty")
	}
	info, err := os.Stat(normalized)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", normalized)
	}
	se.mu.Lock()
	se.Cfg.AdditionalDirs = appendUniqueString(se.Cfg.AdditionalDirs, normalized)
	se.mu.Unlock()
	se.Policy.AddWorkDir(normalized)
	return nil
}

// SetAskUserHandler registers the active surface callback for AskUserQuestion tool prompts.
func (se *SessionEngine) SetAskUserHandler(fn func(ctx context.Context, question string, options []string) (string, error)) {
	se.mu.Lock()
	se.askUserHandler = fn
	se.mu.Unlock()
}

func (se *SessionEngine) askUserCallback() func(ctx context.Context, question string, options []string) (string, error) {
	se.mu.Lock()
	defer se.mu.Unlock()
	return se.askUserHandler
}

// SetClientFS installs the client-delegated text filesystem used by file tools.
func (se *SessionEngine) SetClientFS(fs tool.ClientFS) {
	se.mu.Lock()
	se.clientFS = fs
	se.mu.Unlock()
}

func (se *SessionEngine) clientFSCallback() tool.ClientFS {
	se.mu.Lock()
	defer se.mu.Unlock()
	return se.clientFS
}

// Steer enqueues a mid-turn user steering instruction to be injected cleanly before the next LLM step.
func (se *SessionEngine) Steer(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	se.mu.Lock()
	se.steerQueue = append(se.steerQueue, text)
	se.mu.Unlock()
}

func (se *SessionEngine) Totals() (ir.Usage, ir.CostBreakdown) {
	se.mu.Lock()
	defer se.mu.Unlock()
	c := se.totalCost
	if bal := se.Router.LastBalanceUSD(); bal != nil {
		c.RemainingBalanceUSD = *bal
	}
	return se.totalUsage, c
}

// RunTurn executes a complete agentic query loop (streaming SSE + parallel tools + compaction + recovery).
func (se *SessionEngine) RunTurn(
	ctx context.Context,
	userPrompt string,
	emit func(ir.EngineEvent),
	approve tool.ApprovalHandler,
) error {
	sessionID := se.SessionID()
	se.debugf("turn.start", "session=%s prompt_bytes=%d", sessionID, len(userPrompt))

	var hookContexts []string
	if se.Compat != nil {
		if se.Compat.PromptEvaluator == nil {
			se.Compat.PromptEvaluator = se.evaluatePromptHook
		}
		se.mu.Lock()
		firstTurn := !se.sessionStarted
		se.sessionStarted = true
		resumed := se.resumed
		se.mu.Unlock()
		if firstTurn {
			source := "startup"
			if resumed {
				source = "resume"
			}
			if out := strings.TrimSpace(se.Compat.RunSessionStart(ctx, sessionID, source)); out != "" {
				hookContexts = append(hookContexts, out)
			}
		}
		extra, err := se.Compat.RunUserPromptSubmitWithContext(ctx, sessionID, userPrompt)
		if err != nil {
			if emit != nil {
				emit(ir.EngineEvent{
					Type:      ir.EventError,
					SessionID: sessionID,
					Err:       err,
					ErrorMsg:  err.Error(),
				})
			}
			return err
		}
		if s := strings.TrimSpace(extra); s != "" {
			hookContexts = append(hookContexts, s)
		}
		if approve != nil && len(se.Compat.NotificationHooks) > 0 {
			origApprove := approve
			compat := se.Compat
			approve = func(actx context.Context, req ir.ApprovalRequest) ir.ApprovalDecision {
				go compat.RunNotification(context.Background(), sessionID, "pxs needs your permission to use "+req.ToolName)
				return origApprove(actx, req)
			}
		}
	}

	// Capture the pre-turn ShadowGit tree synchronously (bounded) so the user entry
	// itself is a durable rewind checkpoint across session resumes.
	snapCtx, snapCancel := context.WithTimeout(context.Background(), 3*time.Second)
	treeHash, _ := se.Shadow.Capture(snapCtx)
	snapCancel()

	if curMeta, ok := se.Store.GetSession(sessionID); ok {
		if curMeta.Title == "Untitled Session" && strings.TrimSpace(userPrompt) != "" {
			title := strings.TrimSpace(strings.ReplaceAll(userPrompt, "\n", " "))
			if len(title) > 60 {
				title = title[:57] + "..."
			}
			_ = se.Store.UpdateTitle(sessionID, title)
		}
	}

	wirePrompt, imageBlocks := expandAtFileRefs(se.Cfg.WorkDir, se.Cfg.DataDir, se.Tracker, userPrompt)
	if len(hookContexts) > 0 {
		wirePrompt += "\n\n<system-reminder>\n" + strings.Join(hookContexts, "\n\n") + "\n</system-reminder>"
	}
	userMsg := ir.NewUserText(uuidv7.New(), wirePrompt)
	userMsg.Content = append(userMsg.Content, imageBlocks...)
	persistedUser, err := se.Store.Append(sessionID, store.Entry{
		Kind:        ir.EntryMessage,
		Message:     &userMsg,
		GitTreeHash: treeHash,
	})
	if err != nil {
		return err
	}

	se.mu.Lock()
	if se.initialSnap == "" && treeHash != "" {
		se.initialSnap = treeHash
	}
	se.turnSnapshots = append(se.turnSnapshots, turnCheckpoint{
		prevHeadEntryID: persistedUser.ParentID,
		gitTreeHash:     treeHash,
		promptPreview:   userPrompt,
	})
	se.mu.Unlock()

	// Kick off non-blocking ProxyStacks balance check
	se.Router.FetchBalanceAsync(ctx, func(bal float64) {
		if emit != nil {
			emit(ir.EngineEvent{
				Type:       ir.EventBalanceUpdate,
				SessionID:  sessionID,
				BalanceUSD: &bal,
			})
		}
	})

	maxTurns := se.Cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 80
	}

	maxTokenRetries := 0
	reactiveCompacted := false

	for turn := 1; turn <= maxTurns; turn++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Drain any mid-turn user steering messages
		for _, steered := range se.drainSteer() {
			sm := ir.NewUserText(uuidv7.New(), steered)
			_, _ = se.Store.Append(sessionID, store.Entry{
				Kind:    ir.EntryMessage,
				Message: &sm,
			})
		}
		// Notify the model about background shells that finished since the last step
		for _, notice := range se.Shells.DrainCompletions() {
			nm := ir.NewUserText(uuidv7.New(), notice)
			nm.IsMeta = true
			_, _ = se.Store.Append(sessionID, store.Entry{
				Kind:    ir.EntryMessage,
				Message: &nm,
			})
		}
		// Notify the model about managed background subagents that finished since the last step.
		for _, notice := range se.drainSubagentCompletions() {
			nm := ir.NewUserText(uuidv7.New(), notice)
			nm.IsMeta = true
			_, _ = se.Store.Append(sessionID, store.Entry{
				Kind:    ir.EntryMessage,
				Message: &nm,
			})
		}

		// Select slot: Plan mode routes directly to SlotPlan (flagship architecture model)!
		slot := provider.SlotMain
		if se.Policy.Mode() == config.PermPlanOnly {
			slot = provider.SlotPlan
		}
		profile := se.Router.ProfileForSlot(slot)
		effort := effectiveReasoningEffort(slot, profile, se.Cfg.ReasoningEffort)

		entries, err := se.Store.LoadBranch(sessionID, "")
		if err != nil {
			return err
		}

		// Non-mutating 4-stage context read-view pipeline:
		// 1. Slice after latest compact boundary
		// 2. Per-result >30KB disk blob offload
		// 3. Microcompact stale tool outputs
		// 4. Async Stage-3 precompute at 65% + AutoCompact at 85%
		msgs := compact.SliceActiveMessages(entries)
		msgs = se.Compactor.ApplyResultBudget(msgs)
		msgs = compact.MicroCompact(msgs)

		if se.Cfg.AutoCompact {
			se.Compactor.MaybeStartPrecompute(ctx, sessionID, msgs, profile.ContextWindow)
			msgs, _, _ = se.Compactor.CompactIfNeeded(ctx, sessionID, entries, msgs, profile.ContextWindow, false, emit)
		}

		if emit != nil {
			emit(ir.EngineEvent{
				Type:      ir.EventRequestStart,
				SessionID: sessionID,
				Turn:      turn,
				Model:     profile.Model,
				Slot:      slot,
			})
		}

		exec := tool.NewStreamingExecutor(
			ctx,
			se.Registry,
			se.Policy,
			se.Compat,
			tool.CallContext{
				SessionID: sessionID,
				WorkDir:   se.Cfg.WorkDir,
				Tracker:   se.Tracker,
				AskUser:   se.askUserCallback(),
				FS:        se.clientFSCallback(),
			},
			emit,
			approve,
		)

		respMsg, turnCost, err := se.Router.StreamChat(ctx, provider.ChatRequest{
			SessionID:       sessionID,
			Slot:            slot,
			Model:           profile.Model,
			SystemStatic:    se.effectiveStaticSystemPrompt(),
			SystemProject:   se.projectPrompt(profile),
			Tools:           se.Registry.ActiveSpecs(profile.UseApplyPatch),
			Messages:        msgs,
			ThinkingBudget:  thinkingBudgetForSlot(slot, profile, effort),
			ReasoningEffort: effort,
			JSONSchema:      se.Cfg.JSONSchema,
		}, provider.StreamCallbacks{
			OnTextDelta: func(txt string) {
				if emit != nil {
					emit(ir.EngineEvent{
						Type:      ir.EventTextDelta,
						SessionID: sessionID,
						Turn:      turn,
						Delta:     txt,
					})
				}
			},
			OnThinkingDelta: func(th string) {
				if emit != nil {
					emit(ir.EngineEvent{
						Type:      ir.EventThinkingDelta,
						SessionID: sessionID,
						Turn:      turn,
						Delta:     th,
					})
				}
			},
			OnToolUseReady: exec.Submit,
		})

		if err != nil {
			_ = exec.WaitAll()
			// Reactive Compaction Recovery on HTTP 413 / prompt-too-long
			var apiErr *provider.APIError
			if !reactiveCompacted && errors.As(err, &apiErr) && apiErr.IsContextOverflow() {
				reactiveCompacted = true
				if _, compacted, cerr := se.Compactor.CompactIfNeeded(ctx, sessionID, entries, msgs, profile.ContextWindow, true, emit); cerr == nil && compacted {
					turn--
					continue
				}
			}
			if emit != nil {
				emit(ir.EngineEvent{
					Type:      ir.EventError,
					SessionID: sessionID,
					Err:       err,
					ErrorMsg:  err.Error(),
				})
			}
			return err
		}

		// Ensure every tool_use block in final message was submitted (belt-and-suspenders)
		for _, tb := range respMsg.ToolUseBlocks() {
			exec.Submit(tb)
		}

		se.accumulateCost(respMsg.Usage, turnCost)

		if _, err := se.Store.Append(sessionID, store.Entry{
			Kind:     ir.EntryMessage,
			Message:  &respMsg,
			CostUSD:  turnCost.ActualCostUSD,
			SavedUSD: turnCost.TotalSavedUSD(),
		}); err != nil {
			_ = exec.WaitAll()
			return err
		}

		toolResults := exec.WaitAll()

		// Refresh ProxyStacks balance asynchronously after turn spend
		se.Router.FetchBalanceAsync(ctx, func(bal float64) {
			if emit != nil {
				emit(ir.EngineEvent{
					Type:       ir.EventBalanceUpdate,
					SessionID:  sessionID,
					BalanceUSD: &bal,
				})
			}
		})

		if len(toolResults) > 0 {
			maxTokenRetries = 0
			trMsg := ir.Message{
				ID:        uuidv7.New(),
				Role:      ir.RoleUser,
				Content:   toolResults,
				CreatedAt: time.Now().UTC(),
			}
			if _, err := se.Store.Append(sessionID, store.Entry{
				Kind:    ir.EntryMessage,
				Message: &trMsg,
			}); err != nil {
				return err
			}
			continue
		}

		// Max-Output-Tokens automatic continuation recovery (max 3 retries)
		if respMsg.StopReason == ir.StopMaxTokens && maxTokenRetries < 3 {
			maxTokenRetries++
			nudge := ir.NewUserText(uuidv7.New(), continuationNudge)
			nudge.IsMeta = true
			_, _ = se.Store.Append(sessionID, store.Entry{
				Kind:    ir.EntryMessage,
				Message: &nudge,
			})
			continue
		}

		// Turn complete! Run Stop hooks and emit TurnDone with cumulative ProxyStacks savings.
		if se.Compat != nil {
			se.Compat.RunStop(ctx, sessionID)
		}
		totUsage, totCost := se.Totals()
		se.debugf("turn.done", "session=%s turn=%d model=%s", sessionID, turn, respMsg.Model)
		if emit != nil {
			emit(ir.EngineEvent{
				Type:      ir.EventTurnDone,
				SessionID: sessionID,
				Turn:      turn,
				Model:     respMsg.Model,
				Usage:     &totUsage,
				Cost:      &totCost,
			})
		}
		return nil
	}

	return fmt.Errorf("exceeded max_turns (%d)", maxTurns)
}

// UndoLastTurn atomically rewinds BOTH the DAGStore head pointer and workspace files via ShadowGit!
func (se *SessionEngine) UndoLastTurn(ctx context.Context) (string, error) {
	se.mu.Lock()
	if len(se.turnSnapshots) == 0 {
		se.mu.Unlock()
		return "", errors.New("nothing to undo in this session")
	}
	last := se.turnSnapshots[len(se.turnSnapshots)-1]
	se.turnSnapshots = se.turnSnapshots[:len(se.turnSnapshots)-1]
	se.mu.Unlock()

	if err := se.Store.RewindHead(se.SessionID(), last.prevHeadEntryID); err != nil {
		return "", err
	}
	if last.gitTreeHash != "" {
		if err := se.Shadow.Restore(ctx, last.gitTreeHash); err != nil {
			return "", fmt.Errorf("rewound conversation, but file restore failed: %w", err)
		}
	}
	return fmt.Sprintf("Rewound conversation and restored workspace files to state before %q", last.promptPreview), nil
}

// TurnCheckpointInfo is the TUI-facing view of one persistent pre-turn checkpoint.
// Index is the zero-based position accepted by RewindToCheckpoint.
type TurnCheckpointInfo struct {
	Index       int
	PrevHeadID  string
	GitTreeHash string
	Prompt      string
}

// ListCheckpoints returns the active branch's rewindable user-turn checkpoints.
func (se *SessionEngine) ListCheckpoints() []TurnCheckpointInfo {
	se.mu.Lock()
	defer se.mu.Unlock()
	out := make([]TurnCheckpointInfo, 0, len(se.turnSnapshots))
	for i, cp := range se.turnSnapshots {
		out = append(out, TurnCheckpointInfo{
			Index:       i,
			PrevHeadID:  cp.prevHeadEntryID,
			GitTreeHash: cp.gitTreeHash,
			Prompt:      cp.promptPreview,
		})
	}
	return out
}

// RewindToCheckpoint rewinds conversation state and workspace files to the state
// captured immediately before the user prompt represented by index.
func (se *SessionEngine) RewindToCheckpoint(ctx context.Context, index int) (string, error) {
	se.mu.Lock()
	if index < 0 || index >= len(se.turnSnapshots) {
		se.mu.Unlock()
		return "", fmt.Errorf("checkpoint index %d out of range", index)
	}
	cp := se.turnSnapshots[index]
	se.turnSnapshots = se.turnSnapshots[:index]
	se.mu.Unlock()

	if err := se.Store.RewindHead(se.SessionID(), cp.prevHeadEntryID); err != nil {
		return "", err
	}
	if cp.gitTreeHash != "" {
		if err := se.Shadow.Restore(ctx, cp.gitTreeHash); err != nil {
			return "", fmt.Errorf("rewound conversation, but file restore failed: %w", err)
		}
	}
	return fmt.Sprintf("Rewound conversation and restored workspace files to checkpoint %d before %q", index, cp.promptPreview), nil
}

// RecordLocalCommand appends local !command output as model-visible session context.
func (se *SessionEngine) RecordLocalCommand(cmdLine, output string, exitCode int) {
	content := fmt.Sprintf("<local-command cmd=%q exit_code=%d>\n%s\n</local-command>", cmdLine, exitCode, output)
	msg := ir.NewUserText(uuidv7.New(), content)
	msg.IsMeta = true
	_, _ = se.Store.Append(se.SessionID(), store.Entry{
		Kind:    ir.EntryMessage,
		Message: &msg,
	})
}

// WorkspaceDiff computes the unified diff from session start to current workspace tree.
func (se *SessionEngine) WorkspaceDiff(ctx context.Context) (string, error) {
	se.mu.Lock()
	base := se.initialSnap
	se.mu.Unlock()
	if base == "" {
		return "", nil
	}
	return se.Shadow.Diff(ctx, base, "")
}

// CompactNow triggers manual context compaction (used by /compact slash command).
func (se *SessionEngine) CompactNow(ctx context.Context, emit func(ir.EngineEvent)) error {
	_, _, _, err := se.CompactStatus(ctx, emit)
	return err
}

// CompactStatus triggers manual context compaction and reports whether compaction occurred.
func (se *SessionEngine) CompactStatus(ctx context.Context, emit func(ir.EngineEvent)) (compacted bool, tokensBefore, tokensAfter int, err error) {
	sessionID := se.SessionID()
	entries, err := se.Store.LoadBranch(sessionID, "")
	if err != nil {
		return false, 0, 0, err
	}
	msgs := compact.SliceActiveMessages(entries)
	tokensBefore = compact.EstimateTokens(msgs)
	profile := se.Router.ProfileForSlot(provider.SlotMain)
	compactedMsgs, didCompact, err := se.Compactor.CompactIfNeeded(ctx, sessionID, entries, msgs, profile.ContextWindow, true, emit)
	if err != nil {
		return false, tokensBefore, tokensBefore, err
	}
	tokensAfter = compact.EstimateTokens(compactedMsgs)
	return didCompact, tokensBefore, tokensAfter, nil
}

// SwitchSession switches the active engine to an existing persisted session ID and restores metrics.
func (se *SessionEngine) SwitchSession(sessionID string) error {
	meta, ok := se.Store.GetSession(sessionID)
	if !ok {
		return fmt.Errorf("session %q not found", sessionID)
	}
	se.mu.Lock()
	se.sessionMeta = meta
	se.steerQueue = se.steerQueue[:0]
	se.initialSnap = ""
	se.turnSnapshots = nil
	se.totalUsage = ir.Usage{}
	se.totalCost = ir.CostBreakdown{}
	se.restoreSessionMetricsLocked(meta)
	se.mu.Unlock()
	return nil
}

// ContextUsage estimates active branch token usage vs. the active slot's context window.
func (se *SessionEngine) ContextUsage() (usedTokens, windowTokens, pct int) {
	slot := provider.SlotMain
	if se.Policy.Mode() == config.PermPlanOnly {
		slot = provider.SlotPlan
	}
	profile := se.Router.ProfileForSlot(slot)
	windowTokens = profile.ContextWindow
	if windowTokens <= 0 {
		windowTokens = 128_000
	}
	entries, err := se.Store.LoadBranch(se.SessionID(), "")
	if err != nil {
		return 0, windowTokens, 0
	}
	msgs := compact.SliceActiveMessages(entries)
	usedTokens = compact.EstimateTokens(msgs)
	pct = (usedTokens * 100) / windowTokens
	if pct > 100 {
		pct = 100
	}
	return usedTokens, windowTokens, pct
}

// ContextStats breaks down estimated prompt occupancy for the active branch.
type ContextStats struct {
	SystemTokens  int
	ProjectTokens int
	ToolsTokens   int
	MessageTokens int
	UsedTokens    int
	WindowTokens  int
	Percent       int
}

// ContextBreakdown estimates system, project, tool-schema, and message token usage.
func (se *SessionEngine) ContextBreakdown() ContextStats {
	slot := provider.SlotMain
	if se.Policy.Mode() == config.PermPlanOnly {
		slot = provider.SlotPlan
	}
	profile := se.Router.ProfileForSlot(slot)
	windowTokens := profile.ContextWindow
	if windowTokens <= 0 {
		windowTokens = 128_000
	}

	var messageTokens int
	if entries, err := se.Store.LoadBranch(se.SessionID(), ""); err == nil {
		msgs := compact.SliceActiveMessages(entries)
		if se.Compactor != nil {
			msgs = se.Compactor.ApplyResultBudget(msgs)
		}
		msgs = compact.MicroCompact(msgs)
		messageTokens = compact.EstimateTokens(msgs)
	}

	toolsRaw, _ := json.Marshal(se.Registry.ActiveSpecs(profile.UseApplyPatch))
	stats := ContextStats{
		SystemTokens:  estimateTextTokens(se.effectiveStaticSystemPrompt()),
		ProjectTokens: estimateTextTokens(se.projectPrompt(profile)),
		ToolsTokens:   estimateTextTokens(string(toolsRaw)),
		MessageTokens: messageTokens,
		WindowTokens:  windowTokens,
	}
	stats.UsedTokens = stats.SystemTokens + stats.ProjectTokens + stats.ToolsTokens + stats.MessageTokens
	stats.Percent = (stats.UsedTokens * 100) / windowTokens
	if stats.Percent > 100 {
		stats.Percent = 100
	}
	return stats
}

func estimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return (len(text) + 3) / 4
}

// RecentMessages returns up to `limit` recent non-meta messages from the active branch.
func (se *SessionEngine) RecentMessages(limit int) []ir.Message {
	if limit <= 0 {
		return nil
	}
	entries, err := se.Store.LoadBranch(se.SessionID(), "")
	if err != nil {
		return nil
	}
	var out []ir.Message
	for _, e := range entries {
		if e.Kind == ir.EntryMessage && e.Message != nil && !e.Message.IsMeta {
			if len(e.Message.PlainText()) == 0 && len(e.Message.ToolUseBlocks()) == 0 {
				continue
			}
			out = append(out, e.Message.Clone())
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func (se *SessionEngine) restoreSessionMetricsLocked(meta *store.SessionMeta) {
	if meta == nil {
		return
	}
	se.totalCost.ActualCostUSD = meta.TotalCostUSD
	se.totalCost.BaselineOpusCostUSD = meta.TotalCostUSD + meta.SavedCostUSD
	se.totalCost.SavedViaRoutingUSD = meta.SavedCostUSD
	entries, err := se.Store.LoadBranch(meta.ID, "")
	if err != nil {
		return
	}
	var sumUsage ir.Usage
	se.initialSnap = ""
	se.turnSnapshots = nil
	for _, e := range entries {
		if e.Message != nil && e.Message.Role == ir.RoleAssistant {
			sumUsage = sumUsage.Add(e.Message.Usage)
		}
		if e.Kind == ir.EntryMessage && e.Message != nil && e.Message.Role == ir.RoleUser && !e.Message.IsMeta && e.GitTreeHash != "" {
			if se.initialSnap == "" {
				se.initialSnap = e.GitTreeHash
			}
			se.turnSnapshots = append(se.turnSnapshots, turnCheckpoint{
				prevHeadEntryID: e.ParentID,
				gitTreeHash:     e.GitTreeHash,
				promptPreview:   e.Message.PlainText(),
			})
		}
	}
	se.totalUsage = sumUsage
}

func effectiveReasoningEffort(slot string, profile provider.HarnessProfile, configured string) string {
	if normalized, ok := config.NormalizeEffort(configured); ok && normalized != "" {
		return normalized
	}
	if !profile.SupportsThinking {
		return ""
	}
	if slot == provider.SlotPlan {
		return "high"
	}
	return "medium"
}

func thinkingBudgetForSlot(slot string, profile provider.HarnessProfile, effort string) int {
	if !profile.SupportsThinking || profile.Wire != provider.WireAnthropic || effort == "off" {
		return 0
	}
	var budget int
	switch effort {
	case "low":
		budget = 2048
	case "medium":
		budget = 4096
	case "high":
		budget = 8192
	case "max":
		budget = 16000
	case "":
		budget = 4096
		if slot == provider.SlotPlan {
			budget = 8192
		}
	default:
		return 0
	}
	if profile.MaxOutputTokens > 0 && budget >= profile.MaxOutputTokens {
		budget = profile.MaxOutputTokens / 2
	}
	if budget < 1024 {
		return 0
	}
	return budget
}

func (se *SessionEngine) baseProjectPrompt(workDir string, profile provider.HarnessProfile) string {
	if strings.TrimSpace(workDir) == "" {
		workDir = se.Cfg.WorkDir
	}
	p := BuildProjectPrompt(workDir, se.Compat, profile)
	if len(se.Cfg.AdditionalDirs) > 0 {
		p += "\nAdditional Working Directories:\n"
		for _, dir := range se.Cfg.AdditionalDirs {
			p += "- " + dir + "\n"
		}
	}
	if selected := strings.TrimSpace(se.Cfg.OutputStyle); selected != "" && !strings.EqualFold(selected, "default") {
		for _, style := range projectctx.OutputStyles(se.Cfg.WorkDir) {
			if strings.EqualFold(style.Name, selected) && strings.TrimSpace(style.Prompt) != "" {
				p += "\nOutput Style: " + style.Name + "\n" + strings.TrimSpace(style.Prompt) + "\n"
				break
			}
		}
	}
	if extra := strings.TrimSpace(se.Cfg.AppendSystemPrompt); extra != "" {
		p += "\nAdditional Instructions:\n" + extra + "\n"
	}
	return p
}

func (se *SessionEngine) projectPrompt(profile provider.HarnessProfile) string {
	p := se.baseProjectPrompt(se.Cfg.WorkDir, profile)
	if se.Policy != nil && se.Policy.Mode() == config.PermPlanOnly {
		p += "\n" + PlanModeSystemAddendum + "\n"
	}
	return p
}

func (se *SessionEngine) drainSteer() []string {
	se.mu.Lock()
	defer se.mu.Unlock()
	if len(se.steerQueue) == 0 {
		return nil
	}
	out := append([]string(nil), se.steerQueue...)
	se.steerQueue = se.steerQueue[:0]
	return out
}

func (se *SessionEngine) accumulateCost(u ir.Usage, c ir.CostBreakdown) {
	se.mu.Lock()
	defer se.mu.Unlock()
	se.totalUsage = se.totalUsage.Add(u)
	se.totalCost.ActualCostUSD += c.ActualCostUSD
	se.totalCost.BaselineOpusCostUSD += c.BaselineOpusCostUSD
	se.totalCost.SavedViaCacheUSD += c.SavedViaCacheUSD
	se.totalCost.SavedViaRoutingUSD += c.SavedViaRoutingUSD
}

func (se *SessionEngine) recordSubagentUsage(u ir.Usage, c ir.CostBreakdown) {
	se.accumulateCost(u, c)
	_ = se.Store.AddCost(se.SessionID(), c.ActualCostUSD, c.TotalSavedUSD())
}

func (se *SessionEngine) evaluatePromptHook(ctx context.Context, prompt string) (string, error) {
	if se == nil || se.Router == nil {
		return "", errors.New("prompt hook evaluator unavailable")
	}
	profile := se.Router.ProfileForSlot(provider.SlotFast)
	effort := effectiveReasoningEffort(provider.SlotFast, profile, se.Cfg.ReasoningEffort)
	resp, cost, err := se.Router.StreamChat(ctx, provider.ChatRequest{
		SessionID:       se.SessionID(),
		Slot:            provider.SlotFast,
		Model:           profile.Model,
		SystemStatic:    promptHookSystemPrompt,
		Messages:        []ir.Message{ir.NewUserText(uuidv7.New(), prompt)},
		MaxTokens:       512,
		ReasoningEffort: effort,
	}, provider.StreamCallbacks{})
	if err != nil {
		return "", err
	}
	se.recordSubagentUsage(resp.Usage, cost)
	return strings.TrimSpace(resp.PlainText()), nil
}

func (se *SessionEngine) debugf(category, format string, args ...any) {
	if se == nil || se.Cfg == nil || !se.Cfg.Debug || strings.TrimSpace(se.Cfg.DataDir) == "" {
		return
	}
	if !debugCategoryAllowed(se.Cfg.DebugFilter, category) {
		return
	}
	sid := se.SessionID()
	if sid == "" {
		return
	}
	line := fmt.Sprintf("%s [%s] %s\n", time.Now().UTC().Format(time.RFC3339), category, fmt.Sprintf(format, args...))
	logsDir := filepath.Join(se.Cfg.DataDir, "logs")
	se.debugMu.Lock()
	defer se.debugMu.Unlock()
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(logsDir, "debug-"+sid+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func debugCategoryAllowed(filter, category string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return true
	}
	cat := strings.ToLower(strings.TrimSpace(category))
	matches := func(pat string) bool {
		return pat == "*" || cat == pat || strings.HasPrefix(cat, pat+".")
	}
	var includes []string
	for _, part := range strings.Split(filter, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "!") {
			ex := strings.TrimSpace(tok[1:])
			if ex != "" && matches(ex) {
				return false
			}
			continue
		}
		includes = append(includes, tok)
	}
	if len(includes) == 0 {
		return true
	}
	for _, inc := range includes {
		if matches(inc) {
			return true
		}
	}
	return false
}

func expandAtFileRefs(workDir, dataDir string, tracker *tool.FileStateTracker, prompt string) (string, []ir.ContentBlock) {
	if !strings.Contains(prompt, "@") {
		return prompt, nil
	}
	const (
		maxRefBytes   = 32 * 1024
		maxImageBytes = 5 * 1024 * 1024
	)
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return prompt, nil
	}
	absWork = canonicalRefPath(absWork)

	var imageRoots []string
	addImageRoot := func(root string) {
		if strings.TrimSpace(root) == "" {
			return
		}
		root = canonicalRefPath(root)
		for _, existing := range imageRoots {
			if existing == root {
				return
			}
		}
		imageRoots = append(imageRoots, root)
	}
	addImageRoot(absWork)
	if strings.TrimSpace(dataDir) != "" {
		addImageRoot(filepath.Join(dataDir, "clipboard"))
	}
	addImageRoot(os.TempDir())
	textRoots := []string{absWork}

	seen := make(map[string]bool)
	var blocks []string
	var images []ir.ContentBlock

	for _, tok := range strings.Fields(prompt) {
		if !strings.HasPrefix(tok, "@") || len(tok) < 2 {
			continue
		}
		rel := strings.TrimRight(tok[1:], ".,;:!?)]}\"'")
		if rel == "" || strings.Contains(rel, "..") {
			continue
		}
		target := resolveAtRefPath(rel, absWork)
		if target == "" {
			continue
		}
		target = canonicalRefPath(target)
		if seen[target] {
			continue
		}
		info, err := os.Stat(target)
		if err != nil || info.IsDir() {
			continue
		}

		if mediaType := imageMediaTypeForExt(filepath.Ext(target)); mediaType != "" {
			if !pathInsideAnyRoot(target, imageRoots) || info.Size() > maxImageBytes {
				continue
			}
			raw, err := os.ReadFile(target)
			if err != nil {
				continue
			}
			seen[target] = true
			if tracker != nil {
				tracker.RecordRead(target, info.ModTime())
			}
			images = append(images, ir.ImageBlock(mediaType, base64.StdEncoding.EncodeToString(raw)))
			continue
		}

		if !pathInsideAnyRoot(target, textRoots) || info.Size() > maxRefBytes {
			continue
		}
		raw, err := os.ReadFile(target)
		if err != nil {
			continue
		}
		sniff := raw
		if len(sniff) > 512 {
			sniff = sniff[:512]
		}
		if bytes.IndexByte(sniff, 0) >= 0 {
			continue
		}
		seen[target] = true
		if tracker != nil {
			tracker.RecordRead(target, info.ModTime())
		}
		dispRel, err := filepath.Rel(absWork, target)
		if err != nil {
			dispRel = rel
		}
		blocks = append(blocks, fmt.Sprintf("<referenced_file path=%q>\n%s\n</referenced_file>", filepath.ToSlash(dispRel), string(raw)))
	}
	if len(blocks) == 0 {
		return prompt, images
	}
	return prompt + "\n\n" + strings.Join(blocks, "\n"), images
}

func resolveAtRefPath(ref, absWork string) string {
	if strings.HasPrefix(ref, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		return filepath.Clean(filepath.Join(home, ref[2:]))
	}
	if filepath.IsAbs(ref) {
		return filepath.Clean(ref)
	}
	return filepath.Clean(filepath.Join(absWork, ref))
}

func canonicalRefPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return filepath.Clean(path)
}

func pathInsideAnyRoot(target string, roots []string) bool {
	for _, root := range roots {
		if target == root || strings.HasPrefix(target, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func imageMediaTypeForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}
