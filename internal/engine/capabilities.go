package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
	"github.com/proxystacksLab/pxs/internal/projectctx"
	"github.com/proxystacksLab/pxs/internal/provider"
	"github.com/proxystacksLab/pxs/internal/store"
	"github.com/proxystacksLab/pxs/internal/tool"
	"github.com/proxystacksLab/pxs/internal/tool/builtin"
)

const webSummarizerSystemPrompt = "You extract precise, relevant information from fetched web pages for an autonomous coding agent. Answer only from the provided content."

// summarizeWebContent answers a WebFetch prompt about fetched page content using the Fast slot.
func (se *SessionEngine) summarizeWebContent(ctx context.Context, content, prompt string) (string, error) {
	const maxContent = 60_000
	if len(content) > maxContent {
		cut := maxContent
		for cut > 0 && !utf8.RuneStart(content[cut]) {
			cut--
		}
		content = content[:cut] + "\n...[truncated]"
	}
	user := "Web page content:\n---\n" + content + "\n---\n\n" + strings.TrimSpace(prompt) +
		"\n\nProvide a concise response based only on the content above. Quote at most 125 characters verbatim from any source, using quotation marks for exact language."
	profile := se.Router.ProfileForSlot(provider.SlotFast)
	effort := effectiveReasoningEffort(provider.SlotFast, profile, se.Cfg.ReasoningEffort)
	resp, cost, err := se.Router.StreamChat(ctx, provider.ChatRequest{
		SessionID:       se.SessionID(),
		Slot:            provider.SlotFast,
		SystemStatic:    webSummarizerSystemPrompt,
		Messages:        []ir.Message{ir.NewUserText(uuidv7.New(), user)},
		MaxTokens:       2048,
		ReasoningEffort: effort,
	}, provider.StreamCallbacks{})
	if err != nil {
		return "", err
	}
	se.recordSubagentUsage(resp.Usage, cost)
	return strings.TrimSpace(resp.PlainText()), nil
}

// subagentTools builds the toolset for a custom subagent. An empty list inherits every
// file/shell/web tool (excluding Agent, AskUserQuestion, ExitPlanMode, and TodoWrite).
func (se *SessionEngine) subagentTools(names []string) []tool.Tool {
	var bashTool tool.Tool = builtin.BashTool{Shells: se.Shells}
	if se.bashTool != nil {
		bashTool = se.bashTool
	}
	all := []tool.Tool{
		builtin.ReadTool{},
		builtin.GlobTool{},
		builtin.GrepTool{},
		builtin.WriteTool{},
		builtin.EditTool{},
		builtin.MultiEditTool{},
		builtin.ApplyPatchTool{},
		builtin.NotebookEditTool{},
		bashTool,
		builtin.WebFetchTool{Summarizer: se.summarizeWebContent},
		builtin.WebSearchTool{GatewayBaseURL: se.Cfg.BaseURL, APIKey: se.Cfg.APIKey},
		builtin.DiagnosticsTool{},
		builtin.LSPTool{Manager: se.LSP},
		builtin.SkillTool{Policy: se.Policy},
	}
	if len(names) == 0 {
		return all
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[strings.ToLower(strings.TrimSpace(n))] = true
	}
	var out []tool.Tool
	for _, t := range all {
		if want[strings.ToLower(t.Name())] {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return []tool.Tool{builtin.ReadTool{}, builtin.GlobTool{}, builtin.GrepTool{}}
	}
	return out
}

func (se *SessionEngine) findAgent(name string) (projectctx.AgentDef, bool) {
	if se.Compat == nil {
		return projectctx.AgentDef{}, false
	}
	for _, ag := range se.Compat.Agents {
		if strings.EqualFold(ag.Name, strings.TrimSpace(name)) {
			return ag, true
		}
	}
	return projectctx.AgentDef{}, false
}

// ReloadCompat re-reads AGENTS.md, skills, commands, agents, and hooks (call while idle).
func (se *SessionEngine) ReloadCompat() {
	se.Compat = projectctx.LoadWithSettingsPaths(se.Cfg.WorkDir, se.Cfg.SettingsPaths)
}

// AddMemory appends a note to the project ./AGENTS.md (the `#` prompt shortcut) and reloads instructions.
func (se *SessionEngine) AddMemory(note string) (string, error) {
	note = strings.TrimSpace(strings.ReplaceAll(note, "\n", " "))
	if note == "" {
		return "", errors.New("memory note is empty")
	}
	path := filepath.Join(se.Cfg.WorkDir, "AGENTS.md")
	existing, _ := os.ReadFile(path)

	var sb strings.Builder
	if len(bytes.TrimSpace(existing)) == 0 {
		sb.WriteString("# AGENTS.md\n\n")
	} else if !bytes.HasSuffix(existing, []byte("\n")) {
		sb.WriteString("\n")
	}
	sb.WriteString("- " + note + "\n")

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(sb.String()); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	se.ReloadCompat()
	return path, nil
}

// MemoryFiles lists the instruction/memory files currently loaded for this workspace.
func (se *SessionEngine) MemoryFiles() []string {
	var cands []string
	if ud, err := config.HomeDataDir(); err == nil && ud != "" {
		cands = append(cands, filepath.Join(ud, "AGENTS.md"))
	}
	wd := se.Cfg.WorkDir
	cands = append(cands,
		filepath.Join(wd, "AGENTS.md"),
		filepath.Join(wd, "AGENT.md"),
		filepath.Join(wd, "AGENTS.local.md"),
	)
	var out []string
	for _, c := range cands {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			out = append(out, c)
		}
	}
	return out
}

