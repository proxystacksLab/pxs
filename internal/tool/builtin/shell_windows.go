//go:build windows

package builtin

import "github.com/proxystacksLab/pxs/internal/pkg/shell"

// ResolveShell picks the best available Windows command shell in this order:
// PXS_SHELL, Git Bash, PowerShell/pwsh, then cmd.exe.
func ResolveShell() (bin string, argsFor func(string) []string, kind string) {
	return shell.Resolve()
}
