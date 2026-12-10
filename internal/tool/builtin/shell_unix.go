//go:build !windows

package builtin

import "github.com/proxystacksLab/pxs/internal/pkg/shell"

// ResolveShell returns the POSIX shell used to execute Bash tool commands.
func ResolveShell() (bin string, argsFor func(string) []string, kind string) {
	return shell.Resolve()
}
