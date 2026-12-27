// Package faketoolchain stands up go commands that answer as if installed in a
// GOROOT of their own, for tests of what a change of toolchain invalidates
// without needing two toolchains installed.
package faketoolchain

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Toolchain is a go command and the GOROOT it reports.
type Toolchain struct {
	Root string
}

// New returns a toolchain of version, laid out as an installed one: a go
// command in bin and a VERSION file.
func New(t *testing.T, version string) Toolchain {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in go command is a shell script")
	}
	goPath, goRoot := realGo(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("faketoolchain: %v", err)
	}
	tc := Toolchain{Root: root}
	// Runs the real go command, which reports root as its GOROOT.
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = env ]; then\n\t%q \"$@\" | sed 's|%s|%s|g'\nelse\n\texec %q \"$@\"\nfi\n", goPath, goRoot, root, goPath)
	writeExecutable(t, filepath.Join(root, "bin", "go"), script)
	tc.Upgrade(t, version)
	return tc
}

// Upgrade replaces the toolchain in place: the same GOROOT, another version.
func (tc Toolchain) Upgrade(t *testing.T, version string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(tc.Root, "VERSION"), []byte(version+"\n"), 0o600); err != nil {
		t.Fatalf("faketoolchain: %v", err)
	}
}

// Use puts the toolchain's go command first on PATH.
func (tc Toolchain) Use(t *testing.T) {
	t.Helper()
	use(t, filepath.Join(tc.Root, "bin"))
}

// Shim puts first on PATH a go command that is in no GOROOT, running that of
// whichever toolchain the returned function was last given, as version
// managers do.
func Shim(t *testing.T, first Toolchain) (choose func(Toolchain)) {
	t.Helper()
	dir := t.TempDir()
	choice := filepath.Join(dir, "choice")
	choose = func(tc Toolchain) {
		t.Helper()
		if err := os.WriteFile(choice, []byte(filepath.Join(tc.Root, "bin", "go")), 0o600); err != nil {
			t.Fatalf("faketoolchain: %v", err)
		}
	}
	choose(first)
	writeExecutable(t, filepath.Join(dir, "shims", "go"), fmt.Sprintf("#!/bin/sh\nexec \"$(cat %q)\" \"$@\"\n", choice))
	use(t, filepath.Join(dir, "shims"))
	return choose
}

func use(t *testing.T, bin string) {
	t.Helper()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeExecutable(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("faketoolchain: %v", err)
	}
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // a go command has to be executable
		t.Fatalf("faketoolchain: %v", err)
	}
}

// realGo returns the go command the tests run under and its GOROOT, pinning
// the environment so that no other toolchain is switched to.
func realGo(t *testing.T) (path, root string) {
	t.Helper()
	if v := os.Getenv("FAKETOOLCHAIN_REAL_GO"); v != "" {
		return v, os.Getenv("FAKETOOLCHAIN_REAL_GOROOT")
	}
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOROOT", "")
	path, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("faketoolchain: %v", err)
	}
	out, err := exec.CommandContext(context.Background(), path, "env", "GOROOT", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatalf("faketoolchain: go env: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		t.Fatalf("faketoolchain: go env printed %q", out)
	}
	// Kept apart from the temporary HOME a test may set.
	t.Setenv("GOCACHE", lines[1])
	t.Setenv("GOMODCACHE", lines[2])
	t.Setenv("FAKETOOLCHAIN_REAL_GO", path)
	t.Setenv("FAKETOOLCHAIN_REAL_GOROOT", lines[0])
	return path, lines[0]
}
