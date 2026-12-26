package check

import (
	"context"
	"errors"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// gate holds whatever waits at it between hold and release, or until the
// waiter's context ends.
type gate struct {
	mu     sync.Mutex
	closed chan struct{} // nil while open
	// blocked holds the context of each waiter held.
	blocked map[*int]context.Context
}

func (g *gate) hold() (release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = make(chan struct{})
	closed := g.closed
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.closed = nil
		close(closed)
	})
}

func (g *gate) wait(ctx context.Context) {
	g.mu.Lock()
	closed := g.closed
	if closed == nil {
		g.mu.Unlock()
		return
	}
	id := new(int)
	if g.blocked == nil {
		g.blocked = make(map[*int]context.Context)
	}
	g.blocked[id] = ctx
	g.mu.Unlock()
	select {
	case <-closed:
	case <-ctx.Done():
	}
	g.mu.Lock()
	delete(g.blocked, id)
	g.mu.Unlock()
}

// live returns how many waiters are held whose context has not ended.
func (g *gate) live() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, ctx := range g.blocked {
		if ctx.Err() == nil {
			n++
		}
	}
	return n
}

// heldImporter waits at a gate where only the check of a whole unit comes: it
// prefetches its imports, a file check does not.
type heldImporter struct {
	types.ImporterFrom
	gate *gate
}

func (h heldImporter) Prefetch(ctx context.Context, _ []string) { h.gate.wait(ctx) }

// holdUnitChecks makes e's checks of whole units wait until release.
func holdUnitChecks(e *Engine) (release func()) {
	g := &gate{}
	newImporter := e.newImporter
	e.newImporter = func(ctx context.Context) types.ImporterFrom {
		return heldImporter{ImporterFrom: newImporter(ctx), gate: g}
	}
	return g.hold()
}

// bodyEdit is earlyA with only the inside of its function changed.
const bodyEdit = "package p\n\nfunc A() int { y := 2; return y }\n"

type getter struct {
	name string
	get  func(*Engine, context.Context, string) (*CheckedPackage, error)
}

var (
	byFile   = getter{"GetFile", (*Engine).GetFile}
	byRanked = getter{"GetRanked", (*Engine).GetRanked}
)

// traceOf turns e's debug log on and returns what it has said.
func traceOf(e *Engine) func() string {
	var mu sync.Mutex
	var lines []string
	e.SetTrace(func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(lines, "\n")
	}
}

// TestEngine_GetFile_AnswersWhileTheUnitCheckIsHeld asserts that a request
// about an edited file is answered from a check of that file, without waiting
// for the check of its unit.
func TestEngine_GetFile_AnswersWhileTheUnitCheckIsHeld(t *testing.T) {
	for _, g := range []getter{byFile, byRanked} {
		t.Run(g.name, func(t *testing.T) {
			e, ov, out, root := newEarlyEngine(t, Options{Limits: &Limits{EarlyBytes: 1}})
			said := traceOf(e)
			release := holdUnitChecks(e)
			defer release()
			path := filepath.Join(root, earlyAName)

			openText(ov, path, bodyEdit)
			e.Invalidate(root)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cp, err := g.get(e, ctx, path)
			if err != nil {
				t.Fatalf("%s: %v", g.name, err)
			}
			if !cp.FileOnly() {
				t.Error("FileOnly() = false, want a check of the file alone")
			}
			if text, _ := cp.FileText(path); string(text) != bodyEdit {
				t.Errorf("FileText = %q, want the edited text", text)
			}
			if !definesLocal(cp, "y") {
				t.Error("Info() has no definition of the new local y")
			}

			release()
			e.Wait()
			out.take()
			cp, err = g.get(e, context.Background(), path)
			if err != nil {
				t.Fatalf("%s after release: %v", g.name, err)
			}
			if cp.FileOnly() {
				t.Error("FileOnly() = true after the unit's check completed")
			}
			kind := "file"
			if g.name == byRanked.name {
				kind = "ranked"
			}
			log := said()
			for _, outcome := range []string{"file check", "whole check at hand"} {
				if want := "check: " + kind + " request: " + outcome + " (1 so far): " + path; !strings.Contains(log, want) {
					t.Errorf("debug log:\n%s\nwant %q", log, want)
				}
			}
		})
	}
}

