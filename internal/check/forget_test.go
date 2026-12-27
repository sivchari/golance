package check

import (
	"context"
	"go/types"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_ForgetAll_ChecksAgain asserts that ForgetAll leaves nothing to
// serve from the cache, including the result of a check still running: it
// was started against what ForgetAll says has changed.
func TestEngine_ForgetAll_ChecksAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks int64
		release := make(chan struct{})
		var gate sync.Once
		hook := func(imp Importer) Importer {
			return func(ctx context.Context) types.ImporterFrom {
				atomic.AddInt64(&checks, 1)
				gate.Do(func() { <-release })
				return imp(ctx)
			}
		}
		e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{}, hook)
		path := filepath.Join(root, "basic", "basic.go")
		get := func() {
			if _, err := e.Get(context.Background(), path); err != nil {
				t.Errorf("Get: %v", err)
			}
		}

		var wg sync.WaitGroup
		wg.Go(get)
		synctest.Wait()
		e.ForgetAll()
		close(release)
		wg.Wait()

		get()
		if got := atomic.LoadInt64(&checks); got != 2 {
			t.Errorf("checks = %d after ForgetAll during one, want 2", got)
		}
		get()
		if got := atomic.LoadInt64(&checks); got != 2 {
			t.Errorf("checks = %d after an unchanged Get, want 2", got)
		}
		e.ForgetAll()
		get()
		if got := atomic.LoadInt64(&checks); got != 3 {
			t.Errorf("checks = %d after ForgetAll, want 3", got)
		}
	})
}
