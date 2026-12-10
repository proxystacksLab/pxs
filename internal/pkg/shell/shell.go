package shell

import (
	"os"
	"os/exec"
	"strings"
)

func posixShellArgs(cmd string) []string {
	return []string{"-c", cmd}
}

func powerShellArgs(cmd string) []string {
	return []string{"-NoProfile", "-NonInteractive", "-Command", cmd}
}

func cmdShellArgs(cmd string) []string {
	return []string{"/d", "/s", "/c", cmd}
}

// windowsShellProbe isolates host lookups so the Windows resolver can be
// table-tested on non-Windows development machines.
type windowsShellProbe struct {
	getenv     func(string) string
	lookPath   func(string) (string, error)
	fileExists func(string) bool
}

func cleanWindowsShellPath(path string) string {
	path = strings.TrimSpace(path)
	if len(path) >= 2 {
		if (path[0] == '"' && path[len(path)-1] == '"') || (path[0] == '\'' && path[len(path)-1] == '\'') {
			path = path[1 : len(path)-1]
		}
	}
	return path
}

func windowsExecutableBase(bin string) string {
	base := strings.ToLower(strings.TrimSpace(bin))
	if idx := strings.LastIndexAny(base, "/\\"); idx >= 0 {
		base = base[idx+1:]
	}
	return strings.TrimSuffix(base, ".exe")
}

func windowsShellFamily(bin string) (func(string) []string, string) {
	base := windowsExecutableBase(bin)
	switch base {
	case "cmd":
		return cmdShellArgs, "cmd"
	case "pwsh", "powershell":
		return powerShellArgs, "powershell"
	default:
		if base == "" {
			base = "custom"
		}
		return posixShellArgs, base
	}
}

func resolveWindowsShell(probe windowsShellProbe) (bin string, argsFor func(string) []string, kind string) {
	getenv := probe.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	lookPath := probe.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	fileExists := probe.fileExists
	if fileExists == nil {
		fileExists = func(path string) bool {
			st, err := os.Stat(path)
			return err == nil && !st.IsDir()
		}
	}

	if custom := cleanWindowsShellPath(getenv("PXS_SHELL")); custom != "" {
		argsFor, kind := windowsShellFamily(custom)
		return custom, argsFor, kind
	}
	// C:\Windows\System32\bash.exe is the WSL launcher: it runs commands inside a Linux VM with
	// different paths and environment, so only accept non-System32 bash (Git Bash, MSYS2, ...).
	if path, err := lookPath("bash.exe"); err == nil && path != "" && !isWindowsWSLBashLauncher(path) {
		argsFor, kind := windowsShellFamily(path)
		return path, argsFor, kind
	}
	if programFiles := strings.TrimSpace(getenv("ProgramFiles")); programFiles != "" {
		gitBash := strings.TrimRight(programFiles, "/\\") + `\Git\bin\bash.exe`
		if fileExists(gitBash) {
			return gitBash, posixShellArgs, "bash"
		}
	}
	for _, name := range []string{"pwsh.exe", "powershell.exe"} {
		if path, err := lookPath(name); err == nil && path != "" {
			return path, powerShellArgs, "powershell"
		}
	}
	if path, err := lookPath("cmd.exe"); err == nil && path != "" {
		return path, cmdShellArgs, "cmd"
	}
	return "cmd.exe", cmdShellArgs, "cmd"
}

func isWindowsWSLBashLauncher(path string) bool {
	p := strings.ToLower(strings.ReplaceAll(cleanWindowsShellPath(path), "/", `\`))
	return strings.HasSuffix(p, `\windows\system32\bash.exe`) || strings.HasSuffix(p, `\windows\sysnative\bash.exe`)
}

// KindLabel returns a human-readable label for a resolved shell kind.
func KindLabel(kind string) string {
	switch kind {
	case "powershell":
		return "PowerShell"
	case "cmd":
		return "cmd.exe"
	case "":
		return "the configured shell"
	default:
		return kind
	}
}
