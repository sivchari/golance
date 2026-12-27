package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

// outcome is what a request returned.
type outcome struct {
	value any
	err   error
}

// newWaitingStart returns a function that starts a request and returns once the
// request is waiting, failing the test if it ended instead; its outcome arrives
// on the returned channel. Each runs as a Background request of an rpc server
// with a single worker, which a request gives up only to wait (see rpc.Await),
// so that waiting is told from being slow without watching the clock.
func newWaitingStart(t *testing.T) func(ctx context.Context, what string, request serverRequest) <-chan outcome {
	t.Helper()
	server := rpc.NewServer(rpc.WithLogger(newTestLogger(t)), rpc.WithBackgroundWorkers(1))
	calls := make(chan func(context.Context), 1)
	server.Handle("initialize", rpc.Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	server.Handle("test/call", rpc.Background, func(ctx context.Context, _ json.RawMessage) (any, error) {
		(<-calls)(ctx)
		return nil, nil
	})
	pr, pw := io.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(context.Background(), pr, io.Discard)
	}()
	t.Cleanup(func() {
		_ = pw.Close()
		<-served
	})

	id := 0
	send := func(method string) {
		id++
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":{}}`, id, method)
		if _, err := fmt.Fprintf(pw, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
			t.Fatalf("write frame: %v", err)
		}
	}
	send("initialize")
	// run returns once f has the worker.
	run := func(f func(context.Context)) {
		taken := make(chan struct{})
		calls <- func(ctx context.Context) {
			close(taken)
			f(ctx)
		}
		send("test/call")
		select {
		case <-taken:
		case <-time.After(reindexWait):
			t.Fatal("the worker was not given up")
		}
	}

	return func(ctx context.Context, what string, request serverRequest) <-chan outcome {
		t.Helper()
		done := make(chan outcome, 1)
		run(func(worker context.Context) {
			merged, cancel := context.WithCancel(worker)
			defer cancel()
			defer context.AfterFunc(ctx, cancel)()
			value, err := request(merged)
			done <- outcome{value, err}
		})
		// The worker is free again only once the request waits or has ended.
		run(func(context.Context) {})
		select {
		case o := <-done:
			t.Fatalf("%s did not wait: %#v, %v", what, o.value, o.err)
		default:
		}
		return done
	}
}

// Each wait a query can sit in leaves its Background worker to other requests,
// and ends with the query's cancellation.
func TestQueryWaits_LeaveTheWorkerToOtherRequests(t *testing.T) {
	tests := []struct {
		name string
		wait func(ctx context.Context, s *Server)
	}{
		{"the index catching up", func(ctx context.Context, s *Server) {
			// Without an open index there is no repair to wait for.
			s.idx.Store(&indexState{})
			s.repairWait = time.Hour
			s.indexLag.fallBehind()
			s.repairedResolver(ctx)
		}},
		{"facts still to be recorded", func(ctx context.Context, s *Server) {
			s.indexLag.fallBehind()
			_, _ = s.onceRecorded(ctx, func() ([]xref.Location, error) { return nil, store.ErrNotFound })
		}},
		{"an index being opened", func(ctx context.Context, s *Server) {
			s.warmOpen.begin()
			_ = s.warmOpen.wait(ctx)
		}},
		{"the workspace being loaded", func(ctx context.Context, s *Server) {
			s.waitWorkspace(ctx)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := newWaitingStart(t)(ctx, "the query", func(ctx context.Context) (any, error) {
				tt.wait(ctx, s)
				return nil, nil
			})
			cancel()
			select {
			case <-ended:
			case <-time.After(reindexWait):
				t.Fatal("the canceled query did not return")
			}
		})
	}
}
