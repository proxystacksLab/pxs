package tool

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/provider"
)

// Result holds the execution output of a single tool invocation.
type Result struct {
	Output  string
	Diff    string
	Blocks  []ir.ContentBlock
	IsError bool
}

// ApprovalHandler asks the active surface (TUI, ACP, or headless policy) for user confirmation.
type ApprovalHandler func(ctx context.Context, req ir.ApprovalRequest) ir.ApprovalDecision

// ClientFS delegates text-file reads and writes to an embedding client (for example,
// an IDE with unsaved buffers). A nil ClientFS keeps direct OS filesystem behavior.
type ClientFS interface {
	ReadTextFile(ctx context.Context, path string) (string, error)
	WriteTextFile(ctx context.Context, path, content string) error
}

// ClientTerminal is an optional interface a ClientFS may also implement when the
// embedding client can execute shell commands in its own terminal environment.
type ClientTerminal interface {
	RunCommand(ctx context.Context, command, cwd string, timeout time.Duration) (output string, exitCode int, err error)
}

// CallContext supplies workspace state, read-before-edit tracking, and live progress callbacks.
type CallContext struct {
	SessionID    string
	WorkDir      string
	Tracker      *FileStateTracker
	EmitProgress func(text string)
	AskUser      func(ctx context.Context, question string, options []string) (string, error)
	Approve      ApprovalHandler
	FS           ClientFS
	CanReadFile  func(absPath string) bool
}

// Tool is implemented by every built-in, deferred, or MCP-bridged tool in pxs.
type Tool interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	IsConcurrencySafe(input json.RawMessage) bool
	IsMutating(input json.RawMessage) bool
	Summarize(input json.RawMessage) string
	PreviewDiff(callCtx CallContext, input json.RawMessage) string
	Execute(ctx context.Context, callCtx CallContext, input json.RawMessage) Result
}

// ToSpec converts a Tool into a provider.ToolSpec for LLM API serialization.
func ToSpec(t Tool) provider.ToolSpec {
	return provider.ToolSpec{
		Name:        t.Name(),
		Description: t.Description(),
		InputSchema: t.InputSchema(),
	}
}

// FileStateTracker enforces the Read-Before-Edit invariant and provides
// per-file mutex locking so concurrent operations never corrupt file state.
type FileStateTracker struct {
	mu        sync.RWMutex
	readTimes map[string]time.Time
	fileLocks map[string]*sync.Mutex
}

func NewFileStateTracker() *FileStateTracker {
	return &FileStateTracker{
		readTimes: make(map[string]time.Time),
		fileLocks: make(map[string]*sync.Mutex),
	}
}

func (ft *FileStateTracker) RecordRead(absPath string, modTime time.Time) {
	if ft == nil {
		return
	}
	clean := filepath.Clean(absPath)
	ft.mu.Lock()
	ft.readTimes[clean] = modTime
	ft.mu.Unlock()
}

func (ft *FileStateTracker) HasRead(absPath string) (time.Time, bool) {
	if ft == nil {
		return time.Time{}, true
	}
	clean := filepath.Clean(absPath)
	ft.mu.RLock()
	t, ok := ft.readTimes[clean]
	ft.mu.RUnlock()
	return t, ok
}

func (ft *FileStateTracker) LockFile(absPath string) func() {
	if ft == nil {
		return func() {}
	}
	clean := filepath.Clean(absPath)
	ft.mu.Lock()
	m, ok := ft.fileLocks[clean]
	if !ok {
		m = &sync.Mutex{}
		ft.fileLocks[clean] = m
	}
	ft.mu.Unlock()

	m.Lock()
	return m.Unlock
}

// Registry manages core (always-visible) and extra (deferred via SearchExtraTools) tools.
type Registry struct {
	mu          sync.RWMutex
	core        []Tool
	coreSet     map[string]bool
	byName      map[string]Tool
	activeExtra map[string]bool
	disabled    map[string]bool
}

func NewRegistry(coreTools ...Tool) *Registry {
	r := &Registry{
		coreSet:     make(map[string]bool),
		byName:      make(map[string]Tool),
		activeExtra: make(map[string]bool),
		disabled:    make(map[string]bool),
	}
	for _, t := range coreTools {
		r.RegisterCore(t)
	}
	return r
}

// Disable hides a tool from the model and makes it unresolvable (e.g. --disallowedTools Bash).
func (r *Registry) Disable(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	r.mu.Lock()
	r.disabled[name] = true
	r.mu.Unlock()
}

// KeepOnly restricts core tools to the case-insensitive allowlist in names.
// A single "default" entry leaves the registry unchanged; an empty list disables all core tools.
func (r *Registry) KeepOnly(names []string) {
	if r == nil {
		return
	}
	if len(names) == 1 && strings.EqualFold(strings.TrimSpace(names[0]), "default") {
		return
	}
	allow := make(map[string]bool, len(names))
	for _, n := range names {
		if trimmed := strings.ToLower(strings.TrimSpace(n)); trimmed != "" {
			allow[trimmed] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.core {
		if !allow[strings.ToLower(t.Name())] {
			r.disabled[t.Name()] = true
		}
	}
}

func (r *Registry) RegisterCore(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.coreSet == nil {
		r.coreSet = make(map[string]bool)
	}
	if _, exists := r.byName[t.Name()]; !exists {
		r.core = append(r.core, t)
	}
	r.coreSet[t.Name()] = true
	r.byName[t.Name()] = t
}

func (r *Registry) RegisterExtra(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.coreSet != nil {
		delete(r.coreSet, t.Name())
	}
	r.byName[t.Name()] = t
}

// IsCore reports whether name is registered as a core (always-loaded) tool.
func (r *Registry) IsCore(name string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.coreSet[name]
}

// LookupExtra resolves a non-disabled deferred/extra tool by exact name.
// Core tools are intentionally excluded so ExecuteExtraTool cannot wrap them.
func (r *Registry) LookupExtra(name string) (Tool, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.disabled[name] || r.coreSet[name] {
		return nil, false
	}
	t, ok := r.byName[name]
	return t, ok
}

func (r *Registry) ActivateExtra(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byName[name]; !ok {
		return false
	}
	r.activeExtra[name] = true
	return true
}

func (r *Registry) Lookup(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.disabled[name] {
		return nil, false
	}
	t, ok := r.byName[name]
	return t, ok
}

// ActiveSpecs returns byte-deterministically ordered ToolSpecs for the current turn.
func (r *Registry) ActiveSpecs(useApplyPatch bool) []provider.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var specs []provider.ToolSpec
	for _, t := range r.core {
		name := t.Name()
		if r.disabled[name] {
			continue
		}
		if useApplyPatch && (name == "Edit" || name == "Write" || name == "MultiEdit") {
			continue
		}
		if !useApplyPatch && name == "ApplyPatch" {
			continue
		}
		specs = append(specs, ToSpec(t))
	}
	if len(r.activeExtra) > 0 {
		extraNames := make([]string, 0, len(r.activeExtra))
		for name := range r.activeExtra {
			if !r.disabled[name] {
				extraNames = append(extraNames, name)
			}
		}
		sort.Strings(extraNames)
		for _, name := range extraNames {
			if t, ok := r.byName[name]; ok {
				specs = append(specs, ToSpec(t))
			}
		}
	}
	return specs
}
