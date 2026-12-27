package modcmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rootMod = `module example.com/m

go 1.26

replace (
	example.com/dep => ./dep
	example.com/spare => ./spare
)

require example.com/spare v0.0.0
`

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return root
}

func module(t *testing.T) string {
	t.Helper()
	return writeFiles(t, map[string]string{
		"go.mod":       rootMod,
		"main.go":      "package main\n\nfunc main() {}\n",
		"dep/go.mod":   "module example.com/dep\n\ngo 1.26\n",
		"dep/dep.go":   "package dep\n",
		"spare/go.mod": "module example.com/spare\n\ngo 1.26\n",
		"spare/s.go":   "package spare\n",
	})
}

// An unsaved import is seen by tidy, and neither go.mod is written.
func TestRunner_Modify_TidyUsesUnsavedFiles(t *testing.T) {
	root := module(t)
	r, err := New(root, WithUnsaved(map[string][]byte{
		filepath.Join(root, "main.go"): []byte("package main\n\nimport _ \"example.com/dep\"\n\nfunc main() {}\n"),
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got, err := r.Modify(t.Context(), Command{Sub: []string{"mod", "tidy"}})
	if err != nil {
		t.Fatalf("Modify: %v", err)
	}
	if !strings.Contains(string(got.Mod), "require example.com/dep v0.0.0-") {
		t.Errorf("tidied go.mod lacks the imported module:\n%s", got.Mod)
	}
	if strings.Contains(string(got.Mod), "require example.com/spare") {
		t.Errorf("tidied go.mod keeps the unused module:\n%s", got.Mod)
	}
	saved, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	if string(saved) != rootMod {
		t.Errorf("go.mod on disk changed:\n%s", saved)
	}
}

func TestRunner_Why_OneBlockPerModule(t *testing.T) {
	r, err := New(module(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, err := r.Why(t.Context(), []string{"example.com/spare"})
	if err != nil {
		t.Fatalf("Why: %v", err)
	}
	if !strings.Contains(out, "# example.com/spare\n(main module does not need") {
		t.Errorf("Why = %q", out)
	}
}

func TestRunner_Modify_Canceled(t *testing.T) {
	r, err := New(module(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Modify(ctx, Command{Sub: []string{"mod", "tidy"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("Modify = %v, want context.Canceled", err)
	}
}

func TestNew_NoModule(t *testing.T) {
	if _, err := New(t.TempDir()); !errors.Is(err, ErrNoModule) {
		t.Errorf("New = %v, want ErrNoModule", err)
	}
}

func TestEnviron_NetworkAndModuleFlags(t *testing.T) {
	tests := []struct {
		name    string
		network bool
		want    []string
	}{
		{"offline", false, []string{"GOFLAGS=-tags=e2e", "GOWORK=off", "GOPROXY=off", "GONOPROXY=none", "GOVCS=*:off"}},
		{"network", true, []string{"GOFLAGS=-tags=e2e", "GOWORK=off", "GOPROXY=https://proxy.example.com"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := environ(map[string]string{
				"GOFLAGS": "-mod=vendor -tags=e2e -modfile=x.mod",
				"GOPROXY": "https://proxy.example.com",
			}, tt.network)
			for _, kv := range tt.want {
				name, value, _ := strings.Cut(kv, "=")
				if got := lookup(env, name); got != value {
					t.Errorf("%s = %q, want %q", name, got, value)
				}
			}
		})
	}
}

// The session's build flags go to the commands that take them, which go mod
// does not.
func TestRunner_BuildFlags_PassedToGetAndListOnly(t *testing.T) {
	r, err := New(module(t), WithBuildFlags([]string{"-nosuchflag"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := r.ModuleOf(t.Context(), "fmt"); err == nil || !strings.Contains(err.Error(), "nosuchflag") {
		t.Errorf("ModuleOf = %v, want go list to get the flag", err)
	}
	if _, err := r.Modify(t.Context(), Command{Sub: []string{"get"}, Args: []string{"--", "fmt"}}); err == nil || !strings.Contains(err.Error(), "nosuchflag") {
		t.Errorf("Modify(get) = %v, want go get to get the flag", err)
	}
	if _, err := r.Modify(t.Context(), Command{Sub: []string{"mod", "tidy"}}); err != nil {
		t.Errorf("Modify(mod tidy) = %v, want the flag left out", err)
	}
}
