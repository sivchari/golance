package check

import (
	"context"
	"fmt"
	"go/types"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_Invalidate_Debounces covers (d): Invalidate calls for a
// directory arriving while it is being checked collapse into that check.
func TestEngine_Invalidate_Debounces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gates gatedChecks
		release := gates.hold(1)
		var out published
		e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{OnResult: out.record}, gates.hook)
		defer release()
		dir := filepath.Join(root, "debounce")

		e.Invalidate(dir)
		synctest.Wait() // the check is held from here on
		for range 4 {
			e.Invalidate(dir)
		}
		synctest.Wait()
		release()
		synctest.Wait()

		if got := out.all(); len(got) != 1 {
			t.Errorf("published %q, want one result", summaries(got))
		}
		if got := gates.started(); got != 1 {
			t.Errorf("%d checks ran, want 1", got)
		}
	})
}

// gatingReader wraps a FileReader so its very first ReadFile call signals
// started and then blocks until release is closed. Later calls pass
// through untouched. Used to hold a recheck job "in flight" long enough to
// observe cancellation. Gating is CAS-based, not sync.Once: a concurrent
// second recheck's own call into ReadFile must pass through immediately
// rather than blocking behind the first call's still-running gate (unlike a
// channel receive, sync.Once.Do's internal mutex is not durably blocking
// under testing/synctest — see TestEngine_Get_EditMidFlightStartsFreshFlight
// in flight_test.go for the same tradeoff).
type gatingReader struct {
	overlay.FileReader
	gated   int32
	started chan struct{}
	release chan struct{}
}

func (g *gatingReader) ReadFile(path string) ([]byte, error) {
	if atomic.CompareAndSwapInt32(&g.gated, 0, 1) {
		close(g.started)
		<-g.release
	}
	return g.FileReader.ReadFile(path)
}

// flakyReader wraps a FileReader so its first n ReadFile calls (across every
// path) fail with a transient-looking error, and every call after that
// passes straight through — modeling a directory read racing an external
// file rewrite (git checkout, an editor's atomic save) that clears up on its
// own by the time a retry reads it again.
type flakyReader struct {
	overlay.FileReader
	remaining int32
}

func (f *flakyReader) ReadFile(path string) ([]byte, error) {
	if atomic.AddInt32(&f.remaining, -1) >= 0 {
		return nil, fmt.Errorf("flakyReader: transient read failure for %s", path)
	}
	return f.FileReader.ReadFile(path)
}

// TestEngine_FireRecheck_RetriesTransientReadFailure is a regression test
// for Finding H6: a debounce-triggered background recheck (fireRecheck) that
// hits a transient read failure used to discard runRecheck's result outright
// and never retry, leaving diagnostics frozen with nothing left to
// retrigger a check for the directory. Two failures are enough to fail both
// of canonicalPackageName's own attempts (the known-goFiles probe and its
// candidates fallback) within a single runRecheck call, forcing resolveFiles
// itself to fail — the same shape a real racing rewrite produces.
func TestEngine_FireRecheck_RetriesTransientReadFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := &flakyReader{FileReader: overlay.New(), remaining: 2}
		var mu sync.Mutex
		var count int

		e, root := newTestEngine(t, reader, Options{
			OnResult: func(*Result) {
				mu.Lock()
				count++
				mu.Unlock()
			},
		})
		dir := filepath.Join(root, "debounce")

		e.Invalidate(dir)
		time.Sleep(300 * time.Millisecond)

		mu.Lock()
		got := count
		mu.Unlock()
		if got != 1 {
			t.Fatalf("OnResult called %d times, want 1 (a transient read failure must be retried, not silently dropped)", got)
		}
	})
}

// TestEngine_Wait_BlocksUntilInFlightRecheckActuallyFinishes asserts that
// Wait still blocks for a background recheck that was reading content when
// Stop canceled it, until its goroutine returns.
func TestEngine_Wait_BlocksUntilInFlightRecheckActuallyFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gr := &gatingReader{
			FileReader: overlay.New(),
			started:    make(chan struct{}),
			release:    make(chan struct{}),
		}
		e, root := newTestEngine(t, gr, Options{})
		dir := filepath.Join(root, "debounce")

		e.Invalidate(dir)
		select {
		case <-gr.started:
		case <-time.After(2 * time.Second):
			t.Fatal("background recheck never started")
		}

		e.Stop()

		done := make(chan struct{})
		go func() {
			e.Wait()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Wait() returned before the in-flight recheck's gated read was ever released")
		default:
		}

		close(gr.release)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Wait() never returned after the in-flight recheck finished")
		}
	})
}

