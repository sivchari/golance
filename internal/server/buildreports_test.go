package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// fakeBuild replaces the indexer by one that reports what a build of root
// found, then waits for release before it installs that build's database, or
// fails if succeed is false.
func fakeBuild(t *testing.T, root string, succeed bool) (release func()) {
	t.Helper()
	_, snap, _ := newPublishingServer(t, root)
	prebuilt := filepath.Join(t.TempDir(), "index.db")
	db, err := store.Open(prebuilt)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	var mu sync.Mutex
	var lines strings.Builder
	opts := &index.Options{RelativePaths: RelativeIndexPaths(root), Recorded: func(report []byte) {
		mu.Lock()
		defer mu.Unlock()
		lines.WriteString(reportLinePrefix + string(report) + "\n")
	}}
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, opts)); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	dir := t.TempDir()
	reported := writeModuleFile(t, dir, "reports", lines.String())
	gate := filepath.Join(dir, "release")
	script := `cat "$0"; while [ ! -f "$1" ]; do sleep 0.05; done; exit 1`
	if succeed {
		script = `cat "$0"; while [ ! -f "$1" ]; do sleep 0.05; done; cp "$2" "$` + EnvDB + `"`
	}
	release = sync.OnceFunc(func() {
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Errorf("release the indexer: %v", err)
		}
	})
	t.Cleanup(release)
	original := indexerCommand
	t.Cleanup(func() { indexerCommand = original })
	indexerCommand = func(ctx context.Context, _ string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", script, reported, gate, prebuilt) //nolint:gosec // fixed scripts; the arguments are test temp paths
	}
	return release
}

// A build of the index publishes what it finds as it goes, and takes it back
// if no index comes of it.
func TestBuildReports_Published(t *testing.T) {
	for _, succeed := range []bool{true, false} {
		name := "the build succeeds"
		if !succeed {
			name = "the build fails"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root := writeModule(t, map[string]string{
				goModName:    "module example.com/ws\n\ngo 1.26\n",
				"lib/lib.go": wsLibBroken,
				"use/use.go": wsUse,
			})
			release := fakeBuild(t, root, succeed)
			s, _, out := newPublishingServer(t, root)
			w := &indexedWorkspace{s: s, out: out, root: root, paths: map[string]string{"use/use.go": filepath.Join(root, "use", "use.go")}}

			done := make(chan struct{})
			go func() {
				defer close(done)
				s.buildIndex(context.Background(), root)
			}()
			w.waitShown(t, "use/use.go", "undefined: lib.New")
			release()
			<-done
			s.bg.Wait()

			messages, _ := w.last(t, "use/use.go")
			_, publications := w.raw(t, "use/use.go")
			switch {
			case succeed && (publications != 1 || !containsMessage(messages, "undefined: lib.New")):
				t.Errorf("use/use.go was published %d times, last with %q, want once with its error", publications, messages)
			case !succeed && len(messages) != 0:
				t.Errorf("use/use.go = %q without an index, want it withdrawn", messages)
			}
		})
	}
}
