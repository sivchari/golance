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
			rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)), rpc.WithBackgroundWorkers(1))
			s := New(rpcServer, Options{Logger: newTestLogger(t)})
			started, ended, answered := make(chan struct{}), make(chan struct{}), make(chan struct{})
			rpcServer.Handle("initialize", rpc.Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
			rpcServer.Handle("test/waits", rpc.Background, func(ctx context.Context, _ json.RawMessage) (any, error) {
				close(started)
				tt.wait(ctx, s)
				close(ended)
				return nil, nil
			})
			rpcServer.Handle("test/answers", rpc.Background, func(context.Context, json.RawMessage) (any, error) {
				close(answered)
				return nil, nil
			})

			pr, pw := io.Pipe()
			served := make(chan struct{})
			go func() {
				defer close(served)
				_ = rpcServer.Serve(context.Background(), pr, io.Discard)
			}()
			t.Cleanup(func() {
				_ = pw.Close()
				<-served
			})
			send := func(body string) {
				if _, err := fmt.Fprintf(pw, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
					t.Fatalf("write frame: %v", err)
				}
			}
			await := func(ch <-chan struct{}, what string) {
				select {
				case <-ch:
				case <-time.After(reindexWait):
					t.Fatalf("%s: timed out", what)
				}
			}

			send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
			send(`{"jsonrpc":"2.0","id":2,"method":"test/waits","params":{}}`)
			await(started, "the waiting query starting")
			send(`{"jsonrpc":"2.0","id":3,"method":"test/answers","params":{}}`)
			await(answered, "a request behind a waiting query")
			select {
			case <-ended:
				t.Error("the query did not wait")
			default:
			}
			send(`{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":2}}`)
			await(ended, "the canceled query returning")
		})
	}
}
