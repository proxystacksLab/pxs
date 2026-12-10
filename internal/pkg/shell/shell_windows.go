//go:build windows

package shell

import (
	"os"
	"os/exec"
)

// Resolve picks the best available Windows command shell in this order:
// PXS_SHELL, Git Bash, PowerShell/pwsh, then cmd.exe.
func Resolve() (bin string, argsFor func(string) []string, kind string) {
	return resolveWindowsShell(windowsShellProbe{
		getenv:   os.Getenv,
		lookPath: exec.LookPath,
		fileExists: func(path string) bool {
			st, err := os.Stat(path)
			return err == nil && !st.IsDir()
		},
	})
}
