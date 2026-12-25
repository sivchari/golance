package server

import (
	"context"
	"sync/atomic"
	"time"
)

// lockedOpenLimit is how long coming by an existing index may take before
// queries stop waiting for it. It takes milliseconds unless another session
// holds the database, which store.Open outwaits for seconds before the index
// is cloned instead, or a large index is cloned from a sibling checkout.
const lockedOpenLimit = time.Second

// warmOpenGate makes queries arriving while an existing index is being
// opened wait for it: without one, a check resolves uncached imports as
// during a cold build, and the diagnostics published from it are wrong until
// the recheck that installWarmIndex runs.
type warmOpenGate struct {
	pending atomic.Pointer[chan struct{}]
}

// begin announces a warm open.
func (g *warmOpenGate) begin() {
	ch := make(chan struct{})
	g.pending.Store(&ch)
}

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
// error it then returns.
func (g *warmOpenGate) wait(ctx context.Context) error {
	ch := g.pending.Load()
	if ch == nil {
		return nil
	}
	select {
	case <-*ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
