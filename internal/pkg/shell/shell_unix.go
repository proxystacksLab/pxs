//go:build !windows

package shell

import "os"

// Resolve returns the POSIX shell used to execute shell commands.
func Resolve() (bin string, argsFor func(string) []string, kind string) {
	if _, err := os.Stat("/bin/bash"); err == nil {
		return "/bin/bash", posixShellArgs, "bash"
	}
	return "/bin/sh", posixShellArgs, "sh"
}
