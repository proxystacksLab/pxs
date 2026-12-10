package projectctx_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/pkg/shell"
	"github.com/proxystacksLab/pxs/internal/projectctx"
)

func TestLoadInstructionsRecursiveAtIncludeAndCycleSafety(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	_ = os.MkdirAll(filepath.Join(workDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(workDir, "docs", "a.md"), []byte("Alpha rule\n@b.md\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "docs", "b.md"), []byte("Beta rule\n@a.md\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte(strings.Join([]string{
		"Top instruction",
		"@docs/a.md",
		"```md",
		"@docs/should_not_expand.md",
		"```",
	}, "\n")), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "docs", "should_not_expand.md"), []byte("MUST_NOT_APPEAR"), 0o644)

	b := projectctx.Load(workDir)
	if !strings.Contains(b.Instructions, "Top instruction") ||
		!strings.Contains(b.Instructions, "Alpha rule") ||
		!strings.Contains(b.Instructions, "Beta rule") {
		t.Fatalf("expected recursive @include content in Instructions, got:\n%s", b.Instructions)
	}
	if strings.Contains(b.Instructions, "MUST_NOT_APPEAR") {
		t.Fatalf("should NOT expand @path inside fenced code block:\n%s", b.Instructions)
	}
}

func TestDiscoverSkillsAndCustomCommands(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	// Skill
	skillDir := filepath.Join(workDir, ".pxs", "skills", "deploy")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: deploy-app\ndescription: Deploy safely\n---\nInstructions here.\n"), 0o644)

	// Global vs project command override + namespaced subdir command
	globalCmds := filepath.Join(homeDir, ".pxs", "commands")
	_ = os.MkdirAll(globalCmds, 0o755)
	_ = os.WriteFile(filepath.Join(globalCmds, "review.md"), []byte("Global review $ARGUMENTS"), 0o644)

	projCmds := filepath.Join(workDir, ".pxs", "commands", "git")
	_ = os.MkdirAll(projCmds, 0o755)
	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "commands", "review.md"), []byte("---\ndescription: Project PR review\n---\nReview PR scope: $ARGUMENTS\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projCmds, "commit.md"), []byte("# Conventional Commit\nWrite a clean commit message.\n"), 0o644)

	b := projectctx.Load(workDir)
	if len(b.Skills) != 1 || b.Skills[0].Name != "deploy-app" || b.Skills[0].Description != "Deploy safely" {
		t.Fatalf("unexpected Skills discovered: %+v", b.Skills)
	}
	if len(b.Commands) != 2 {
		t.Fatalf("expected 2 custom commands, got %+v", b.Commands)
	}

	var reviewCmd, commitCmd *projectctx.CustomCommand
	for i := range b.Commands {
		switch b.Commands[i].Name {
		case "review":
			reviewCmd = &b.Commands[i]
		case "git:commit":
			commitCmd = &b.Commands[i]
		}
	}
	if reviewCmd == nil || reviewCmd.Description != "Project PR review" {
		t.Fatalf("expected project review command override, got %+v", reviewCmd)
	}
	if got := reviewCmd.Expand("internal/mcp"); got != "Review PR scope: internal/mcp" {
		t.Fatalf("unexpected Expand output with $ARGUMENTS: %q", got)
	}
	if commitCmd == nil || commitCmd.Description != "Conventional Commit" {
		t.Fatalf("expected namespaced git:commit command, got %+v", commitCmd)
	}
	if got := commitCmd.Expand("fix tests"); !strings.Contains(got, "Arguments: fix tests") {
		t.Fatalf("expected appended Arguments when template has no $ARGUMENTS: %q", got)
	}
}

func TestLifecycleHooksPreToolUseAndUserPromptSubmitVeto(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	_ = os.MkdirAll(filepath.Join(workDir, ".pxs"), 0o755)
	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{
		"hooks": {
			"PreToolUse": [{
				"matcher": "Bash",
				"hooks": [{"type": "command", "command": "grep -q rm && echo 'rm vetoed' >&2 && exit 2 || exit 0"}]
			}],
			"UserPromptSubmit": [{
				"hooks": [{"type": "command", "command": "grep -q BLOCK_ME && echo 'prompt blocked' >&2 && exit 2 || exit 0"}]
			}]
		}
	}`), 0o644)

	b := projectctx.Load(workDir)
	ctx := context.Background()

	if err := b.RunPreToolUse(ctx, "Read", json.RawMessage(`{"file_path":"a.go"}`)); err != nil {
		t.Fatalf("non-matching tool should pass PreToolUse, got %v", err)
	}
	if err := b.RunPreToolUse(ctx, "Bash", json.RawMessage(`{"command":"ls -la"}`)); err != nil {
		t.Fatalf("safe Bash command should pass PreToolUse, got %v", err)
	}
	if err := b.RunPreToolUse(ctx, "Bash", json.RawMessage(`{"command":"rm -rf /tmp/x"}`)); err == nil || !strings.Contains(err.Error(), "rm vetoed") {
		t.Fatalf("expected exit code 2 PreToolUse veto, got %v", err)
	}

	if err := b.RunUserPromptSubmit(ctx, "s1", "hello world"); err != nil {
		t.Fatalf("safe prompt should pass UserPromptSubmit, got %v", err)
	}
	if err := b.RunUserPromptSubmit(ctx, "s1", "please BLOCK_ME now"); err == nil || !strings.Contains(err.Error(), "prompt blocked") {
		t.Fatalf("expected exit code 2 UserPromptSubmit veto, got %v", err)
	}
}

func TestCustomAgentsAndExtendedLifecycleHooks(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	_ = os.MkdirAll(filepath.Join(workDir, ".pxs", "agents"), 0o755)
	_ = os.MkdirAll(filepath.Join(homeDir, ".pxs", "agents"), 0o755)
	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "agents", "reviewer.md"),
		[]byte("---\nname: code-reviewer\ndescription: Reviews diffs\ntools: Read, Grep\nmodel: haiku\n---\nYou are a strict reviewer.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(homeDir, ".pxs", "agents", "helper.md"),
		[]byte("---\ndescription: Global helper\n---\nHelp out.\n"), 0o644)

	_ = os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{
		"hooks": {
			"SessionStart": [{"matcher": "startup", "hooks": [{"type": "command", "command": "echo 'branch: main'"}]}],
			"UserPromptSubmit": [{"hooks": [{"type": "command", "command": "echo extra-context-42"}]}],
			"PreCompact": [{"matcher": "manual", "hooks": [{"type": "command", "command": "echo precompact >> hooks.log"}]}],
			"SubagentStop": [{"hooks": [{"type": "command", "command": "echo subagent >> hooks.log"}]}],
			"Notification": [{"hooks": [{"type": "command", "command": "echo notify >> hooks.log"}]}]
		}
	}`), 0o644)

	b := projectctx.Load(workDir)
	if len(b.Agents) != 2 || b.Agents[0].Name != "code-reviewer" || b.Agents[1].Name != "helper" {
		t.Fatalf("unexpected agents: %+v", b.Agents)
	}
	rev := b.Agents[0]
	if rev.Model != "haiku" || len(rev.Tools) != 2 || rev.Tools[0] != "Read" || rev.Tools[1] != "Grep" || rev.Prompt != "You are a strict reviewer." {
		t.Fatalf("unexpected reviewer agent: %+v", rev)
	}
	if b.Agents[1].Description != "Global helper" || len(b.Agents[1].Tools) != 0 {
		t.Fatalf("unexpected helper agent: %+v", b.Agents[1])
	}

	ctx := context.Background()
	if got := b.RunSessionStart(ctx, "s", "startup"); got != "branch: main" {
		t.Fatalf("unexpected SessionStart context: %q", got)
	}
	if got := b.RunSessionStart(ctx, "s", "resume"); got != "" {
		t.Fatalf("SessionStart matcher should skip resume, got %q", got)
	}
	extra, err := b.RunUserPromptSubmitWithContext(ctx, "s", "hello")
	if err != nil || extra != "extra-context-42" {
		t.Fatalf("unexpected UserPromptSubmit context: %q err=%v", extra, err)
	}
	b.RunPreCompact(ctx, "s", "auto")
	b.RunPreCompact(ctx, "s", "manual")
	b.RunSubagentStop(ctx, "s", "Explore")
	b.RunNotification(ctx, "s", "needs permission")
	logged, _ := os.ReadFile(filepath.Join(workDir, "hooks.log"))
	if string(logged) != "precompact\nsubagent\nnotify\n" {
		t.Fatalf("unexpected hook log:\n%s", logged)
	}
}

