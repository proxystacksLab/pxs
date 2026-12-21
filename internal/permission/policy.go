package permission

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/pkg/glob"
)

type Decision int

const (
	DecisionAllow Decision = iota
	DecisionAsk
	DecisionDeny
)

type CheckResult struct {
	Decision Decision
	Reason   string
	RuleKey  string
}

// BannedShellInterpreters lists interpreter flags that execute arbitrary inline code strings.
// Matching Codex's security invariant, these can NEVER be auto-approved via binary prefix rules.
var bannedInterpreterFlags = map[string][]string{
	"bash":       {"-c"},
	"sh":         {"-c"},
	"zsh":        {"-c"},
	"dash":       {"-c"},
	"ksh":        {"-c"},
	"python":     {"-c"},
	"python3":    {"-c"},
	"node":       {"-e", "--eval"},
	"deno":       {"eval"},
	"bun":        {"-e", "--eval"},
	"perl":       {"-e", "-E"},
	"ruby":       {"-e"},
	"php":        {"-r"},
	"osascript":  {"-e"},
	"powershell": {"-c", "-Command"},
}

var safeReadOnlyBinaries = map[string]bool{
	"pwd": true, "ls": true, "cat": true, "head": true, "tail": true,
	"wc": true, "stat": true, "file": true, "which": true, "whoami": true,
	"uname": true, "date": true, "id": true, "echo": true, "printf": true,
	"true": true, "false": true, "rg": true, "grep": true, "diff": true,
	"tree": true, "du": true, "df": true, "basename": true, "dirname": true,
	"realpath": true, "sha256sum": true, "md5sum": true,
}

// Policy evaluates file & shell operations against the active PermissionMode,
// .pxs/settings.json permission rules, governance path boundaries, and session-scoped user approvals.
type Policy struct {
	mu           sync.RWMutex
	mode         config.PermissionMode
	workDir      string
	workDirs     []string
	sessionAllow map[string]bool
	allowRules   []string
	askRules     []string
	denyRules    []string
}

func NewPolicy(mode config.PermissionMode, workDir string) *Policy {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	if norm, ok := config.NormalizePermissionMode(string(mode)); ok {
		mode = norm
	} else {
		mode = config.PermDefault
	}
	p := &Policy{
		mode:         mode,
		workDir:      absWork,
		workDirs:     []string{absWork},
		sessionAllow: make(map[string]bool),
	}
	p.loadSettingsRules()
	return p
}

func (p *Policy) loadSettingsRules() {
	var paths []string
	if ud, err := config.HomeDataDir(); err == nil && ud != "" {
		paths = append(paths, filepath.Join(ud, "settings.json"))
	}
	if p.workDir != "" {
		paths = append(paths,
			filepath.Join(p.workDir, ".pxs", "settings.json"),
			filepath.Join(p.workDir, ".pxs", "settings.local.json"),
		)
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var cfg struct {
			Permissions struct {
				Allow                 []string `json:"allow"`
				Ask                   []string `json:"ask"`
				Deny                  []string `json:"deny"`
				AdditionalDirectories []string `json:"additionalDirectories"`
			} `json:"permissions"`
		}
		if json.Unmarshal(raw, &cfg) != nil {
			continue
		}
		p.allowRules = appendUniqueStrings(p.allowRules, cfg.Permissions.Allow...)
		p.askRules = appendUniqueStrings(p.askRules, cfg.Permissions.Ask...)
		p.denyRules = appendUniqueStrings(p.denyRules, cfg.Permissions.Deny...)
		for _, dir := range cfg.Permissions.AdditionalDirectories {
			p.AddWorkDir(dir)
		}
	}
}

func appendUniqueStrings(base []string, values ...string) []string {
	seen := make(map[string]bool, len(base)+len(values))
	for _, v := range base {
		seen[v] = true
	}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		base = append(base, v)
	}
	return base
}

