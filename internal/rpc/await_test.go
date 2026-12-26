package rpc

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Waiting queries more than fill the Background pool, and a request arriving
// after them is answered before any of them.
func TestAwait_RequestAfterWaitingQueriesIsAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(WithLogger(log.New(&testWriter{t}, "", 0)), WithBackgroundWorkers(2))
		release := make(chan struct{})
		var answered atomic.Int32
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
		s.Handle("waits", Background, func(ctx context.Context, _ json.RawMessage) (any, error) {
			Await(ctx, func() { <-release })
			answered.Add(1)
			return nil, nil
		})
		definition := make(chan int32, 1)
		s.Handle("definition", Background, func(context.Context, json.RawMessage) (any, error) {
			definition <- answered.Load()
			return nil, nil
		})

		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), pr, newSyncBuffer()) }()

		writeFrame(t, pw, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
		writeFrame(t, pw, `{"jsonrpc":"2.0","id":2,"method":"waits","params":{}}`)
		writeFrame(t, pw, `{"jsonrpc":"2.0","id":3,"method":"waits","params":{}}`)
		writeFrame(t, pw, `{"jsonrpc":"2.0","id":4,"method":"waits","params":{}}`)
		synctest.Wait()
		writeFrame(t, pw, `{"jsonrpc":"2.0","id":5,"method":"definition","params":{}}`)
		synctest.Wait()

		select {
		case before := <-definition:
			if before != 0 {
				t.Errorf("%d waiting queries answered before definition, want 0", before)
			}
		default:
			t.Error("definition did not run while the queries were waiting")
		}
		close(release)
		synctest.Wait()
		if got := answered.Load(); got != 3 {
			t.Errorf("answered %d waiting queries, want 3", got)
		}
		_ = pw.Close()
		<-done
	})
}

// A canceled waiter returns although every worker is taken, and neither it nor
// the one holding the worker leaves the pool's count wrong.
func TestAwait_CanceledWaiterReturnsWhileThePoolIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(1)
		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan struct{})
		p.run(ctx, func(ctx context.Context) {
			Await(ctx, func() { <-ctx.Done() })
			close(returned)
		})
		synctest.Wait()

		hold := make(chan struct{})
		p.run(context.Background(), func(context.Context) { <-hold })
		synctest.Wait()

		cancel()
		synctest.Wait()
		select {
		case <-returned:
		default:
			t.Error("the canceled waiter waits for a worker")
		}
		if got := len(p.sem); got != 1 {
			t.Errorf("%d workers taken, want 1: the holder's", got)
		}
		close(hold)
		synctest.Wait()
		if got := len(p.sem); got != 0 {
			t.Errorf("%d workers taken once all ended, want 0", got)
		}
	})
}

// Many waiters woken at once take the workers in turns: none is lost, and no
// more run than the pool has.
func TestAwait_ManyWaitersResumeWithinThePoolBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers, waiters = 3, 100
		p := newPool(workers)
		release := make(chan struct{})
		var running, most, ran atomic.Int32
		work := func() {
			n := running.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			ran.Add(1)
			running.Add(-1)
		}
		var wg sync.WaitGroup
		wg.Add(waiters)
		for range waiters {
			p.run(context.Background(), func(ctx context.Context) {
				defer wg.Done()
				Await(ctx, func() { <-release })
				work()
				Await(ctx, func() {}) // a second wait of the same request
				work()
			})
		}
		synctest.Wait()
		if got := len(p.sem); got != 0 {
			t.Errorf("%d workers taken by waiters, want 0", got)
		}
		close(release)
		wg.Wait()
		synctest.Wait()

		if got := ran.Load(); got != 2*waiters {
			t.Errorf("ran %d times, want %d", got, 2*waiters)
		}
		if got := most.Load(); got > workers {
			t.Errorf("%d ran at once, want at most %d", got, workers)
		}
		if got := len(p.sem); got != 0 {
			t.Errorf("%d workers taken once all ended, want 0", got)
		}
	})
}

// Work a request left behind may still wait through its context; it takes no
// worker the request no longer has.
func TestAwait_WaitOutlivingItsRequestKeepsNoWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(1)
		release := make(chan struct{})
		p.run(context.Background(), func(ctx context.Context) {
			waiting := make(chan struct{})
			go Await(context.WithoutCancel(ctx), func() {
				close(waiting)
				<-release
			})
			<-waiting
		})
		synctest.Wait()
		close(release)
		synctest.Wait()
		if got := len(p.sem); got != 0 {
			t.Errorf("%d workers taken, want 0", got)
		}
	})
}

// Outside a request on a bounded pool there is no worker to give back.
func TestAwait_WithoutAWorkerOnlyWaits(t *testing.T) {
	calls := 0
	Await(context.Background(), func() { calls++ })

	done := make(chan struct{})
	newPool(0).run(context.Background(), func(ctx context.Context) {
		Await(ctx, func() { calls++ })
		close(done)
	})
	<-done

	if calls != 2 {
		t.Errorf("waited %d times, want 2", calls)
	}
}
