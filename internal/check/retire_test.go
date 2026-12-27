package check

import (
	"context"
	"go/types"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_Retire_LetsInFlightGetFinishUnpublished asserts that, unlike
// Stop, Retire leaves a check a request is waiting on to finish, and that
// what it commits reaches no OnResult.
func TestEngine_Retire_LetsInFlightGetFinishUnpublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		hook := func(imp Importer) Importer {
			return func(ctx context.Context) types.ImporterFrom {
				once.Do(func() {
					close(started)
					<-release
				})
				return imp(ctx)
			}
		}

		var published atomic.Int64
		e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{
			OnResult: func(*Result) { published.Add(1) },
		}, hook)
		path := filepath.Join(root, "basic", "basic.go")

		done := make(chan struct {
			cp  *CheckedPackage
			err error
		}, 1)
		go func() {
			cp, err := e.Get(context.Background(), path)
			done <- struct {
				cp  *CheckedPackage
				err error
			}{cp, err}
		}()

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("flight never reached the importer factory")
		}

		e.Retire()
		close(release)

		select {
		case res := <-done:
			if res.err != nil || res.cp == nil {
				t.Fatalf("Get after Retire = %v, %v, want the package", res.cp, res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Get never returned after Retire; the flight may have been wrongly canceled")
		}

		if got := published.Load(); got != 0 {
			t.Errorf("OnResult called %d times for a check that committed after Retire, want 0", got)
		}
	})
}
