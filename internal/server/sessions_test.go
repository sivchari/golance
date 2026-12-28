package server

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func TestModuleKey_MostSpecificModuleOrWork(t *testing.T) {
	root := writeModule(t, map[string]string{
		"m/go.mod":                      "module example.com/m\n\ngo 1.26\n",
		"m/nested/go.mod":               "module example.com/m/nested\n\ngo 1.26\n",
		"m/vendor/example.com/d/go.mod": "module example.com/d\n\ngo 1.26\n",
		"w/go.work":                     "go 1.26\n\nuse ./used\n",
		"w/used/go.mod":                 "module example.com/used\n\ngo 1.26\n",
		"w/unused/go.mod":               "module example.com/unused\n\ngo 1.26\n",
		"none/a.go":                     "package none\n",
	})
	dir := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }

	tests := []struct {
		name, dir, gowork string
		want              sessionKey
		wantOK            bool
	}{
		{"module root", "m", "", sessionKey{root: dir("m")}, true},
		{"package of a module", "m/sub/pkg", "", sessionKey{root: dir("m")}, true},
		{"nested module", "m/nested/pkg", "", sessionKey{root: dir("m/nested")}, true},
		{"vendored", "m/vendor/example.com/d", "", sessionKey{root: dir("m")}, true},
		{"used by go.work", "w/used", "", sessionKey{root: dir("w")}, true},
		{"not used by go.work", "w/unused", "", sessionKey{root: dir("w/unused"), ignoreWork: true}, true},
		{"go.work off", "w/used", goWorkOff, sessionKey{root: dir("w/used")}, true},
		{"no module", "none", "", sessionKey{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := moduleKey(dir(tt.dir), tt.gowork)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("moduleKey(%s, %q) = %+v, %t, want %+v, %t", tt.dir, tt.gowork, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func watchedChange(path string, kind protocol.FileChangeType) string {
	return fmt.Sprintf(`{"changes":[{"uri":%q,"type":%d}]}`, uri.File(path), kind)
}

// startNestedIdle is startNested with sessions released after idle, and
// without the nested module's file opened yet.
func startNestedIdle(t *testing.T, idle time.Duration) (c *sessionClient, root string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root = writeModule(t, nestedModules)
	for _, m := range []string{".", "test"} {
		prebuildIndex(t, filepath.Join(root, m))
	}
	c = newSessionClient(t)
	c.s.opts.SessionIdleTimeout = idle
	c.startFolders(root)
	main := filepath.Join(root, "main.go")
	c.open(main)
	c.awaitClean(main)
	return c, root
}

func TestSession_NestedModule_ClosedModuleIsReleasedAndReloaded(t *testing.T) {
	c, root := startNestedIdle(t, 100*time.Millisecond)
	use := filepath.Join(root, "test", "use.go")
	goroutines := runtime.NumGoroutine()

	c.open(use)
	c.awaitClean(use)
	sessions := c.s.sessions()
	if len(sessions) != 2 {
		t.Fatalf("sessions after opening the nested module = %d, want 2", len(sessions))
	}
	nested := sessions[1]

	c.closeFile(use)
	awaitLoaded(t, "the nested module to be released", func() bool { return len(c.s.sessions()) == 1 })
	c.s.set.releasing.Wait()
	if nested.idx.Load() != nil {
		t.Error("released session still holds its index")
	}
	awaitLoaded(t, "the released session's goroutines to end", func() bool {
		return runtime.NumGoroutine() <= goroutines
	})

	c.open(use)
	c.change(use, 2, nestedModules["test/use.go"]+"\nvar _ int = framework.New().Hello()\n")
	c.awaitDiagnostic(use, "string")
}

func TestSession_NestedModule_StopClosesEverySession(t *testing.T) {
	c, root := startNestedIdle(t, -1)
	use := filepath.Join(root, "test", "use.go")
	c.open(use)
	c.awaitClean(use)
	sessions := c.s.sessions()
	if len(sessions) != 2 {
		t.Fatalf("sessions after opening the nested module = %d, want 2", len(sessions))
	}

	c.s.Stop()

	if got := len(c.s.sessions()); got != 1 {
		t.Errorf("sessions after Stop = %d, want 1", got)
	}
	if sessions[1].idx.Load() != nil {
		t.Error("Stop left the nested module's index open")
	}
}

// A root file changed outside the editor reaches the nested module that
// imports it, with no file of the root module open.
func TestSession_NestedModule_DiskChangeReachesDependentModule(t *testing.T) {
	c, root, use := startNested(t)
	lib := filepath.Join(root, "lib", "lib.go")
	changed := "package lib\n\ntype Greeter interface {\n\tHello() int\n}\n\nfunc Greet(g Greeter) int { return g.Hello() }\n"
	if err := os.WriteFile(lib, []byte(changed), 0o600); err != nil {
		t.Fatalf("write %s: %v", lib, err)
	}
	c.notify(protocol.MethodWorkspaceDidChangeWatchedFiles, watchedChange(lib, protocol.FileChangeTypeChanged))

	c.awaitDiagnostic(use, "lib.Greeter")
}

// A go.work added at the root moves the nested module's open files to the
// session loading the go.work, whose index then answers for both modules.
func TestSession_NestedModule_AddingGoWorkMovesFiles(t *testing.T) {
	c, root := startNestedIdle(t, 100*time.Millisecond)
	use := filepath.Join(root, "test", "use.go")
	c.open(use)
	c.awaitClean(use)

	work := filepath.Join(root, "go.work")
	if err := os.WriteFile(work, []byte("go 1.26\n\nuse (\n\t.\n\t./test\n)\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", work, err)
	}
	c.notify(protocol.MethodWorkspaceDidChangeWatchedFiles, watchedChange(work, protocol.FileChangeTypeCreated))

	awaitLoaded(t, "the nested module's session to be released", func() bool { return len(c.s.sessions()) == 1 })
	c.change(use, 2, nestedModules["test/use.go"]+"\nvar _ int = framework.New().Hello()\n")
	c.awaitDiagnostic(use, "string")
	lib := filepath.Join(root, "lib", "lib.go")
	onGreet := positionParams(t, lib, "func ", "Greet")
	awaitLoaded(t, "references in both modules", func() bool {
		return slices.Equal(c.references(root, onGreet), []string{"main.go", "test/framework/framework.go", "test/use.go"})
	})
}

// The opened root's index build never waits for another module's.
func TestAcquireIndexSlot_PrimaryNeverWaits(t *testing.T) {
	primary := &Server{connection: &connection{}}
	primary.set = newSessionSet(primary)
	first, second := &Server{connection: primary.connection}, &Server{connection: primary.connection}

	release, ok := first.acquireIndexSlot(t.Context())
	if !ok {
		t.Fatal("first module did not get the free slot")
	}
	defer release()
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := second.acquireIndexSlot(done); ok {
		t.Error("a second module got the taken slot")
	}
	if _, ok := primary.acquireIndexSlot(done); !ok {
		t.Error("the primary waited behind another module")
	}
}

// Each module's session shows the errors of its own closed files, the nested
// module's as well as the primary's.
func TestSession_NestedModule_ShowsClosedFiles(t *testing.T) {
	const wrong = "\n\nvar Wrong int = \"s\"\n"
	t.Setenv("HOME", t.TempDir())
	files := maps.Clone(nestedModules)
	files["closed/closed.go"] = "package closed" + wrong
	files["test/closed/closed.go"] = "package closed" + wrong
	root := writeModule(t, files)
	for _, m := range []string{".", "test"} {
		prebuildIndex(t, filepath.Join(root, m))
	}
	c := newSessionClient(t)
	c.startFolders(root)
	c.open(filepath.Join(root, "main.go"))
	c.awaitDiagnostic(filepath.Join(root, "closed", "closed.go"), "cannot use")

	c.open(filepath.Join(root, "test", "use.go"))

	c.awaitDiagnostic(filepath.Join(root, "test", "closed", "closed.go"), "cannot use")
	// Shutting down cancels the rechecks still under way, not their persisting.
	for _, s := range c.s.sessions() {
		awaitServerPersisting(t, s)
	}
}
