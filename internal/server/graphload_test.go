package server

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

// stallingCommands is a go and a git command on PATH that run the real ones,
// except for the subcommand named to stall, which never ends.
type stallingCommands struct{ dir string }

// newStallableSession returns a server whose background work ends as that of a
// module's session does, by s.cancel, and the commands it runs.
func newStallableSession(t *testing.T) (*Server, stallingCommands) {
	t.Helper()
	c := stallingCommands{dir: t.TempDir()}
	for _, name := range []string{"go", "git"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("LookPath: %v", err)
		}
		script := fmt.Sprintf("#!/bin/sh\nif [ -e %q/%s-\"$1\" ]; then\n\techo $$ >> %q/stalled\n\texec tail -f /dev/null\nfi\nexec %q \"$@\"\n", c.dir, name, c.dir, path)
		if err := os.WriteFile(filepath.Join(c.dir, name), []byte(script), 0o700); err != nil { //nolint:gosec // a command has to be executable
			t.Fatalf("WriteFile: %v", err)
		}
	}
	out, err := exec.CommandContext(t.Context(), "go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatalf("go env: %v", err)
	}
	caches := strings.Split(strings.TrimSpace(string(out)), "\n")
	t.Setenv("GOCACHE", caches[0])
	t.Setenv("GOMODCACHE", caches[1])
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("PATH", c.dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.ctx, s.cancel = context.WithCancel(context.Background())
	stopWorkspaceEngineOnCleanup(t, s)
	t.Cleanup(func() {
		s.cancel()
		if t.Failed() {
			c.kill() // or Wait below would not return
		}
		s.bg.Wait()
	})
	return s, c
}

// stall has command, as in "go-list", never end from now on.
func (c stallingCommands) stall(t *testing.T, command string) {
	t.Helper()
	writeTempFile(t, c.dir, command, "")
}

// resume has command run again. What has stalled stays so.
func (c stallingCommands) resume(t *testing.T, command string) {
	t.Helper()
	if err := os.Remove(filepath.Join(c.dir, command)); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

// stalled reports whether a command has stalled.
func (c stallingCommands) stalled() bool {
	b, err := os.ReadFile(filepath.Join(c.dir, "stalled"))
	return err == nil && len(b) > 0
}

func (c stallingCommands) kill() {
	b, err := os.ReadFile(filepath.Join(c.dir, "stalled"))
	if err != nil {
		return
	}
	for _, line := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(line); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	}
}

func stalledModule(t *testing.T) string {
	t.Helper()
	return writeModule(t, map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.26\n",
		"go.work": "go 1.26\n\nuse .\n",
		"a/a.go":  "package a\n",
	})
}

// goModChanged has go.mod say something new, which loads the same, and reports
// it.
func goModChanged(t *testing.T, s *Server, root string) {
	t.Helper()
	mod, err := os.ReadFile(filepath.Clean(filepath.Join(root, "go.mod")))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	writeTempFile(t, root, "go.mod", string(mod)+"// edited\n")
	reportGoMod(s, root)
}

func reportGoMod(s *Server, root string) {
	s.watchedFilesChanged([]protocol.FileEvent{{URI: uri.File(filepath.Join(root, "go.mod")), Type: protocol.FileChangeTypeChanged}})
}

// A command that never ends holds the workspace back only until the settings
// or the module files change.
func TestServer_StalledInitialLoad_BeginsAgain(t *testing.T) {
	otherSettings := func(_ *testing.T, s *Server, _ string) {
		s.applyClientSettings(1, parseSettings(protocol.LSPAny(`{"buildFlags":["-tags=e2e"]}`)).settings)
	}
	tests := []struct {
		name, command string
		change        func(t *testing.T, s *Server, root string)
	}{
		{"go list, then other settings", "go-list", otherSettings},
		{"go env, then other settings", "go-env", otherSettings},
		{"go work, then other settings", "go-work", otherSettings},
		{"git, then other settings", "git-rev-parse", otherSettings},
		{"go list, then a go.mod change", "go-list", goModChanged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, commands := newStallableSession(t)
			root := stalledModule(t)
			commands.stall(t, tt.command)
			s.spawn(func(context.Context) { s.loadInitialWorkspace(root) })
			waitFor(t, "the command to stall", commands.stalled)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			commands.resume(t, tt.command)
			tt.change(t, s, root)

			if ws := s.waitWorkspace(ctx); ws == nil {
				t.Fatalf("no workspace: %v", ctx.Err())
			}
		})
	}
}

