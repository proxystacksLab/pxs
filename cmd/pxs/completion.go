package main

import (
	"fmt"
	"os"
	"strings"
)

var completionSubcommands = []string{
	"login", "logout", "config", "update", "completion", "connect", "bench", "share", "mcp", "doctor", "sessions", "acp", "version", "help",
}

var completionFlags = []string{
	"--preset", "--model", "-m", "--base-url", "--wire", "--mode", "--permission-mode",
	"--auto-edit", "--plan", "--bypass", "--yolo", "--dangerously-skip-permissions",
	"--output-format", "--input-format", "--sandbox", "--no-sandbox", "--effort", "--json-schema",
	"--resume", "-r", "--continue", "-c", "--fork-session", "--max-turns", "--tools",
	"--allowedTools", "--allowed-tools", "--disallowedTools", "--disallowed-tools",
	"--system-prompt", "--system-prompt-file", "--append-system-prompt", "--agent",
	"--cwd", "-C", "--worktree", "-w", "--add-dir", "--mcp-config", "--settings",
	"--fallback-model", "--verbose", "--debug", "-d", "--debug-filter", "--session-id",
	"--permission-prompt-tool", "--print", "-p", "--help", "-h", "--version", "-v",
	"--scope", "--check", "--key", "-k", "--manual", "--device", "--no-browser", "--referral-uid", "--upload", "-o",
}

func runCompletion(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Error: usage: pxs completion <bash|zsh|fish|powershell>")
		return 1
	}
	script, err := completionScript(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	fmt.Print(script)
	return 0
}

func completionScript(shell string) (string, error) {
	shell = strings.ToLower(strings.TrimSpace(shell))
	words := strings.Join(append(append([]string(nil), completionSubcommands...), completionFlags...), " ")
	subcommands := strings.Join(completionSubcommands, " ")
	flags := strings.Join(completionFlags, " ")

	switch shell {
	case "bash":
		return `# bash completion for pxs (including mcp serve)
_pxs_complete() {
    local cur prev
    COMPREPLY=()
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"

    if [ "$COMP_CWORD" -eq 1 ]; then
        COMPREPLY=( $(compgen -W "` + words + `" -- "$cur") )
        return 0
    fi

    case "$prev" in
        completion)
            COMPREPLY=( $(compgen -W "bash zsh fish powershell" -- "$cur") )
            return 0
            ;;
        config)
            COMPREPLY=( $(compgen -W "list get set unset" -- "$cur") )
            return 0
            ;;
        mcp)
            COMPREPLY=( $(compgen -W "list get add remove serve" -- "$cur") )
            return 0
            ;;
        connect)
            COMPREPLY=( $(compgen -W "claude opencode codex cline all" -- "$cur") )
            return 0
            ;;
        --scope)
            COMPREPLY=( $(compgen -W "user project" -- "$cur") )
            return 0
            ;;
        --output-format)
            COMPREPLY=( $(compgen -W "text json stream-json" -- "$cur") )
            return 0
            ;;
        --input-format)
            COMPREPLY=( $(compgen -W "text stream-json" -- "$cur") )
            return 0
            ;;
        --mode|--permission-mode)
            COMPREPLY=( $(compgen -W "default auto-edit plan bypass" -- "$cur") )
            return 0
            ;;
        --wire)
            COMPREPLY=( $(compgen -W "auto anthropic openai" -- "$cur") )
            return 0
            ;;
        --effort)
            COMPREPLY=( $(compgen -W "low medium high max off auto" -- "$cur") )
            return 0
            ;;
    esac

    if [[ "$cur" == -* ]]; then
        COMPREPLY=( $(compgen -W "` + flags + `" -- "$cur") )
    fi
    return 0
}
complete -F _pxs_complete pxs
`, nil
	case "zsh":
		return `#compdef pxs
# zsh completion for pxs (including mcp serve)
_pxs() {
    local -a subcommands flags shells
    subcommands=(` + subcommands + `)
    flags=(` + flags + `)
    shells=(bash zsh fish powershell)

    if (( CURRENT == 2 )); then
        _describe 'command' subcommands
        _describe 'flag' flags
        return
    fi

    case "$words[2]" in
        completion)
            _describe 'shell' shells
            ;;
        config)
            local -a actions
            actions=(list get set unset)
            _describe 'config action' actions
            ;;
        mcp)
            local -a actions
            actions=(list get add remove serve)
            _describe 'mcp action' actions
            ;;
        connect)
            local -a targets
            targets=(claude opencode codex cline all)
            _describe 'connect target' targets
            ;;
        *)
            _describe 'flag' flags
            ;;
    esac
}
compdef _pxs pxs
`, nil
	case "fish":
		var b strings.Builder
		b.WriteString("# fish completion for pxs (including mcp serve)\n")
		b.WriteString("# Flags: " + flags + "\n")
		for _, sub := range completionSubcommands {
			fmt.Fprintf(&b, "complete -c pxs -n '__fish_use_subcommand' -a %q\n", sub)
		}
		fmt.Fprintf(&b, "complete -c pxs -n '__fish_seen_subcommand_from completion' -a %q\n", "bash zsh fish powershell")
		fmt.Fprintf(&b, "complete -c pxs -n '__fish_seen_subcommand_from config' -a %q\n", "list get set unset")
		fmt.Fprintf(&b, "complete -c pxs -n '__fish_seen_subcommand_from mcp' -a %q\n", "list get add remove serve")
		fmt.Fprintf(&b, "complete -c pxs -n '__fish_seen_subcommand_from connect' -a %q\n", "claude opencode codex cline all")
		for _, flag := range completionFlags {
			name := strings.TrimLeft(flag, "-")
			if strings.HasPrefix(flag, "--") {
				fmt.Fprintf(&b, "complete -c pxs -l %s\n", name)
			} else if strings.HasPrefix(flag, "-") && len(name) == 1 {
				fmt.Fprintf(&b, "complete -c pxs -s %s\n", name)
			}
		}
		return b.String(), nil
	case "powershell":
		return `# PowerShell completion for pxs (including mcp serve)
Register-ArgumentCompleter -Native -CommandName pxs -ScriptBlock {
    param($wordToComplete, $commandAst, $cursorPosition)
    $subcommands = '` + subcommands + `' -split ' '
    $flags = '` + flags + `' -split ' '
    $elements = $commandAst.CommandElements | ForEach-Object { $_.ToString() }
    $candidates = @()
    if ($elements.Count -le 2) {
        $candidates = $subcommands + $flags
    } else {
        switch ($elements[1]) {
            'completion' { $candidates = @('bash','zsh','fish','powershell') }
            'config' { $candidates = @('list','get','set','unset') }
            'mcp' { $candidates = @('list','get','add','remove','serve') }
            'connect' { $candidates = @('claude','opencode','codex','cline','all') }
            default { $candidates = $flags }
        }
    }
    $candidates | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
        [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterValue', $_)
    }
}
`, nil
	}
	return "", fmt.Errorf("unknown shell %q (available: bash, zsh, fish, powershell)", shell)
}