// RenameSession updates the current session's persisted title.
func (se *SessionEngine) RenameSession(title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return errors.New("session title cannot be empty")
	}
	sid := se.SessionID()
	if err := se.Store.UpdateTitle(sid, title); err != nil {
		return err
	}
	se.mu.Lock()
	if se.sessionMeta != nil && se.sessionMeta.ID == sid {
		se.sessionMeta.Title = title
	}
	se.mu.Unlock()
	return nil
}

// ForkCurrentSession duplicates the current session history into a new session ID and switches to it.
func (se *SessionEngine) ForkCurrentSession(title string) (*store.SessionMeta, error) {
	meta, err := se.Store.ForkSession(se.SessionID(), title)
	if err != nil {
		return nil, err
	}
	if err := se.SwitchSession(meta.ID); err != nil {
		return nil, err
	}
	return meta, nil
}

// SideQuestion answers an ephemeral `/btw` side question using recent conversation context
// without exposing tools or writing any entry into the session DAG.
func (se *SessionEngine) SideQuestion(ctx context.Context, question string) (string, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return "", errors.New("question cannot be empty")
	}
	history := se.RecentMessages(30)
	msgs := make([]ir.Message, 0, len(history)+1)
	for _, m := range history {
		txt := strings.TrimSpace(m.PlainText())
		if txt == "" {
			continue
		}
		msgs = append(msgs, ir.Message{
			ID:      m.ID,
			Role:    m.Role,
			Content: []ir.ContentBlock{ir.TextBlock(txt)},
		})
	}
	msgs = append(msgs, ir.NewUserText(uuidv7.New(),
		"[Ephemeral side question (/btw) — answer concisely using the conversation and project context above. Do not request tools.]\n\n"+question))

	profile := se.Router.ProfileForSlot(provider.SlotMain)
	effort := effectiveReasoningEffort(provider.SlotMain, profile, se.Cfg.ReasoningEffort)
	resp, cost, err := se.Router.StreamChat(ctx, provider.ChatRequest{
		SessionID:       se.SessionID(),
		Slot:            provider.SlotMain,
		Model:           profile.Model,
		SystemStatic:    se.effectiveStaticSystemPrompt(),
		SystemProject:   se.projectPrompt(profile),
		Messages:        msgs,
		MaxTokens:       2048,
		ReasoningEffort: effort,
	}, provider.StreamCallbacks{})
	if err != nil {
		return "", err
	}
	se.recordSubagentUsage(resp.Usage, cost)
	return strings.TrimSpace(resp.PlainText()), nil
}

func (se *SessionEngine) effectiveStaticSystemPrompt() string {
	if se != nil && se.Cfg != nil && strings.TrimSpace(se.Cfg.SystemPromptOverride) != "" {
		return strings.TrimSpace(se.Cfg.SystemPromptOverride)
	}
	return StaticSystemPrompt
}
