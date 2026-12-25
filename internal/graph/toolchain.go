package graph

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Toolchain identifies the Go toolchain a Snapshot was loaded with: where it
// is installed and, since an upgrade can replace it there, its version.
type Toolchain struct {
	GOROOT  string `json:"goroot,omitempty"`
	Version string `json:"version,omitempty"`
	// Selection is the state of what the go command chose GOROOT from, or ""
	// if that cannot be told without asking it.
	Selection string `json:"selection,omitempty"`
}

// ID identifies the toolchain, or is "" for an unknown one.
func (t Toolchain) ID() string {
	if t.GOROOT == "" {
		return ""
	}
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s\x00%s", t.GOROOT, t.Version)
	return fmt.Sprintf("%016x", h.Sum64())
}

// fingerprintSuffix is what a toolchain adds to a build fingerprint, so that
// nothing derived under one is taken for derived under another.
func (t Toolchain) fingerprintSuffix() string {
	if id := t.ID(); id != "" {
		return "-go" + id
	}
	return ""
}

// findToolchain asks the go command run in dir under env which toolchain it
// uses, returning the zero Toolchain if it cannot say.
func findToolchain(dir string, env []string) Toolchain {
	// Read first, so that a change made meanwhile is noticed next time.
	selection := selectionState(dir, env)
	root, err := goRoot(dir, env)
	if err != nil || root == "" {
		return Toolchain{}
	}
	return Toolchain{GOROOT: root, Version: versionOf(root), Selection: selection}
}

// current reports whether the go command run in dir under env still uses t.
// It runs the go command only if what that chooses from has changed.
func (t Toolchain) current(dir string, env []string) bool {
	if t.GOROOT == "" || versionOf(t.GOROOT) != t.Version {
		return false
	}
	if t.Selection != "" && selectionState(dir, env) == t.Selection {
		return true
	}
	root, err := goRoot(dir, env)
	return err == nil && root == t.GOROOT
}

func goRoot(dir string, env []string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "go", "env", "GOROOT")
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("graph: go env GOROOT: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// versionFiles name a GOROOT's version: the first in a release, the second in
// a tree built from source.
var versionFiles = []string{"VERSION", "VERSION.cache"}

// versionOf returns what tells the toolchain in root apart from another that
// was installed there before.
func versionOf(root string) string {
	for _, name := range versionFiles {
		if b, err := os.ReadFile(filepath.Clean(filepath.Join(root, name))); err == nil {
			return string(b)
		}
	}
	return fileState(filepath.Join(root, "bin", "go"))
}

// selectionState describes what the go command picks its toolchain from: the
// go command itself, the environment, the go env file and the module files
// governing dir. It is "" for a go command that is not in a GOROOT, since a
// wrapper or version manager chooses by files this cannot know of.
func selectionState(dir string, env []string) string {
	path, err := exec.LookPath("go")
	if err != nil {
		return ""
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return ""
	}
	bin := filepath.Dir(path)
	root := filepath.Dir(bin)
	if filepath.Base(bin) != "bin" || !hasVersionFile(root) {
		return ""
	}
	work := envLookup(env, "GOWORK")
	return strings.Join([]string{
		fileState(path), versionOf(root),
		envLookup(env, "GOTOOLCHAIN"), envLookup(env, "GOROOT"), goEnvStamp(env),
		governingState(dir, goModFile), governingState(dir, goWorkFile), work, fileState(work),
	}, "\x00")
}

func hasVersionFile(root string) bool {
	for _, name := range versionFiles {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			return true
		}
	}
	return false
}

// governingState is the fileState of the nearest file of this name in dir or
// above it.
func governingState(dir, name string) string {
	for {
		if state := fileState(filepath.Join(dir, name)); state != "" {
			return state
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// fileState identifies the content of the file at path by what changes with
// it, or is "" if there is none.
func fileState(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s %d %d", path, info.ModTime().UnixNano(), info.Size())
}
