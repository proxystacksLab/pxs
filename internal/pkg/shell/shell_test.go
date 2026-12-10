package shell

import (
	"errors"
	"slices"
	"testing"
)

func TestResolveWindowsShellTable(t *testing.T) {
	programFiles := `C:\Program Files`
	gitBash := programFiles + `\Git\bin\bash.exe`

	tests := []struct {
		name         string
		pxsShell     string
		programFiles string
		lookPaths    map[string]string
		existing     map[string]bool
		wantBin      string
		wantKind     string
		wantArgs     []string
	}{
		{
			name:     "PXS_SHELL powershell wins first",
			pxsShell: `"C:\Tools\pwsh.exe"`,
			lookPaths: map[string]string{
				"bash.exe": `C:\Git\bin\bash.exe`,
			},
			wantBin:  `C:\Tools\pwsh.exe`,
			wantKind: "powershell",
			wantArgs: []string{"-NoProfile", "-NonInteractive", "-Command", "echo hi"},
		},
		{
			name:     "PXS_SHELL cmd uses cmd arguments",
			pxsShell: `C:\Windows\System32\cmd.exe`,
			wantBin:  `C:\Windows\System32\cmd.exe`,
			wantKind: "cmd",
			wantArgs: []string{"/d", "/s", "/c", "echo hi"},
		},
		{
			name:     "PXS_SHELL unknown shell defaults to posix style",
			pxsShell: `C:\Tools\busybox.exe`,
			wantBin:  `C:\Tools\busybox.exe`,
			wantKind: "busybox",
			wantArgs: []string{"-c", "echo hi"},
		},
		{
			name: "bash from PATH beats PowerShell",
			lookPaths: map[string]string{
				"bash.exe": `C:\Program Files\Git\bin\bash.exe`,
				"pwsh.exe": `C:\Program Files\PowerShell\7\pwsh.exe`,
			},
			wantBin:  `C:\Program Files\Git\bin\bash.exe`,
			wantKind: "bash",
			wantArgs: []string{"-c", "echo hi"},
		},
		{
			name:         "WSL bash launcher in System32 is skipped for Git Bash",
			programFiles: programFiles,
			lookPaths: map[string]string{
				"bash.exe": `C:\Windows\System32\bash.exe`,
			},
			existing: map[string]bool{gitBash: true},
			wantBin:  gitBash,
			wantKind: "bash",
			wantArgs: []string{"-c", "echo hi"},
		},
		{
			name: "WSL bash launcher falls through to PowerShell",
			lookPaths: map[string]string{
				"bash.exe":       `C:\WINDOWS\system32\bash.exe`,
				"powershell.exe": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
			},
			wantBin:  `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
			wantKind: "powershell",
			wantArgs: []string{"-NoProfile", "-NonInteractive", "-Command", "echo hi"},
		},
		{
			name:         "Git Bash fallback under ProgramFiles",
			programFiles: programFiles,
			existing:     map[string]bool{gitBash: true},
			wantBin:      gitBash,
			wantKind:     "bash",
			wantArgs:     []string{"-c", "echo hi"},
		},
		{
			name: "pwsh preferred over powershell",
			lookPaths: map[string]string{
				"pwsh.exe":       `C:\Program Files\PowerShell\7\pwsh.exe`,
				"powershell.exe": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
			},
			wantBin:  `C:\Program Files\PowerShell\7\pwsh.exe`,
			wantKind: "powershell",
			wantArgs: []string{"-NoProfile", "-NonInteractive", "-Command", "echo hi"},
		},
		{
			name: "powershell fallback",
			lookPaths: map[string]string{
				"powershell.exe": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
			},
			wantBin:  `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
			wantKind: "powershell",
			wantArgs: []string{"-NoProfile", "-NonInteractive", "-Command", "echo hi"},
		},
		{
			name: "cmd fallback",
			lookPaths: map[string]string{
				"cmd.exe": `C:\Windows\System32\cmd.exe`,
			},
			wantBin:  `C:\Windows\System32\cmd.exe`,
			wantKind: "cmd",
			wantArgs: []string{"/d", "/s", "/c", "echo hi"},
		},
		{
			name:     "cmd final fallback without PATH hit",
			wantBin:  "cmd.exe",
			wantKind: "cmd",
			wantArgs: []string{"/d", "/s", "/c", "echo hi"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := windowsShellProbe{
				getenv: func(key string) string {
					switch key {
					case "PXS_SHELL":
						return tt.pxsShell
					case "ProgramFiles":
						return tt.programFiles
					default:
						return ""
					}
				},
				lookPath: func(name string) (string, error) {
					if path, ok := tt.lookPaths[name]; ok {
						return path, nil
					}
					return "", errors.New("not found")
				},
				fileExists: func(path string) bool {
					return tt.existing[path]
				},
			}

			bin, argsFor, kind := resolveWindowsShell(probe)
			if bin != tt.wantBin || kind != tt.wantKind {
				t.Fatalf("resolveWindowsShell() = (%q, %q), want (%q, %q)", bin, kind, tt.wantBin, tt.wantKind)
			}
			if got := argsFor("echo hi"); !slices.Equal(got, tt.wantArgs) {
				t.Fatalf("argsFor() = %#v, want %#v", got, tt.wantArgs)
			}
		})
	}
}

func TestShellArgumentConstruction(t *testing.T) {
	tests := []struct {
		name string
		fn   func(string) []string
		want []string
	}{
		{name: "posix", fn: posixShellArgs, want: []string{"-c", "printf hi"}},
		{name: "powershell", fn: powerShellArgs, want: []string{"-NoProfile", "-NonInteractive", "-Command", "printf hi"}},
		{name: "cmd", fn: cmdShellArgs, want: []string{"/d", "/s", "/c", "printf hi"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.fn("printf hi"); !slices.Equal(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestKindLabel(t *testing.T) {
	if got := KindLabel("powershell"); got != "PowerShell" {
		t.Fatalf("KindLabel(powershell) = %q", got)
	}
	if got := KindLabel("cmd"); got != "cmd.exe" {
		t.Fatalf("KindLabel(cmd) = %q", got)
	}
	if got := KindLabel("bash"); got != "bash" {
		t.Fatalf("KindLabel(bash) = %q", got)
	}
}
