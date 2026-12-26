package depcheck

import (
	"context"
	"runtime"
	"testing"
)

// TestFlights_AWaitIsOverWhenItsCheckIs has a closure ask for the check of
// one it has just answered, before that one has run again. Refusing it as a
// circle gave the closure a placeholder for a package in no cycle, such as
// "errors", which the export data of its other imports then contradicted.
func TestFlights_AWaitIsOverWhenItsCheckIs(t *testing.T) {
	// With one processor, a goroutine made runnable runs only once the one
	// that readied it blocks.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	var f flights
	first, second := newClosureScope(), newClosureScope()
	ctx := context.Background()
	checked := func() (*CheckedPackage, error) { return &CheckedPackage{}, nil }

	entering := make(chan struct{})
	secondDone := make(chan error, 1)
	_, err := f.do(ctx, "x", first, func() (*CheckedPackage, error) {
		go func() {
			_, err := f.do(ctx, "errors", second, func() (*CheckedPackage, error) {
				close(entering)
				return f.do(ctx, "x", second, checked)
			})
			secondDone <- err
		}()
		// Returns once second is blocked on this check of x.
		<-entering
		return checked()
	})
	if err != nil {
		t.Fatalf("check of x: %v", err)
	}
	if _, err := f.do(ctx, "errors", first, checked); err != nil {
		t.Errorf("check of errors, run by a closure that was only waiting for x: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Errorf("second closure: %v", err)
	}
}