func definesLocal(cp *CheckedPackage, name string) bool {
	for id, obj := range cp.Info().Defs {
		if id.Name == name && obj != nil {
			return true
		}
	}
	return false
}

// TestEngine_GetFile_WaitsForTheUnitWhenAFileCheckCannotAnswer asserts the
// cases that need the check of the whole unit.
func TestEngine_GetFile_WaitsForTheUnitWhenAFileCheckCannotAnswer(t *testing.T) {
	tests := []struct {
		name  string
		opts  Options
		by    getter
		texts map[string]string
		// why is what the debug log says about the first request.
		why string
	}{
		{name: "unit too small", by: byFile, texts: map[string]string{earlyAName: bodyEdit}, why: "file request: whole check, unit too small"},
		{
			name:  "declaration changed",
			opts:  Options{Limits: &Limits{EarlyBytes: 1}},
			by:    byRanked,
			texts: map[string]string{earlyAName: "package p\n\nfunc A() int { return 1 }\n\nfunc C() {}\n"},
			why:   "ranked request: whole check, declarations changed",
		},
		{
			name:  "signature changed",
			opts:  Options{Limits: &Limits{EarlyBytes: 1}},
			by:    byRanked,
			texts: map[string]string{earlyAName: "package p\n\nfunc A() string { return \"\" }\n"},
			why:   "ranked request: whole check, declarations changed",
		},
		{
			name: "another file changed too",
			opts: Options{Limits: &Limits{EarlyBytes: 1}},
			by:   byRanked,
			texts: map[string]string{
				earlyAName: bodyEdit,
				earlyBName: "package p\n\nfunc B() int { return A() }\n",
			},
			why: "ranked request: whole check, other files changed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ov, _, root := newEarlyEngine(t, tt.opts)
			said := traceOf(e)
			release := holdUnitChecks(e)
			defer release()
			for name, text := range tt.texts {
				openText(ov, filepath.Join(root, name), text)
			}
			e.Invalidate(root)

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			path := filepath.Join(root, earlyAName)
			if _, err := tt.by.get(e, ctx, path); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s while the unit's check is held: err = %v, want the deadline", tt.by.name, err)
			}
			if log, want := said(), "check: "+tt.why+" (1 so far): "+path; !strings.Contains(log, want) {
				t.Errorf("debug log:\n%s\nwant %q", log, want)
			}

			release()
			cp, err := tt.by.get(e, context.Background(), path)
			if err != nil || cp.FileOnly() {
				t.Fatalf("%s after release: FileOnly or err = %v", tt.by.name, err)
			}
		})
	}
}

// TestEngine_Invalidate_CancelsOutdatedChecks types a series of keystrokes,
// each with the requests of an editor that cancels them at the next one, while
// no check can proceed, and asserts that only the checks of the last content
// run.
func TestEngine_Invalidate_CancelsOutdatedChecks(t *testing.T) {
	e, ov, _, root := newEarlyEngine(t, Options{Limits: &Limits{EarlyBytes: 1}})
	g := &gate{}
	newImporter := e.newImporter
	e.newImporter = func(ctx context.Context) types.ImporterFrom {
		g.wait(ctx)
		return newImporter(ctx)
	}
	release := g.hold()
	defer release()
	units, files := e.Checks()
	path, other := filepath.Join(root, earlyAName), filepath.Join(root, earlyBName)

	var requests sync.WaitGroup
	cancel := context.CancelFunc(func() {})
	const keystrokes = 8
	for i := range keystrokes {
		cancel()
		requests.Wait()
		// Never the content first checked, which needs no check.
		openText(ov, path, fmt.Sprintf("package p\n\nfunc A() int { return %d }\n", 100+i))
		e.Invalidate(root)
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		t.Cleanup(cancel)
		last := i == keystrokes-1
		for _, request := range []func() (*CheckedPackage, error){
			func() (*CheckedPackage, error) { return e.GetFile(ctx, path) },
			func() (*CheckedPackage, error) { return e.Get(ctx, other) },
		} {
			requests.Go(func() {
				if _, err := request(); last && err != nil {
					t.Errorf("request after the last keystroke: %v", err)
				}
			})
		}
		// Both checks of this content are under way when the next one is
		// typed: one of the file and one of the unit, none of older content.
		waitHeld(t, e, g, root, 2)
	}
	release()
	requests.Wait()
	e.Wait()

	gotUnits, gotFiles := e.Checks()
	if gotUnits-units != 1 || gotFiles-files != 1 {
		t.Errorf("%d keystrokes ran %d unit checks and %d file checks to completion, want 1 of each", keystrokes, gotUnits-units, gotFiles-files)
	}
}

