package depcheck

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/sivchari/golance/internal/waitfor"
)

var (
	errImportCycle  = errors.New("import cycle")
	errCheckAborted = errors.New("depcheck: check did not finish")
)

// flights runs one check per package path at a time, which concurrent callers
// share. Unlike flight.Group it is for checks that a caller's cancellation
// ends, and it knows which closure runs a check, and so refuses to have a
// closure wait for one that is, directly or not, waiting for it: two closures
// entering an import cycle from both ends would otherwise wait for each other
// forever.
type flights struct {
	mu      sync.Mutex
	running map[string]*checkFlight
	waits   waitfor.Graph[*closureScope]
}

// checkFlight is one running check; cp, err and canceled are set once done is
// closed.
type checkFlight struct {
	owner *closureScope
	done  chan struct{}
	cp    *CheckedPackage
	err   error
	// canceled says that the check failed with its owner's context over, so
	// err is nothing to tell another caller.
	canceled bool
}

// do returns the result of check for pkgPath, run by scope itself or joined to
// the run already under way. check goes under its caller's ctx: a run that the
// cancellation of its owner ended is run again by one that had joined it. A
// canceled ctx ends the caller's own wait.
func (f *flights) do(ctx context.Context, pkgPath string, scope *closureScope, check func() (*CheckedPackage, error)) (*CheckedPackage, error) {
	f.mu.Lock()
	for fl := f.running[pkgPath]; fl != nil; fl = f.running[pkgPath] {
		done, ok := f.waits.Wait(scope, fl.owner, fl.done, ctx.Done())
		f.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("depcheck: %s: %w", pkgPath, errImportCycle)
		}
		select {
		case <-fl.done:
			done()
		case <-ctx.Done():
			done()
			return nil, ctx.Err()
		}
		if !fl.canceled {
			return fl.cp, fl.err
		}
		f.mu.Lock()
	}
	fl := &checkFlight{owner: scope, done: make(chan struct{}), err: errCheckAborted}
	if f.running == nil {
		f.running = make(map[string]*checkFlight)
	}
	f.running[pkgPath] = fl
	f.mu.Unlock()

	// Deferred so that a panicking check does not strand its followers.
	defer func() {
		f.mu.Lock()
		delete(f.running, pkgPath)
		f.mu.Unlock()
		close(fl.done)
	}()
	fl.cp, fl.err = check()
	fl.canceled = fl.err != nil && ctx.Err() != nil
	return fl.cp, fl.err
}