// TestEngine_StopAndRetire_CancelQueuedRecheck asserts that after either
// shutdown a running recheck publishes nothing, and that one still waiting its
// turn — a dependency recheck behind an edited unit's — never starts.
func TestEngine_StopAndRetire_CancelQueuedRecheck(t *testing.T) {
	for name, shutdown := range map[string]func(*Engine){"Stop": (*Engine).Stop, "Retire": (*Engine).Retire} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gates gatedChecks
				var out published
				e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{OnResult: out.record}, gates.hook)
				dependent := filepath.Join(root, "overlaypkg", "overlaypkg.go")
				if _, err := e.Get(context.Background(), dependent); err != nil {
					t.Fatalf("Get: %v", err)
				}
				warm := len(out.all())

				release := gates.hold(2)
				defer release()
				e.Invalidate(filepath.Join(root, "debounce"))
				e.InvalidateDependency([]string{filepath.Dir(dependent)})
				synctest.Wait()

				shutdown(e)
				release()
				synctest.Wait()

				if got := out.all()[warm:]; len(got) != 0 {
					t.Errorf("published %q after shutdown, want nothing", summaries(got))
				}
				if got := gates.started(); got != 2 {
					t.Errorf("%d checks started, want 2 (the warm-up and the held one; never the queued one)", got)
				}
			})
		})
	}
}

// TestEngine_Stop_SuppressesPublishFromAFlightPastItsLastCheck covers the
// half of Stop's contract cancellation alone cannot deliver: a
// request-driven flight observes e.ctx only at runRecheck's own
// checkpoints, so one already past its last check still reaches commit
// after Stop returns and would publish diagnostics computed against a
// graph the caller has discarded. Driven white-box, by committing a
// genuinely computed result after Stop, because the window between that
// last checkpoint and commit cannot be forced deterministically from
// outside the package.
func TestEngine_Stop_SuppressesPublishFromAFlightPastItsLastCheck(t *testing.T) {
	var mu sync.Mutex
	var count int

	e, root := newTestEngine(t, overlay.New(), Options{
		OnResult: func(*Result) {
			mu.Lock()
			count++
			mu.Unlock()
		},
	})
	dir := filepath.Join(root, "debounce")
	key := unitKey{dir: dir, variant: variantBase}

	cp, err := e.Get(context.Background(), filepath.Join(dir, "debounce.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	mu.Lock()
	count = 0 // ignore the warm-up Get's own publish
	mu.Unlock()

	e.Stop()
	e.commit(key, e.nextGen(key), cp)

	mu.Lock()
	got := count
	mu.Unlock()
	if got != 0 {
		t.Fatalf("OnResult called %d times for a result committed after Stop, want 0", got)
	}
}

// TestEngine_Invalidate_PanickingRecheckIsLoggedAndSurvived verifies that a
// panic in a background recheck reaches the log, with its stack, rather than
// taking the process down, and leaves the engine usable.
func TestEngine_Invalidate_PanickingRecheckIsLoggedAndSurvived(t *testing.T) {
	var broken atomic.Bool
	logged := make(chan string, 1)
	e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{
		Logf: func(format string, args ...any) { logged <- fmt.Sprintf(format, args...) },
	}, func(imp Importer) Importer {
		return func(ctx context.Context) types.ImporterFrom {
			if broken.Load() {
				panic("broken importer")
			}
			return imp(ctx)
		}
	})
	file := filepath.Join(root, "debounce", "debounce.go")
	if _, err := e.Get(context.Background(), file); err != nil {
		t.Fatalf("Get: %v", err)
	}

	broken.Store(true)
	e.Invalidate(filepath.Dir(file))

	select {
	case msg := <-logged:
		for _, want := range []string{"broken importer", filepath.Dir(file), "runRecheck"} {
			if !strings.Contains(msg, want) {
				t.Errorf("log = %q, want it to contain %q", msg, want)
			}
		}
	case <-time.After(time.Minute):
		t.Fatal("the panic was not logged")
	}

	broken.Store(false)
	e.Wait()
	if _, err := e.Get(context.Background(), file); err != nil {
		t.Fatalf("Get after the panic: %v", err)
	}
}