func TestAgentsMdIsPrimaryAndAgentMdAlias(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))

	_ = os.MkdirAll(filepath.Join(homeDir, ".pxs"), 0o700)
	_ = os.WriteFile(filepath.Join(homeDir, ".pxs", "AGENTS.md"), []byte("GLOBAL-RULE"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("PROJECT-RULE"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "AGENT.md"), []byte("ALIAS-RULE"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "AGENTS.local.md"), []byte("LOCAL-RULE"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "CLAUDE.md"), []byte("LEGACY-RULE"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "PXS.md"), []byte("OLD-PXS-RULE"), 0o644)

	b := projectctx.Load(workDir)
	for _, want := range []string{"GLOBAL-RULE", "PROJECT-RULE", "ALIAS-RULE", "LOCAL-RULE"} {
		if !strings.Contains(b.Instructions, want) {
			t.Fatalf("expected %s in instructions:\n%s", want, b.Instructions)
		}
	}
	for _, unwanted := range []string{"LEGACY-RULE", "OLD-PXS-RULE"} {
		if strings.Contains(b.Instructions, unwanted) {
			t.Fatalf("did not expect %s to be loaded:\n%s", unwanted, b.Instructions)
		}
	}
}

func TestLoadSettingsMergingAndOutputStyles(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	userPXS := filepath.Join(homeDir, ".pxs")
	t.Setenv("PXS_HOME", userPXS)

	if err := os.MkdirAll(userPXS, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, ".pxs"), 0o755); err != nil {
		t.Fatal(err)
	}
	extraSettings := filepath.Join(t.TempDir(), "extra-settings.json")
	if err := os.WriteFile(filepath.Join(userPXS, "settings.json"), []byte(`{
		"model":"user-model", "outputStyle":"explanatory",
		"env":{"PXS_TEST_SHARED":"user","PXS_TEST_USER":"1"},
		"permissions":{"defaultMode":"plan","ask":["Bash(user *)"],"additionalDirectories":["user-extra"]}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{
		"model":"project-model",
		"env":{"PXS_TEST_SHARED":"project"},
		"statusLine":{"type":"command","command":"echo status","padding":2},
		"permissions":{"ask":["Bash(project *)"],"additionalDirectories":["project-extra"]}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.local.json"), []byte(`{
		"outputStyle":"learning", "permissions":{"defaultMode":"auto-edit"}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraSettings, []byte(`{
		"model":"extra-model", "outputStyle":"review", "env":{"PXS_TEST_EXTRA":"1"},
		"permissions":{"defaultMode":"bypass","additionalDirectories":["cli-extra"]}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	settings := projectctx.LoadSettings(workDir, []string{extraSettings})
	if settings.Model != "extra-model" || settings.OutputStyle != "review" || settings.Permissions.DefaultMode != "bypass" {
		t.Fatalf("later settings file did not win: %+v", settings)
	}
	if settings.Env["PXS_TEST_SHARED"] != "project" || settings.Env["PXS_TEST_USER"] != "1" || settings.Env["PXS_TEST_EXTRA"] != "1" {
		t.Fatalf("unexpected merged env: %v", settings.Env)
	}
	if settings.StatusLine == nil || settings.StatusLine.Command != "echo status" || settings.StatusLine.Padding != 2 {
		t.Fatalf("unexpected statusLine: %+v", settings.StatusLine)
	}
	if len(settings.Permissions.Ask) != 2 || len(settings.Permissions.AdditionalDirectories) != 3 {
		t.Fatalf("unexpected merged permissions: %+v", settings.Permissions)
	}

	userStyles := filepath.Join(userPXS, "output-styles")
	projectStyles := filepath.Join(workDir, ".pxs", "output-styles")
	if err := os.MkdirAll(userStyles, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projectStyles, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userStyles, "review.md"), []byte("---\nname: review\ndescription: User review\n---\nUSER-STYLE-PROMPT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectStyles, "review.md"), []byte("---\nname: review\ndescription: Project review\n---\nPROJECT-STYLE-PROMPT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	styles := projectctx.OutputStyles(workDir)
	if len(styles) < 4 || styles[0].Name != "default" || styles[1].Name != "explanatory" || styles[2].Name != "learning" {
		t.Fatalf("expected built-ins first, got %+v", styles)
	}
	var review *projectctx.OutputStyle
	for i := range styles {
		if styles[i].Name == "review" {
			review = &styles[i]
		}
	}
	if review == nil || review.Prompt != "PROJECT-STYLE-PROMPT" || review.Description != "Project review" || !strings.HasSuffix(review.Path, filepath.Join("output-styles", "review.md")) {
		t.Fatalf("expected project output style override, got %+v", review)
	}
}

func TestSessionEndHookAndHookSummary(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PXS_HOME", filepath.Join(homeDir, ".pxs"))
	if err := os.MkdirAll(filepath.Join(workDir, ".pxs"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, _, shellKind := shell.Resolve()
	writeCommand := "echo session-end >> hooks.log"
	switch shellKind {
	case "powershell":
		writeCommand = "Add-Content -Path hooks.log -Value session-end"
	case "cmd":
		writeCommand = "echo session-end>>hooks.log"
	}
	settings := `{"hooks":{"SessionEnd":[
		{"matcher":"exit","hooks":[{"type":"command","command":` + strconv.Quote(writeCommand) + `},{"type":"command","command":""}]},
		{"matcher":"clear","hooks":[{"type":"command","command":"echo wrong >> hooks.log"}]}
	]}}`
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	b := projectctx.Load(workDir)
	if got := b.HookSummary()["SessionEnd"]; got != 2 {
		t.Fatalf("expected HookSummary to count configured SessionEnd commands including empty specs, got %d", got)
	}
	b.RunSessionEnd(context.Background(), "s1", "other")
	if raw, err := os.ReadFile(filepath.Join(workDir, "hooks.log")); err == nil && len(raw) > 0 {
		t.Fatalf("non-matching SessionEnd hook ran: %q", raw)
	}
	b.RunSessionEnd(context.Background(), "s1", "exit")
	raw, err := os.ReadFile(filepath.Join(workDir, "hooks.log"))
	if err != nil || !strings.Contains(string(raw), "session-end") {
		t.Fatalf("expected matching SessionEnd hook output, raw=%q err=%v", raw, err)
	}
}

func TestSharedProjectSettingsCannotEnableBypass(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PXS_HOME", filepath.Join(home, ".pxs"))
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, ".pxs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{"permissions":{"defaultMode":"bypass"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := projectctx.LoadSettings(workDir, nil).Permissions.DefaultMode; got != "" {
		t.Fatalf("shared project settings must not enable bypass, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.json"), []byte(`{"permissions":{"defaultMode":"auto-edit"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := projectctx.LoadSettings(workDir, nil).Permissions.DefaultMode; got != "auto-edit" {
		t.Fatalf("non-bypass project defaultMode should apply, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".pxs", "settings.local.json"), []byte(`{"permissions":{"defaultMode":"bypass"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := projectctx.LoadSettings(workDir, nil).Permissions.DefaultMode; got != "bypass" {
		t.Fatalf("local (user-authored) settings may enable bypass, got %q", got)
	}
}
