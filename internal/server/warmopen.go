package server

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/sivchari/golance/internal/rpc"
)

// lockedOpenLimit is how long coming by an existing index may take before
// queries stop waiting for it. It takes milliseconds unless another session
// holds the database, which store.Open outwaits for seconds before the index
// is cloned instead, or a large index is cloned from a sibling checkout.
const lockedOpenLimit = time.Second

// warmOpenGate makes queries wait for something under way that they cannot
// answer without: the opening of an existing index, without which a check
// resolves uncached imports as during a cold build and publishes wrong
// diagnostics until the recheck installWarmIndex runs, or the building of one.
type warmOpenGate struct {
	pending atomic.Pointer[chan struct{}]
}

// begin announces something under way; while something already is, its
// waiters go on waiting.
func (g *warmOpenGate) begin() {
	ch := make(chan struct{})
	g.pending.CompareAndSwap(nil, &ch)
}

// underWay reports whether a begin has not been released yet.
func (g *warmOpenGate) underWay() bool { return g.pending.Load() != nil }

// release lets waiting queries go on; it does nothing if no open is pending.
func (g *warmOpenGate) release() {
	if ch := g.pending.Swap(nil); ch != nil {
		close(*ch)
	}
}

// releaseAfter releases the gate after d unless stop is called first.
func (g *warmOpenGate) releaseAfter(d time.Duration) (stop func() bool) {
	return time.AfterFunc(d, g.release).Stop
}

// wait blocks while a warm open is pending, or until ctx is done, whose
// error it then returns. A request waiting here occupies no worker.
func (g *warmOpenGate) wait(ctx context.Context) (err error) {
	ch := g.pending.Load()
	if ch == nil {
		return nil
	}
	rpc.Await(ctx, func() {
		select {
		case <-*ch:
		case <-ctx.Done():
			err = ctx.Err()
		}
	})
	return err
}