// A newer change to the module files ends a reload that has stalled.
func TestServer_StalledReload_BeginsAgain(t *testing.T) {
	s, commands := newStallableSession(t)
	root := stalledModule(t)
	if !s.loadInitialWorkspace(root) {
		t.Fatal("initial load failed")
	}
	commands.stall(t, "go-list")
	goModChanged(t, s, root)
	waitFor(t, "the reload to stall", commands.stalled)

	commands.resume(t, "go-list")
	if err := os.Mkdir(filepath.Join(root, "b"), 0o750); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	writeTempFile(t, filepath.Join(root, "b"), "b.go", "package b\n")
	goModChanged(t, s, root)

	eventually(t, "the added package", func() bool {
		_, ok := s.workspace().snap.Package("example.com/m/b")
		return ok
	})
}

// So is the listing of a directory the workspace has no package for.
func TestServer_StalledListing_BeginsAgain(t *testing.T) {
	s, commands := newStallableSession(t)
	root := stalledModule(t)
	if !s.loadInitialWorkspace(root) {
		t.Fatal("initial load failed")
	}
	commands.stall(t, "go-list")
	openContent(t, s, filepath.Join(root, "b", "b.go"), "package b\n")
	waitFor(t, "the listing to stall", commands.stalled)

	commands.resume(t, "go-list")
	goModChanged(t, s, root)

	eventually(t, "the package of the unsaved file", func() bool {
		_, ok := s.workspace().snap.Package("example.com/m/b")
		return ok
	})
}

// What is getting somewhere is not thrown away: neither a report of module
// files that say what they said, nor another reload, stops it.
func TestServer_LoadUnderWay_GoesOn(t *testing.T) {
	s, _ := newStallableSession(t)
	root := stalledModule(t)
	if !s.loadInitialWorkspace(root) {
		t.Fatal("initial load failed")
	}
	goModChanged(t, s, root)
	underWay := s.loads.under(s.context())

	reportGoMod(s, root)
	if underWay.Err() != nil {
		t.Error("a report of go.mod as it was stopped the load")
	}
	if _, ok := s.reloadGraph(graph.Options{Dir: root}, []string{allPackagesPattern}); !ok {
		t.Fatal("reload failed")
	}
	if underWay.Err() != nil {
		t.Error("another reload stopped the load")
	}
}

// A module's session ends although a load of it has stalled, and ending it is
// no failure of the load.
func TestServer_StalledLoad_EndsWithItsSession(t *testing.T) {
	tests := []struct {
		name  string
		start func(t *testing.T, s *Server, commands stallingCommands, root string)
	}{
		{"initial load", func(t *testing.T, s *Server, commands stallingCommands, root string) {
			commands.stall(t, "go-list")
			s.spawn(func(context.Context) { s.loadInitialWorkspace(root) })
		}},
		{"reload", func(t *testing.T, s *Server, commands stallingCommands, root string) {
			if !s.loadInitialWorkspace(root) {
				t.Fatal("initial load failed")
			}
			commands.stall(t, "go-list")
			goModChanged(t, s, root)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, commands := newStallableSession(t)
			var logged strings.Builder
			s.logger = log.New(&logged, "", 0)
			tt.start(t, s, commands, stalledModule(t))
			waitFor(t, "the command to stall", commands.stalled)

			s.cancel()

			ended := make(chan struct{})
			go func() {
				s.bg.Wait()
				close(ended)
			}()
			select {
			case <-ended:
			case <-time.After(30 * time.Second):
				t.Fatal("the load did not end with its session")
			}
			if got := logged.String(); strings.Contains(got, "import graph") {
				t.Errorf("logged %q, want nothing of the load", got)
			}
		})
	}
}