// waitHeld waits until the engine has seen the content of root now open, and n
// checks of it that nothing has canceled are held at g.
func waitHeld(t *testing.T, e *Engine, g *gate, root string, n int) {
	t.Helper()
	pkgPath, dir, goFiles, ok := e.snap.PackageForFile(filepath.Join(root, earlyAName))
	if !ok {
		t.Fatal("PackageForFile: not found")
	}
	key := unitKeyFor(pkgPath, dir)
	src, err := e.readUnit(pkgInfo{pkgPath: pkgPath, goFiles: goFiles}, dir)
	if err != nil {
		t.Fatalf("readUnit: %v", err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		e.mu.Lock()
		current := e.jobStateLocked(key).seen == src.hash &&
			e.flights[key] != nil && e.flights[key].hash == src.hash &&
			e.fileFlights[key] != nil && e.fileFlights[key].hash == src.hash
		e.mu.Unlock()
		if current && g.live() == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("held checks = %d (last content seen and checking: %v), want %d", g.live(), current, n)
		}
	}
}

// wideCircle is circle with a second file in m/a, so that a check of one file
// of it is worth running.
type wideCircle struct {
	circle
	more string
}

func (c wideCircle) PackageForFile(path string) (pkgPath, dir string, goFiles []string, ok bool) {
	pkgPath, dir, goFiles, ok = c.circle.PackageForFile(path)
	if pkgPath == "m/a" {
		goFiles = append(goFiles, c.more)
	}
	return pkgPath, dir, goFiles, ok
}

func (c wideCircle) PackageDir(pkgPath string) (dir string, goFiles []string, ok bool) {
	dir, goFiles, ok = c.circle.PackageDir(pkgPath)
	if pkgPath == "m/a" {
		goFiles = append(goFiles, c.more)
	}
	return dir, goFiles, ok
}

// TestEngine_GetFile_ImportCycle asserts that a file check of a package in an
// import cycle answers: the checks it waits for must not wait for each other.
func TestEngine_GetFile_ImportCycle(t *testing.T) {
	src := wideCircle{circle: writeCircle(t)}
	file := src.circle["m/a"]
	src.more = filepath.Join(filepath.Dir(file), "more.go")
	if err := os.WriteFile(src.more, []byte("package a\n\nfunc More() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var e *Engine
	e = New(src, diskReader{}, func(ctx context.Context) types.ImporterFrom {
		return importFunc(func(path string) (*types.Package, error) {
			cp, err := e.GetPackage(ctx, path)
			if err != nil {
				return nil, err
			}
			return cp.Package(), nil
		})
	}, Options{Limits: &Limits{EarlyBytes: 1}})
	t.Cleanup(func() {
		e.Stop()
		e.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cp, err := e.GetFile(ctx, file)
	if err != nil {
		t.Fatalf("GetFile: %v", err)
	}
	if _, ok := cp.FileText(file); !ok {
		t.Errorf("the answer lacks %s", file)
	}
}

// TestEngine_GetFile_ClauselessSibling asserts that a check of one file
// reports the syntax errors of a file without a package clause, as the check
// of the unit does.
func TestEngine_GetFile_ClauselessSibling(t *testing.T) {
	e, ov, _, root := newEarlyEngine(t, Options{Limits: &Limits{EarlyBytes: 1}})
	release := holdUnitChecks(e)
	defer release()
	broken := filepath.Join(root, earlyBName)
	openText(ov, broken, "pack p\n")
	e.Invalidate(root)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cp, err := e.GetFile(ctx, filepath.Join(root, earlyAName))
	if err != nil {
		t.Fatalf("GetFile: %v", err)
	}
	if !cp.FileOnly() {
		t.Fatal("FileOnly() = false, want a check of the file alone")
	}
	reported := slices.ContainsFunc(Diagnostics(cp, ov), func(d Diag) bool {
		return d.File == broken && d.Source == SourceSyntax
	})
	if !reported {
		t.Errorf("diagnostics = %+v, want the syntax error of %s", Diagnostics(cp, ov), broken)
	}
}
