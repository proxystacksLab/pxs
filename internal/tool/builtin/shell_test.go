package builtin

import (
	"slices"
	"testing"

	"github.com/proxystacksLab/pxs/internal/permission"
	pkgShell "github.com/proxystacksLab/pxs/internal/pkg/shell"
)

func TestResolveShellWrapper(t *testing.T) {
	bin, argsFor, kind := ResolveShell()
	wantBin, _, wantKind := pkgShell.Resolve()
	if bin != wantBin || kind != wantKind {
		t.Fatalf("ResolveShell() = (%q, %q), want shell.Resolve (%q, %q)", bin, kind, wantBin, wantKind)
	}
	if argsFor == nil || len(argsFor("echo hi")) == 0 {
		t.Fatal("ResolveShell() returned nil or empty argsFor")
	}
}

func TestWrapSandboxUsesResolverArgsWhenUnwrapped(t *testing.T) {
	powerShellArgs := func(cmd string) []string {
		return []string{"-NoProfile", "-NonInteractive", "-Command", cmd}
	}
	bin, args := permission.WrapSandbox(t.TempDir(), "powershell.exe", "echo hi", false, powerShellArgs)
	if bin != "powershell.exe" {
		t.Fatalf("unexpected shell binary %q", bin)
	}
	want := []string{"-NoProfile", "-NonInteractive", "-Command", "echo hi"}
	if !slices.Equal(args, want) {
		t.Fatalf("WrapSandbox args = %#v, want %#v", args, want)
	}
}

func TestWindowsSandboxStatus(t *testing.T) {
	available, detail := permission.SandboxStatus("windows")
	if available || detail != "unavailable on windows" {
		t.Fatalf("SandboxStatus(windows) = (%t, %q), want (false, unavailable on windows)", available, detail)
	}
}