// AddWorkDir adds an additional workspace-rooted directory for file permission boundary checks.
func (p *Policy) AddWorkDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	if !filepath.IsAbs(dir) && p.workDir != "" {
		dir = filepath.Join(p.workDir, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, existing := range p.workDirs {
		if existing == abs {
			return
		}
	}
	p.workDirs = append(p.workDirs, abs)
}

// WorkDirs returns the primary workspace followed by every additional permitted directory.
func (p *Policy) WorkDirs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]string(nil), p.workDirs...)
}

// Rules returns copies of the configured allow, ask, and deny permission rule lists.
func (p *Policy) Rules() (allow, ask, deny []string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]string(nil), p.allowRules...),
		append([]string(nil), p.askRules...),
		append([]string(nil), p.denyRules...)
}

// AddAskRules appends rules whose matches always require explicit confirmation.
func (p *Policy) AddAskRules(ask []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.askRules = appendUniqueStrings(p.askRules, ask...)
}

func (p *Policy) Mode() config.PermissionMode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mode
}

func (p *Policy) SetMode(m config.PermissionMode) {
	if norm, ok := config.NormalizePermissionMode(string(m)); ok {
		m = norm
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = m
}

// CycleMode rotates Default -> AutoEdit -> PlanOnly -> Bypass(Yolo) -> Default (bound to Shift+Tab in TUI).
func (p *Policy) CycleMode() config.PermissionMode {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.mode {
	case config.PermDefault:
		p.mode = config.PermAutoEdit
	case config.PermAutoEdit:
		p.mode = config.PermPlanOnly
	case config.PermPlanOnly:
		p.mode = config.PermYolo
	default:
		p.mode = config.PermDefault
	}
	return p.mode
}

func (p *Policy) AllowForSession(ruleKey string) {
	if ruleKey == "" {
		return
	}
	p.mu.Lock()
	p.sessionAllow[ruleKey] = true
	p.mu.Unlock()
}

// CheckFileWrite guards Write, Edit, and ApplyPatch targets.
func (p *Policy) CheckFileWrite(targetPath string) CheckResult {
	mode := p.Mode()
	if mode == config.PermPlanOnly {
		return CheckResult{
			Decision: DecisionDeny,
			Reason:   "Plan mode is active (read-only). File modifications are disabled until you switch out of Plan mode.",
		}
	}

	absTarget := p.resolvePath(targetPath)
	ruleKey := "write:" + absTarget

	if matched, rule := p.matchRules(true, fileWriteRuleTools, absTarget, targetPath); matched {
		return CheckResult{
			Decision: DecisionDeny,
			Reason:   "Denied by permission rule: " + rule,
			RuleKey:  ruleKey,
		}
	}

	if p.isSessionAllowed(ruleKey) {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}

	// Governance & hook tampering guard (always ask, even in auto-edit/yolo/settings.allow!)
	if reason := checkProtectedGovernancePath(absTarget, p.workDir); reason != "" {
		return CheckResult{
			Decision: DecisionAsk,
			Reason:   reason,
			RuleKey:  ruleKey,
		}
	}

	if matched, rule := p.matchAskRules(fileWriteRuleTools, absTarget, targetPath); matched {
		return CheckResult{
			Decision: DecisionAsk,
			Reason:   "Confirmation required by permission rule: " + rule,
			RuleKey:  ruleKey,
		}
	}

	if matched, _ := p.matchRules(false, fileWriteRuleTools, absTarget, targetPath); matched {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}

	// Workspace escape check
	if !p.isWithinWorkDirs(absTarget) {
		return CheckResult{
			Decision: DecisionAsk,
			Reason:   fmt.Sprintf("path %s is outside workspace %s", absTarget, p.workDir),
			RuleKey:  ruleKey,
		}
	}

	if mode == config.PermAutoEdit || mode == config.PermYolo {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}

	return CheckResult{
		Decision: DecisionAsk,
		Reason:   "Confirm file modification",
		RuleKey:  "write-dir:" + filepath.Dir(absTarget),
	}
}

// CheckFileRead evaluates Read access using the same workspace boundary as writes.
func (p *Policy) CheckFileRead(targetPath string) CheckResult {
	absTarget := p.resolvePath(targetPath)
	ruleKey := "read:" + absTarget
	if matched, rule := p.matchRules(true, []string{"Read"}, absTarget, targetPath); matched {
		return CheckResult{Decision: DecisionDeny, Reason: "Denied by permission rule: " + rule, RuleKey: ruleKey}
	}
	if p.isSessionAllowed(ruleKey) {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	if reason := checkProtectedGovernancePath(absTarget, p.workDir); reason != "" {
		return CheckResult{Decision: DecisionAsk, Reason: reason, RuleKey: ruleKey}
	}
	if matched, rule := p.matchAskRules([]string{"Read"}, absTarget, targetPath); matched {
		return CheckResult{Decision: DecisionAsk, Reason: "Confirmation required by permission rule: " + rule, RuleKey: ruleKey}
	}
	if matched, _ := p.matchRules(false, []string{"Read"}, absTarget, targetPath); matched {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	if !p.isWithinWorkDirs(absTarget) && p.Mode() != config.PermYolo {
		return CheckResult{
			Decision: DecisionAsk,
			Reason:   fmt.Sprintf("path %s is outside workspace %s", absTarget, p.workDir),
			RuleKey:  ruleKey,
		}
	}
	return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
}

// CheckShell inspects a Bash command AST for destructive operations, banned inline interpreters,
// governance path redirects, and read-only safety.
func (p *Policy) CheckShell(cmdLine string) CheckResult {
	ins := InspectShell(cmdLine)
	if ins.ParseError != nil {
		return CheckResult{
			Decision: DecisionAsk,
			Reason:   "Shell syntax ambiguous (" + ins.ParseError.Error() + ")",
			RuleKey:  "bash-exact:" + cmdLine,
		}
	}
	if len(ins.Commands) == 0 {
		return CheckResult{Decision: DecisionAllow}
	}

	// 1. Hard catastrophic blocker & explicit deny rules regardless of mode
	if reason := detectCatastrophicCommand(ins); reason != "" {
		return CheckResult{Decision: DecisionDeny, Reason: reason}
	}
	if matched, rule := p.matchShellRules(true, cmdLine, ins); matched {
		return CheckResult{
			Decision: DecisionDeny,
			Reason:   "Denied by permission rule: " + rule,
			RuleKey:  "bash-exact:" + cmdLine,
		}
	}

	mode := p.Mode()
	allSafeRead := !ins.HasSubshellExpansion && len(ins.Redirects) == 0
	hasBannedInline := false

	for _, c := range ins.Commands {
		if c.HasSudo {
			allSafeRead = false
		}
		if len(c.EffectiveArgv) == 0 {
			continue
		}
		bin := filepath.Base(c.EffectiveArgv[0])
		if bin == "eval" || isBannedInlineInterpreter(bin, c.EffectiveArgv[1:]) {
			hasBannedInline = true
			allSafeRead = false
		}
		if !isSafeReadOnlyCommand(bin, c.EffectiveArgv[1:]) {
			allSafeRead = false
		}
	}

	// 2. Check redirected output files against governance & workspace boundaries
	for _, redirTarget := range ins.Redirects {
		if strings.HasPrefix(redirTarget, "/dev/null") {
			continue
		}
		absTarget := p.resolvePath(redirTarget)
		if reason := checkProtectedGovernancePath(absTarget, p.workDir); reason != "" {
			return CheckResult{
				Decision: DecisionAsk,
				Reason:   "Shell redirect targets protected path: " + reason,
				RuleKey:  "bash-exact:" + cmdLine,
			}
		}
	}

	// Banned inline code execution (`bash -c`, `python -c`, `node -e`) can NEVER match a broad prefix rule.
	ruleKey := deriveShellRuleKey(cmdLine, ins, hasBannedInline)
	askMatched, askRule := p.matchShellAskRules(cmdLine, ins)

	if allSafeRead {
		if askMatched && !p.isSessionAllowed(ruleKey) {
			return CheckResult{
				Decision: DecisionAsk,
				Reason:   "Confirmation required by permission rule: " + askRule,
				RuleKey:  ruleKey,
			}
		}
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}

	if mode == config.PermPlanOnly {
		return CheckResult{
			Decision: DecisionDeny,
			Reason:   "Plan mode is active: only read-only inspection commands (ls, rg, git status/diff/log) are allowed.",
		}
	}

	if p.isSessionAllowed(ruleKey) {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}

	if askMatched {
		return CheckResult{
			Decision: DecisionAsk,
			Reason:   "Confirmation required by permission rule: " + askRule,
			RuleKey:  ruleKey,
		}
	}

	if !hasBannedInline {
		if matched, _ := p.matchRules(false, []string{"Bash"}, strings.TrimSpace(cmdLine), strings.TrimSpace(cmdLine)); matched {
			return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
		}
	}

	if mode == config.PermYolo && !hasBannedInline {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}

	reason := "Confirm shell command execution"
	if hasBannedInline {
		reason = "Inline script interpreter flag detected (-c/-e); explicit confirmation required"
	}
	return CheckResult{
		Decision: DecisionAsk,
		Reason:   reason,
		RuleKey:  ruleKey,
	}
}

// IsShellReadOnly reports whether a Bash command is strictly side-effect-free and safe
// for parallel RLock execution inside StreamingExecutor.
func IsShellReadOnly(cmdLine string) bool {
	ins := InspectShell(cmdLine)
	if ins.ParseError != nil || ins.HasSubshellExpansion || len(ins.Redirects) > 0 || len(ins.Commands) == 0 {
		return false
	}
	for _, c := range ins.Commands {
		if c.HasSudo || len(c.EffectiveArgv) == 0 {
			return false
		}
		bin := filepath.Base(c.EffectiveArgv[0])
		if bin == "eval" || isBannedInlineInterpreter(bin, c.EffectiveArgv[1:]) {
			return false
		}
		if !isSafeReadOnlyCommand(bin, c.EffectiveArgv[1:]) {
			return false
		}
	}
	return true
}

// WrapSandbox optionally wraps command execution inside Bubblewrap (Linux) or Seatbelt (macOS)
// when PXS_SANDBOX=1 is enabled and the host kernel tool is present, protecting .git/hooks,
// .git/config, .pxs, and other agents' hook-config dirs as read-only even inside writable workspaces.
// Windows has no supported sandbox backend, so commands always run unwrapped there.
func WrapSandbox(workDir, shellBin, cmdLine string, enabled bool, shellArgsFor ...func(string) []string) (string, []string) {
	argsFor := func(cmd string) []string { return []string{"-c", cmd} }
	if len(shellArgsFor) > 0 && shellArgsFor[0] != nil {
		argsFor = shellArgsFor[0]
	}
	if !enabled {
		return shellBin, argsFor(cmdLine)
	}
	switch runtime.GOOS {
	case "linux":
		if bwrap, err := exec.LookPath("bwrap"); err == nil {
			return BuildSandboxArgs("linux", bwrap, workDir, shellBin, cmdLine)
		}
	case "darwin":
		if sb, err := exec.LookPath("sandbox-exec"); err == nil {
			return BuildSandboxArgs("darwin", sb, workDir, shellBin, cmdLine)
		}
	}
	return shellBin, argsFor(cmdLine)
}

// SandboxStatus reports whether the platform sandbox backend is available and
// a short human-readable detail string suitable for pxs doctor output.
func SandboxStatus(goos string) (available bool, detail string) {
	switch goos {
	case "darwin":
		if path, err := exec.LookPath("sandbox-exec"); err == nil {
			return true, "sandbox-exec at " + path
		}
		return false, "sandbox-exec not found"
	case "linux":
		if path, err := exec.LookPath("bwrap"); err == nil {
			return true, "bwrap at " + path
		}
		return false, "bwrap not found"
	case "windows":
		return false, "unavailable on windows"
	default:
		return false, "no built-in sandbox backend for " + goos
	}
}

// BuildSandboxArgs constructs kernel sandbox wrapper arguments for Linux bwrap or macOS sandbox-exec.
func BuildSandboxArgs(goos, sandboxBin, workDir, shellBin, cmdLine string) (string, []string) {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	protectedDirs := []string{
		filepath.Join(absWork, ".git", "hooks"),
		// Other coding agents execute hook commands from this dir; keep it read-only so pxs
		// cannot be prompt-injected into planting persistent commands there.
		filepath.Join(absWork, ".claude"),
		filepath.Join(absWork, ".pxs"),
	}
	protectedFile := filepath.Join(absWork, ".git", "config")

	switch goos {
	case "linux":
		args := []string{
			"--ro-bind", "/", "/",
			"--bind", absWork, absWork,
		}
		for _, pd := range protectedDirs {
			if _, serr := os.Stat(pd); serr == nil {
				args = append(args, "--ro-bind", pd, pd)
			}
		}
		if _, serr := os.Stat(protectedFile); serr == nil {
			args = append(args, "--ro-bind", protectedFile, protectedFile)
		}
		args = append(args,
			"--bind", "/tmp", "/tmp",
			"--dev", "/dev",
			"--proc", "/proc",
			"--die-with-parent",
			shellBin, "-c", cmdLine,
		)
		return sandboxBin, args

	case "darwin":
		// In Apple Seatbelt SBPL, later rules take precedence over earlier rules.
		var sb strings.Builder
		fmt.Fprintf(&sb, `(version 1)(allow default)(deny file-write* (subpath "/Users"))(allow file-write* (subpath %q) (subpath "/tmp") (subpath "/private/tmp"))`, absWork)
		sb.WriteString(`(deny file-write*`)
		for _, pd := range protectedDirs {
			fmt.Fprintf(&sb, ` (subpath %q)`, pd)
		}
		fmt.Fprintf(&sb, ` (literal %q))`, protectedFile)
		return sandboxBin, []string{"-p", sb.String(), shellBin, "-c", cmdLine}
	}
	return shellBin, []string{"-c", cmdLine}
}

// fileWriteRuleTools lists tool names whose settings rules (e.g. "Edit(src/**)") govern file writes.
var fileWriteRuleTools = []string{"Edit", "Write", "MultiEdit", "NotebookEdit", "ApplyPatch"}

// AddRules appends extra allow/deny permission rules (e.g. from --allowedTools / --disallowedTools).
func (p *Policy) AddRules(allow, deny []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allowRules = appendUniqueStrings(p.allowRules, allow...)
	p.denyRules = appendUniqueStrings(p.denyRules, deny...)
}

// CheckWebFetch gates network fetches per domain ("WebFetch(domain:example.com)" rules,
// session approvals keyed by host, and bypass mode).
func (p *Policy) CheckWebFetch(rawURL string) CheckResult {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return CheckResult{Decision: DecisionDeny, Reason: "invalid URL for WebFetch"}
	}
	host := strings.ToLower(u.Hostname())
	ruleKey := "webfetch:" + host
	if matched, rule := p.matchRules(true, []string{"WebFetch"}, host, host); matched {
		return CheckResult{Decision: DecisionDeny, Reason: "Denied by permission rule: " + rule, RuleKey: ruleKey}
	}
	if p.isSessionAllowed(ruleKey) {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	if matched, rule := p.matchAskRules([]string{"WebFetch"}, host, host); matched {
		return CheckResult{Decision: DecisionAsk, Reason: "Confirmation required by permission rule: " + rule, RuleKey: ruleKey}
	}
	if matched, _ := p.matchRules(false, []string{"WebFetch"}, host, host); matched {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	if p.Mode() == config.PermYolo {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	return CheckResult{Decision: DecisionAsk, Reason: "Fetch web content from " + host, RuleKey: ruleKey}
}

// CheckWebSearch gates query-based web searches. Search is read-only, so it is
// allowed in every permission mode unless explicitly denied by a settings rule.
func (p *Policy) CheckWebSearch(query string) CheckResult {
	q := strings.TrimSpace(query)
	ruleKey := "websearch:" + q
	if matched, rule := p.matchRules(true, []string{"WebSearch"}, q, q); matched {
		return CheckResult{Decision: DecisionDeny, Reason: "Denied by permission rule: " + rule, RuleKey: ruleKey}
	}
	if p.isSessionAllowed(ruleKey) {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	if matched, rule := p.matchAskRules([]string{"WebSearch"}, q, q); matched {
		return CheckResult{Decision: DecisionAsk, Reason: "Confirmation required by permission rule: " + rule, RuleKey: ruleKey}
	}
	if matched, _ := p.matchRules(false, []string{"WebSearch"}, q, q); matched {
		return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
	}
	return CheckResult{Decision: DecisionAllow, RuleKey: ruleKey}
}

func (p *Policy) matchRules(deny bool, tools []string, absTarget, rawTarget string) (bool, string) {
	p.mu.RLock()
	var rules []string
	if deny {
		rules = append(rules, p.denyRules...)
	} else {
		rules = append(rules, p.allowRules...)
	}
	p.mu.RUnlock()
	return p.matchesRuleList(rules, tools, absTarget, rawTarget)
}

func (p *Policy) matchShellRules(deny bool, cmdLine string, ins ShellInspection) (bool, string) {
	trimmed := strings.TrimSpace(cmdLine)
	if matched, rule := p.matchRules(deny, []string{"Bash"}, trimmed, trimmed); matched {
		return true, rule
	}
	for _, c := range ins.Commands {
		if len(c.EffectiveArgv) > 0 {
			sub := strings.TrimSpace(strings.Join(c.EffectiveArgv, " "))
			if matched, rule := p.matchRules(deny, []string{"Bash"}, sub, sub); matched {
				return true, rule
			}
		}
		if len(c.RawArgv) > 0 {
			rawSub := strings.TrimSpace(strings.Join(c.RawArgv, " "))
			if matched, rule := p.matchRules(deny, []string{"Bash"}, rawSub, rawSub); matched {
				return true, rule
			}
		}
	}
	return false, ""
}

func (p *Policy) matchShellAskRules(cmdLine string, ins ShellInspection) (bool, string) {
	trimmed := strings.TrimSpace(cmdLine)
	if matched, rule := p.matchAskRules([]string{"Bash"}, trimmed, trimmed); matched {
		return true, rule
	}
	for _, c := range ins.Commands {
		if len(c.EffectiveArgv) > 0 {
			sub := strings.TrimSpace(strings.Join(c.EffectiveArgv, " "))
			if matched, rule := p.matchAskRules([]string{"Bash"}, sub, sub); matched {
				return true, rule
			}
		}
		if len(c.RawArgv) > 0 {
			rawSub := strings.TrimSpace(strings.Join(c.RawArgv, " "))
			if matched, rule := p.matchAskRules([]string{"Bash"}, rawSub, rawSub); matched {
				return true, rule
			}
		}
	}
	return false, ""
}

func (p *Policy) matchAskRules(tools []string, absTarget, rawTarget string) (bool, string) {
	p.mu.RLock()
	rules := append([]string(nil), p.askRules...)
	p.mu.RUnlock()
	return p.matchesRuleList(rules, tools, absTarget, rawTarget)
}

func (p *Policy) isWithinWorkDirs(absTarget string) bool {
	p.mu.RLock()
	roots := append([]string(nil), p.workDirs...)
	p.mu.RUnlock()
	for _, root := range roots {
		if isWithinDir(absTarget, root) {
			return true
		}
	}
	return false
}

func (p *Policy) relativeTargets(absTarget string) []string {
	if !filepath.IsAbs(absTarget) {
		return nil
	}
	p.mu.RLock()
	roots := append([]string(nil), p.workDirs...)
	p.mu.RUnlock()

	var out []string
	seen := make(map[string]bool)
	add := func(root string, includeOutside bool) {
		if root == "" {
			return
		}
		if !includeOutside && !isWithinDir(absTarget, root) {
			return
		}
		if r, err := filepath.Rel(root, absTarget); err == nil {
			r = filepath.ToSlash(r)
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	for _, root := range roots {
		add(root, false)
	}
	add(p.workDir, true)
	return out
}

func (p *Policy) matchesRuleList(rules []string, tools []string, absTarget, rawTarget string) (bool, string) {
	relTargets := p.relativeTargets(absTarget)
	if len(relTargets) == 0 {
		relTargets = []string{""}
	}
	for _, rule := range rules {
		for _, toolName := range tools {
			for _, relTarget := range relTargets {
				if matchPermRule(rule, toolName, absTarget, relTarget, rawTarget) {
					return true, rule
				}
			}
		}
	}
	return false, ""
}

func matchPermRule(rule, toolName, absTarget, relTarget, rawTarget string) bool {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return false
	}
	if strings.EqualFold(rule, toolName) {
		return true
	}
	open := strings.IndexByte(rule, '(')
	if open <= 0 || !strings.HasSuffix(rule, ")") {
		return false
	}
	ruleTool := strings.TrimSpace(rule[:open])
	if !strings.EqualFold(ruleTool, toolName) {
		return false
	}
	spec := strings.TrimSpace(rule[open+1 : len(rule)-1])
	if spec == "" || spec == "*" {
		return true
	}

	if strings.EqualFold(toolName, "Bash") {
		if strings.HasSuffix(spec, ":*") {
			prefix := strings.TrimSuffix(spec, ":*")
			if prefix == "" {
				return true
			}
			return rawTarget == prefix || strings.HasPrefix(rawTarget, prefix+" ") || strings.HasPrefix(rawTarget, prefix+"\t")
		}
		return wildcardMatch(spec, rawTarget)
	}

	if strings.EqualFold(toolName, "WebSearch") {
		return wildcardMatch(spec, rawTarget)
	}

	if strings.EqualFold(toolName, "WebFetch") {
		host := strings.ToLower(rawTarget)
		lowerSpec := strings.ToLower(spec)
		if strings.HasPrefix(lowerSpec, "domain:") {
			d := strings.TrimSpace(lowerSpec[len("domain:"):])
			if strings.HasPrefix(d, "*.") {
				return host == d[2:] || strings.HasSuffix(host, d[1:])
			}
			return host == d
		}
		return wildcardMatch(lowerSpec, host)
	}

	candidates := []string{
		filepath.ToSlash(rawTarget),
		filepath.ToSlash(absTarget),
		filepath.Base(absTarget),
	}
	if relTarget != "" && !strings.HasPrefix(relTarget, "..") {
		candidates = append(candidates, relTarget)
	}
	for _, cand := range candidates {
		if cand != "" && glob.Match(spec, cand) {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern, target string) bool {
	if !strings.Contains(pattern, "*") {
		return target == pattern
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(target, parts[0]) {
		return false
	}
	pos := len(parts[0])
	for i := 1; i < len(parts)-1; i++ {
		idx := strings.Index(target[pos:], parts[i])
		if idx < 0 {
			return false
		}
		pos += idx + len(parts[i])
	}
	last := parts[len(parts)-1]
	return strings.HasSuffix(target[pos:], last)
}

func (p *Policy) isSessionAllowed(key string) bool {
	if key == "" {
		return false
	}
	p.mu.RLock()
	ok := p.sessionAllow[key]
	p.mu.RUnlock()
	return ok
}

func (p *Policy) resolvePath(target string) string {
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Clean(filepath.Join(p.workDir, target))
}

func isWithinDir(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func checkProtectedGovernancePath(absTarget, workDir string) string {
	slash := filepath.ToSlash(absTarget)
	// Managed worktrees live under <repo>/.pxs/worktrees/<slug> or ~/.pxs/worktrees/<id>.
	// Evaluate paths inside such a worktree relative to the worktree root so normal source
	// files are not false-positively flagged by the ancestor "/.pxs/" directory, while
	// <worktree>/.pxs/*, <worktree>/.git/hooks/*, and parent <repo>/.pxs/* remain protected.
	if workDir != "" {
		workSlash := strings.TrimRight(filepath.ToSlash(workDir), "/")
		if strings.Contains(workSlash, "/.pxs/worktrees/") && (slash == workSlash || strings.HasPrefix(slash, workSlash+"/")) {
			slash = strings.TrimPrefix(slash, workSlash)
		}
	}
	protectedSegments := []string{
		"/.git/hooks",
		"/.git/config",
		"/.claude/", // hook configs of another coding agent (security guard only; pxs does not read it)
		"/.pxs/",
		"/.ssh/",
	}
	for _, seg := range protectedSegments {
		if strings.Contains(slash+"/", seg) {
			return fmt.Sprintf("protected governance/security path (%s)", strings.Trim(seg, "/"))
		}
	}
	base := filepath.Base(absTarget)
	if base == ".bashrc" || base == ".zshrc" || base == ".profile" {
		return fmt.Sprintf("shell startup file (%s)", base)
	}
	return ""
}

func detectCatastrophicCommand(ins ShellInspection) string {
	for _, c := range ins.Commands {
		if len(c.EffectiveArgv) == 0 {
			continue
		}
		bin := filepath.Base(c.EffectiveArgv[0])
		args := c.EffectiveArgv[1:]
		switch bin {
		case "rm":
			hasRF := false
			for _, a := range args {
				if strings.HasPrefix(a, "-") && (strings.Contains(a, "r") || strings.Contains(a, "R")) && strings.Contains(a, "f") {
					hasRF = true
				}
			}
			for _, a := range args {
				clean := strings.TrimRight(a, "/")
				if a == "/" || a == "/*" || clean == "~" || a == "$HOME" {
					return "refusing catastrophic rm target: " + a
				}
				if hasRF && (a == "." || a == "..") {
					return "refusing destructive rm -rf on workspace root: " + a
				}
			}
		case "mkfs", "fdisk", "sfdisk", "parted":
			return "refusing disk formatting utility: " + bin
		}
	}
	return ""
}

func isBannedInlineInterpreter(bin string, args []string) bool {
	flags, ok := bannedInterpreterFlags[bin]
	if !ok {
		return false
	}
	for _, a := range args {
		for _, f := range flags {
			if a == f {
				return true
			}
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
	}
	return false
}

func isSafeReadOnlyCommand(bin string, args []string) bool {
	if safeReadOnlyBinaries[bin] {
		return true
	}
	switch bin {
	case "find":
		for _, a := range args {
			if a == "-delete" || a == "-exec" || a == "-execdir" || a == "-ok" {
				return false
			}
		}
		return true
	case "git":
		if len(args) == 0 {
			return true
		}
		sub := args[0]
		switch sub {
		case "status", "diff", "log", "show", "rev-parse", "ls-files", "blame":
			return true
		case "branch":
			return len(args) == 1 || args[1] == "-a" || args[1] == "-r" || args[1] == "--list" || args[1] == "--show-current"
		}
		return false
	case "go":
		if len(args) > 0 && (args[0] == "version" || args[0] == "env" || args[0] == "list" || args[0] == "doc") {
			return true
		}
		return false
	}
	return false
}

func deriveShellRuleKey(raw string, ins ShellInspection, hasBannedInline bool) string {
	if hasBannedInline || len(ins.Commands) != 1 || len(ins.Redirects) > 0 || ins.HasSubshellExpansion {
		return "bash-exact:" + strings.TrimSpace(raw)
	}
	argv := ins.Commands[0].EffectiveArgv
	if len(argv) == 0 {
		return "bash-exact:" + strings.TrimSpace(raw)
	}
	bin := filepath.Base(argv[0])
	if len(argv) >= 2 && (bin == "go" || bin == "git" || bin == "npm" || bin == "pnpm" || bin == "cargo" || bin == "make" || bin == "pytest") {
		return "bash-prefix:" + bin + " " + argv[1]
	}
	return "bash-exact:" + strings.TrimSpace(raw)
}
