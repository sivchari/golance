//go:build unix

package analysis

import (
	"os"
	"path/filepath"
	"testing"
)

// A released binary carries the GOROOT of the machine that built it, so the
// standard library has to be found through the user's go command.
func TestNewDriver_StandardLibraryFollowsGoCommand(t *testing.T) {
	goroot := t.TempDir()
	bin := t.TempDir()
	script := "#!/bin/sh\necho " + goroot + "\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil { //nolint:gosec // the fake go command must be executable
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(goroot, "VERSION"), []byte("go1.26.0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	d, err := NewDriver()
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	dir := filepath.Join(goroot, "src", "io")
	if got := d.dependencyModule(dir); got.GoVersion != "" || got.Path != "" {
		t.Errorf("standard library module = %+v, want none", got)
	}
	if !d.immutable(dir) {
		t.Errorf("%s is not treated as immutable", dir)
	}
}
