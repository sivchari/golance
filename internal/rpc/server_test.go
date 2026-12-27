package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// frame encodes a JSON-RPC message body with a Content-Length header, for
// building test input streams.
func frame(t *testing.T, body string) string {
	t.Helper()
	return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
}

// readFrames decodes every Content-Length-framed message in b into raw JSON
// bodies, for asserting on Server output.
func readFrames(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	r := bufio.NewReader(bytes.NewReader(b))
	var out []map[string]any
	for {
		raw, err := readFrame(r)
		if err != nil {
			return out
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal frame: %v", err)
		}
		out = append(out, m)
	}
}

// frameForID returns the response frame with the given numeric id. Responses
// to requests handled on different goroutines/pools can be written in any
// relative order, so tests must look responses up by id rather than assume
// wire position.
func frameForID(t *testing.T, frames []map[string]any, id float64) map[string]any {
	t.Helper()
	for _, f := range frames {
		if got, ok := f["id"].(float64); ok && got == id {
			return f
		}
	}
	t.Fatalf("no frame with id=%v in %v", id, frames)
	return nil
}

func newTestServer(t *testing.T) *Server {
	t.Helper()
	logger := log.New(&testWriter{t}, "", 0)
	return NewServer(WithLogger(logger))
}

type testWriter struct{ t *testing.T }

func (w *testWriter) Write(p []byte) (int, error) {
	w.t.Logf("%s", p)
	return len(p), nil
}

func TestServeDispatchesRequestAndWritesResult(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
		return map[string]string{"ok": "true"}, nil
	})

	in := strings.NewReader(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	frames := readFrames(t, out.Bytes())
	if len(frames) != 1 {
		t.Fatalf("got %d response frames, want 1: %v", len(frames), frames)
	}
	result, _ := frames[0]["result"].(map[string]any)
	if result["ok"] != "true" {
		t.Fatalf("result = %v, want ok=true", frames[0]["result"])
	}
}

// TestServeReportsTruncatedStreamAsError is a regression test for a bug
// where a stream that closed partway through a frame (here: after a
// complete header block, before any body byte arrived) was
// indistinguishable from a clean, between-frames end of stream — both
// produced exactly io.EOF from readFrame, which Serve's read loop treats as
// an ordinary session end and returns nil for, silently discarding the
// truncated request with nothing logged. A genuinely interrupted write must
// surface as a real error instead.
func TestServeReportsTruncatedStreamAsError(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })

	in := strings.NewReader("Content-Length: 5\r\n\r\n")
	err := s.Serve(context.Background(), in, &bytes.Buffer{})
	if err == nil {
		t.Fatalf("Serve() error = nil, want an error for a truncated stream")
	}
	if errors.Is(err, io.EOF) {
		t.Fatalf("Serve() error = %v, wrongly classified as a clean EOF", err)
	}
}

// TestServeOverFragmentedPipe drives a full Serve session — initialize, a
// didOpen with a ~260KB body (comparable to a large real-world file), a
// hover request, and exit — through a real io.Pipe fed by a writer goroutine
// that splits the whole byte stream into small, arbitrarily-sized chunks
// instead of writing each frame in one call. This is the shape a client's
// writes take once an OS pipe or the runtime's own write buffering
// fragments them, which golance's existing e2e harness never exercises: its
// frameWriter (see e2e_client_test.go) buffers a whole frame and Flushes it
// in one go, so on a local pipe the write (and the read on the other end)
// is for all practical purposes atomic per frame — never catching a reader
// that mishandles a frame split across many Reads the way this test does.
func TestServeOverFragmentedPipe(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
		return map[string]string{"ok": "true"}, nil
	})
	s.Handle("textDocument/hover", Interactive, func(context.Context, json.RawMessage) (any, error) {
		return map[string]string{"hover": "true"}, nil
	})
	s.HandleNotification("textDocument/didOpen", func(context.Context, json.RawMessage) error { return nil })

	bigText := strings.Repeat("package main\n", 20000)
	raw := frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
		frame(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"text":%q}}`, bigText)) +
		frame(t, `{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{}}`) +
		frame(t, `{"jsonrpc":"2.0","method":"exit"}`)

	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		rnd := newTestRand(7)
		data := []byte(raw)
		for len(data) > 0 {
			n := 1 + rnd.intn(31)
			if n > len(data) {
				n = len(data)
			}
			if _, err := pw.Write(data[:n]); err != nil {
				return
			}
			data = data[n:]
		}
	}()

	var out bytes.Buffer
	err := s.Serve(context.Background(), pr, &out)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Serve() error = %v, want *ExitError", err)
	}

	frames := readFrames(t, out.Bytes())
	if len(frames) != 2 {
		t.Fatalf("got %d response frames, want 2: %v", len(frames), frames)
	}
	initResult, _ := frames[0]["result"].(map[string]any)
	if initResult["ok"] != "true" {
		t.Fatalf("initialize result = %v, want ok=true", frames[0]["result"])
	}
	hoverResult, _ := frames[1]["result"].(map[string]any)
	if hoverResult["hover"] != "true" {
		t.Fatalf("hover result = %v, want hover=true", frames[1]["result"])
	}
}

func TestUnknownMethodReturnsMethodNotFound(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })

	in := strings.NewReader(
		frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
			frame(t, `{"jsonrpc":"2.0","id":2,"method":"textDocument/bogus","params":{}}`),
	)
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	frames := readFrames(t, out.Bytes())
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2", len(frames))
	}
	f := frameForID(t, frames, 2)
	errObj, _ := f["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("frame = %v, want error", f)
	}
	code, ok := errObj["code"].(float64)
	if !ok || int32(code) != methodNotFoundCode {
		t.Fatalf("code = %v, want %d", errObj["code"], methodNotFoundCode)
	}
}

func TestLifecycleRejectsRequestsBeforeInitialize(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	s.Handle("textDocument/hover", Interactive, func(context.Context, json.RawMessage) (any, error) { return "hover", nil })

	in := strings.NewReader(frame(t, `{"jsonrpc":"2.0","id":1,"method":"textDocument/hover","params":{}}`))
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	frames := readFrames(t, out.Bytes())
	if len(frames) != 1 {
		t.Fatalf("got %d frames, want 1", len(frames))
	}
	errObj, _ := frames[0]["error"].(map[string]any)
	code, ok := errObj["code"].(float64)
	if errObj == nil || !ok || int32(code) != serverNotInitializedCode {
		t.Fatalf("frame = %v, want ServerNotInitialized", frames[0])
	}
}

func TestLifecycleRejectsRequestsAfterShutdown(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	s.Handle("shutdown", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	s.Handle("textDocument/hover", Interactive, func(context.Context, json.RawMessage) (any, error) { return "hover", nil })

	in := strings.NewReader(
		frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
			frame(t, `{"jsonrpc":"2.0","id":2,"method":"shutdown"}`) +
			frame(t, `{"jsonrpc":"2.0","id":3,"method":"textDocument/hover","params":{}}`),
	)
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	frames := readFrames(t, out.Bytes())
	if len(frames) != 3 {
		t.Fatalf("got %d frames, want 3: %v", len(frames), frames)
	}
	f := frameForID(t, frames, 3)
	errObj, _ := f["error"].(map[string]any)
	code, ok := errObj["code"].(float64)
	if errObj == nil || !ok || int32(code) != invalidRequestCode {
		t.Fatalf("frame = %v, want InvalidRequest", f)
	}
}

func TestExitAfterShutdownExitsCleanly(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	s.Handle("shutdown", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })

	in := strings.NewReader(
		frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
			frame(t, `{"jsonrpc":"2.0","id":2,"method":"shutdown"}`) +
			frame(t, `{"jsonrpc":"2.0","method":"exit"}`),
	)
	err := s.Serve(context.Background(), in, &bytes.Buffer{})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Serve() error = %v, want *ExitError", err)
	}
	if exitErr.Code != 0 {
		t.Fatalf("exit code = %d, want 0 (shutdown preceded exit)", exitErr.Code)
	}
}

func TestExitWithoutShutdownExitsWithCodeOne(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })

	in := strings.NewReader(
		frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
			frame(t, `{"jsonrpc":"2.0","method":"exit"}`),
	)
	err := s.Serve(context.Background(), in, &bytes.Buffer{})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Serve() error = %v, want *ExitError", err)
	}
	if exitErr.Code != 1 {
		t.Fatalf("exit code = %d, want 1 (no shutdown before exit)", exitErr.Code)
	}
}

func TestCancelRequestCancelsHandlerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		started := make(chan struct{})
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
		s.Handle("slow", Background, func(ctx context.Context, _ json.RawMessage) (any, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		})

		in := strings.NewReader(
			frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
				frame(t, `{"jsonrpc":"2.0","id":2,"method":"slow","params":{}}`) +
				frame(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":2}}`),
		)
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), in, &out) }()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("handler never started")
		}

		if err := <-done; err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
		frames := readFrames(t, out.Bytes())
		if len(frames) != 2 {
			t.Fatalf("got %d frames, want 2: %v", len(frames), frames)
		}
		f := frameForID(t, frames, 2)
		errObj, _ := f["error"].(map[string]any)
		code, ok := errObj["code"].(float64)
		if errObj == nil || !ok || int32(code) != requestCancelledCode {
			t.Fatalf("frame = %v, want RequestCancelled", f)
		}
	})
}

// TestCancelRequestDoesNotDiscardResultTheHandlerAlreadyComputed is a
// regression test for Finding M1: dispatchRequest used to decide
// cancellation by re-checking reqCtx.Err() after the handler already
// returned, so a $/cancelRequest that reached reqCtx before the handler's
// own decision (but after the handler had already produced a valid result
// without itself observing the cancellation) discarded that valid result.
// The handler here deliberately waits for ctx.Done() and then still returns
// a normal result instead of ctx.Err(), simulating work that had already
// completed by the time the cancellation arrived; the response must be that
// result, not "request cancelled".
func TestCancelRequestDoesNotDiscardResultTheHandlerAlreadyComputed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		started := make(chan struct{})
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
		s.Handle("slow", Background, func(ctx context.Context, _ json.RawMessage) (any, error) {
			close(started)
			<-ctx.Done()
			return map[string]string{"ok": "true"}, nil
		})

		in := strings.NewReader(
			frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
				frame(t, `{"jsonrpc":"2.0","id":2,"method":"slow","params":{}}`) +
				frame(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":2}}`),
		)
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), in, &out) }()

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("handler never started")
		}

		if err := <-done; err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
		frames := readFrames(t, out.Bytes())
		f := frameForID(t, frames, 2)
		if f["error"] != nil {
			t.Fatalf("frame = %v, want a result, not an error (the handler never observed the cancellation)", f)
		}
		result, _ := f["result"].(map[string]any)
		if result["ok"] != "true" {
			t.Fatalf("result = %v, want ok=true", f["result"])
		}
	})
}

func TestCancelRequestForUnknownIDIsNoop(t *testing.T) {
	s := newTestServer(t)
	// No request with id=99 was ever sent; the cancel notification must be
	// silently ignored rather than causing an error or panic.
	in := strings.NewReader(frame(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":99}}`))
	if err := s.Serve(context.Background(), in, &bytes.Buffer{}); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
}

// TestServeLogsDegenerateFrame is a regression test for Finding L4: a frame
// with neither Method nor ID matches none of isRequest/isNotification/
// isResponse, so Serve's dispatch switch used to silently ignore it with no
// default case and no log line. It must now be observable.
func TestServeLogsDegenerateFrame(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	s := NewServer(WithLogger(logger))
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })

	in := strings.NewReader(
		frame(t, `{"jsonrpc":"2.0"}`) +
			frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`),
	)
	if err := s.Serve(context.Background(), in, &bytes.Buffer{}); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	if !strings.Contains(buf.String(), "dropping frame") {
		t.Fatalf("log output = %q, want a line about the dropped degenerate frame", buf.String())
	}
}

func TestNotificationsForSameURIRunInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		var mu sync.Mutex
		var order []int
		release := make(chan struct{})
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
		s.HandleNotification("first", func(context.Context, json.RawMessage) error {
			<-release // force the second notification to queue behind this one
			mu.Lock()
			order = append(order, 1)
			mu.Unlock()
			return nil
		})
		s.HandleNotification("second", func(context.Context, json.RawMessage) error {
			mu.Lock()
			order = append(order, 2)
			mu.Unlock()
			return nil
		})

		uri := `{"textDocument":{"uri":"file:///a.go"}}`
		in := strings.NewReader(
			frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
				frame(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"first","params":%s}`, uri)) +
				frame(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"second","params":%s}`, uri)),
		)
		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), in, &bytes.Buffer{}) }()

		// Wait until the dispatcher has parked, i.e. both notifications are
		// enqueued behind "first", so the test actually exercises queuing
		// rather than accidentally passing due to scheduling luck.
		synctest.Wait()
		close(release)

		if err := <-done; err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
		// Notification handlers run in a goroutine drained from the queue;
		// wait for both to finish recording their order.
		synctest.Wait()
		mu.Lock()
		got := append([]int(nil), order...)
		mu.Unlock()
		if len(got) != 2 || got[0] != 1 || got[1] != 2 {
			t.Fatalf("order = %v, want [1 2]", got)
		}
	})
}

// A request for another document does not wait for a notification's handler,
// so what has to be known by then is run as the notification arrives.
func TestOnArrival_RunsBeforeTheNextRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		release := make(chan struct{})
		var arrived atomic.Bool
		var seen []bool
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
		s.Handle("ask", Interactive, func(context.Context, json.RawMessage) (any, error) {
			seen = append(seen, arrived.Load())
			return nil, nil
		})
		s.HandleNotification("changed", func(context.Context, json.RawMessage) error {
			<-release
			return nil
		})
		s.OnArrival("changed", func() { arrived.Store(true) })

		in := strings.NewReader(
			frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
				frame(t, `{"jsonrpc":"2.0","method":"changed","params":{"textDocument":{"uri":"file:///a.go"}}}`) +
				frame(t, `{"jsonrpc":"2.0","id":2,"method":"ask","params":{"textDocument":{"uri":"file:///b.go"}}}`),
		)
		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), in, &bytes.Buffer{}) }()

		synctest.Wait()
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
		if len(seen) != 1 || !seen[0] {
			t.Fatalf("the request saw the arrival = %v, want [true]", seen)
		}
	})
}

func TestPlainErrorIsReportedAsInternalError(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
		return nil, errors.New("boom")
	})
	in := strings.NewReader(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	frames := readFrames(t, out.Bytes())
	errObj, _ := frames[0]["error"].(map[string]any)
	code, ok := errObj["code"].(float64)
	if errObj == nil || !ok || int32(code) != internalErrorCode {
		t.Fatalf("frame = %v, want InternalError", frames[0])
	}
	if errObj["message"] != "boom" {
		t.Fatalf("message = %v, want boom", errObj["message"])
	}
}

// TestPanickingRequestHandlerReturnsInternalErrorAndServerKeepsServing
// covers Finding 4: an unrecovered panic in one handler used to crash the
// whole process. A panicking handler must now produce an InternalError
// response for just that request, and the server must keep serving later
// requests on the same connection afterward.
func TestPanickingRequestHandlerReturnsInternalErrorAndServerKeepsServing(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
	s.Handle("boom", Interactive, func(context.Context, json.RawMessage) (any, error) {
		panic("deliberate handler panic")
	})
	s.Handle("textDocument/hover", Interactive, func(context.Context, json.RawMessage) (any, error) {
		return "still serving", nil
	})

	in := strings.NewReader(
		frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
			frame(t, `{"jsonrpc":"2.0","id":2,"method":"boom","params":{}}`) +
			frame(t, `{"jsonrpc":"2.0","id":3,"method":"textDocument/hover","params":{}}`),
	)
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	frames := readFrames(t, out.Bytes())
	if len(frames) != 3 {
		t.Fatalf("got %d frames, want 3: %v", len(frames), frames)
	}

	f := frameForID(t, frames, 2)
	errObj, _ := f["error"].(map[string]any)
	code, ok := errObj["code"].(float64)
	if errObj == nil || !ok || int32(code) != internalErrorCode {
		t.Fatalf("panicking handler's response = %v, want InternalError", f)
	}
	if msg, _ := errObj["message"].(string); strings.Contains(msg, "deliberate handler panic") {
		t.Fatalf("client-facing message = %q, must not leak the panic value", msg)
	}

	f3 := frameForID(t, frames, 3)
	if f3["result"] != "still serving" {
		t.Fatalf("request after the panic = %v, want the server to keep answering requests", f3)
	}
}

// TestPanickingNotificationHandlerIsSwallowedAndServerKeepsServing covers
// Finding 4's notification half: a panicking notification handler has no
// response to send, so it must be logged and swallowed rather than crashing
// the process or wedging that notification's per-document queue.
func TestPanickingNotificationHandlerIsSwallowedAndServerKeepsServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
		s.HandleNotification("boom", func(context.Context, json.RawMessage) error {
			panic("deliberate notification panic")
		})
		ran := make(chan struct{}, 1)
		s.HandleNotification("after", func(context.Context, json.RawMessage) error {
			ran <- struct{}{}
			return nil
		})

		uri := `{"textDocument":{"uri":"file:///a.go"}}`
		in := strings.NewReader(
			frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
				frame(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"boom","params":%s}`, uri)) +
				frame(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"after","params":%s}`, uri)),
		)
		var out bytes.Buffer
		if err := s.Serve(context.Background(), in, &out); err != nil {
			t.Fatalf("Serve() error = %v", err)
		}

		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatal("notification queued after the panicking one never ran; the queue is wedged")
		}
	})
}

func TestHandlerReturnedErrorPreservesCode(t *testing.T) {
	s := newTestServer(t)
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
		return nil, NewError(invalidRequestCode, "bad request")
	})
	in := strings.NewReader(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	frames := readFrames(t, out.Bytes())
	errObj, _ := frames[0]["error"].(map[string]any)
	code, ok := errObj["code"].(float64)
	if errObj == nil || !ok || int32(code) != invalidRequestCode {
		t.Fatalf("frame = %v, want InvalidRequest", frames[0])
	}
}

// syncBuffer is a bytes.Buffer safe for one writer goroutine and one reader
// goroutine coordinating through wait: Write signals wait (non-blocking, so
// a burst of writes before the reader catches up never blocks the writer)
// after every write, and Bytes takes its own lock so a concurrent Write
// never races it.
type syncBuffer struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	wait chan struct{}
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{wait: make(chan struct{}, 1)}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	select {
	case b.wait <- struct{}{}:
	default:
	}
	return n, err
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// waitForFrame blocks until out has at least one frame, or t.Fatal on
// timeout, returning that frame's id re-encoded as a json.RawMessage
// suitable for a synthetic message.ID.
func waitForFrame(t *testing.T, out *syncBuffer) json.RawMessage {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-out.wait:
		case <-deadline:
			t.Fatal("no request frame written within 5s")
		}
		frames := readFrames(t, out.Bytes())
		if len(frames) == 1 {
			b, err := json.Marshal(frames[0]["id"])
			if err != nil {
				t.Fatalf("marshal request id: %v", err)
			}
			return b
		}
	}
}

func TestRequestReturnsClientResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		out := newSyncBuffer()
		s.conn = newConn(out)

		type outcome struct {
			result json.RawMessage
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := s.Request(context.Background(), "client/registerCapability", map[string]string{"id": "watch-go"})
			done <- outcome{result, err}
		}()

		// Reply as the client would, echoing back the id Request assigned.
		id := waitForFrame(t, out)
		s.dispatchResponse(&message{ID: id, Result: json.RawMessage(`{"ok":true}`)})

		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("Request() error = %v", got.err)
			}
			if string(got.result) != `{"ok":true}` {
				t.Fatalf("Request() result = %s, want {\"ok\":true}", got.result)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Request() did not return after its response was dispatched")
		}
	})
}

func TestRequestReturnsClientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		out := newSyncBuffer()
		s.conn = newConn(out)

		done := make(chan error, 1)
		go func() {
			_, err := s.Request(context.Background(), "client/registerCapability", map[string]string{})
			done <- err
		}()

		id := waitForFrame(t, out)
		s.dispatchResponse(&message{ID: id, Error: &wireError{Code: internalErrorCode, Message: "not supported"}})

		select {
		case err := <-done:
			var rpcErr *Error
			if !errors.As(err, &rpcErr) || rpcErr.Message != "not supported" {
				t.Fatalf("Request() error = %v, want an *Error wrapping %q", err, "not supported")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Request() did not return after its error response was dispatched")
		}
	})
}

func TestRequestReturnsContextErrorOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		out := newSyncBuffer()
		s.conn = newConn(out)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err := s.Request(ctx, "client/registerCapability", map[string]string{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Request() error = %v, want context.DeadlineExceeded", err)
		}

		// The abandoned pending entry must not still be there, or a
		// since-deregistered client response arriving late would leak: dispatch
		// one and confirm it is silently dropped rather than panicking.
		id := waitForFrame(t, out)
		s.dispatchResponse(&message{ID: id, Result: json.RawMessage(`{}`)})
	})
}

func TestNotifyWritesNotificationFrame(t *testing.T) {
	s := newTestServer(t)
	var out bytes.Buffer
	s.conn = newConn(&out)
	if err := s.Notify("textDocument/publishDiagnostics", map[string]string{"uri": "file:///a.go"}); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	frames := readFrames(t, out.Bytes())
	if len(frames) != 1 || frames[0]["method"] != "textDocument/publishDiagnostics" {
		t.Fatalf("frames = %v", frames)
	}
}

// TestContext_BeforeServeReturnsBackground verifies that Context is safe to
// call before Serve has ever run — e.g. a handler exercised directly by a
// unit test, without a real Serve session — falling back to
// context.Background() instead of a nil context that would panic a caller
// like exec.CommandContext.
func TestContext_BeforeServeReturnsBackground(t *testing.T) {
	s := newTestServer(t)
	if got := s.Context(); got == nil || got.Err() != nil {
		t.Fatalf("Context() before Serve = %v, want a non-nil, not-yet-canceled context.Background()", got)
	}
}

// TestContext_CanceledWhenServeReturns verifies the invariant Go-launched
// background work relies on to stop instead of outliving the session: once
// Serve returns (here, on a clean EOF), Context is canceled.
func TestContext_CanceledWhenServeReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t)
		pr, pw := io.Pipe()
		var out bytes.Buffer

		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), pr, &out) }()

		if err := pw.Close(); err != nil {
			t.Fatalf("close pipe writer: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve() error = %v, want nil (clean EOF)", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve() did not return after EOF")
		}

		if err := s.Context().Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Context().Err() after Serve returned = %v, want context.Canceled", err)
		}
	})
}

// TestGo_TrackedByServeShutdownDrain verifies both of Go's guarantees at
// once: the function it launches observes Context's cancellation once Serve
// returns, and Serve's own defer s.wg.Wait() actually waits for it to
// finish before Serve itself returns to its caller — the property a
// shutdown-time goroutine-leak test relies on, instead of Serve returning
// while Go-launched work is still outstanding. fn is launched from inside a
// registered request handler (as production code always does — see
// internal/server's lifecycle.go/documentsync.go), not directly from the
// test, so this also exercises Go/Context under their real call pattern. The
// input stays open until the handler has called Go, which starts nothing once
// the drain has begun.
func TestGo_TrackedByServeShutdownDrain(t *testing.T) {
	s := newTestServer(t)
	finished := make(chan struct{})
	launched := make(chan struct{})
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
		defer close(launched)
		if !s.Go(func(ctx context.Context) {
			<-ctx.Done() // blocks until Serve returns and cancels Context()
			close(finished)
		}) {
			t.Error("Go() = false while Serve was still reading")
		}
		return nil, nil
	})

	pr, pw := io.Pipe()
	var out bytes.Buffer
	go func() {
		_, _ = pw.Write([]byte(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)))
		<-launched
		_ = pw.Close()
	}()

	if err := s.Serve(context.Background(), pr, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	select {
	case <-finished:
	default:
		t.Fatal("Serve() returned before its own wg.Wait() drained the Go-launched goroutine")
	}
}

// TestGo_PanicRecoveredLoggedAndDrainsOnShutdown covers Go's own panic
// recovery: a panic in a Go-launched detached goroutine has no
// request/notification dispatch caller left to fail gracefully by the time
// it runs, so it must be recovered and logged with a stack trace instead of
// crashing the whole process, and wg.Done must still run so Serve's
// shutdown-time drain (see TestGo_TrackedByServeShutdownDrain) never hangs
// on a goroutine that panicked.
func TestGo_PanicRecoveredLoggedAndDrainsOnShutdown(t *testing.T) {
	var logBuf bytes.Buffer
	s := NewServer(WithLogger(log.New(&logBuf, "", 0)))
	launched := make(chan struct{})
	s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
		defer close(launched)
		s.Go(func(context.Context) {
			panic("deliberate background panic")
		})
		return nil, nil
	})

	pr, pw := io.Pipe()
	var out bytes.Buffer
	go func() {
		_, _ = pw.Write([]byte(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)))
		<-launched // Go starts nothing once the drain has begun
		_ = pw.Close()
	}()

	// Serve returning at all (rather than the test process crashing) is
	// itself part of what this test verifies; its own defer s.wg.Wait()
	// additionally guarantees the panic was already recovered and logged by
	// the time it returns, exactly as TestGo_TrackedByServeShutdownDrain
	// relies on for a non-panicking fn.
	if err := s.Serve(context.Background(), pr, &out); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	got := logBuf.String()
	if !strings.Contains(got, "deliberate background panic") {
		t.Fatalf("log output = %q, want it to contain the panic value", got)
	}
	if !strings.Contains(got, "goroutine") {
		t.Fatalf("log output = %q, want a stack trace", got)
	}
}

// TestGo_AfterServeReturnsStartsNothing covers a timer or a watcher firing
// once the session is over: Serve has stopped waiting, so nothing may be added
// to what it waited for.
func TestGo_AfterServeReturnsStartsNothing(t *testing.T) {
	s := newTestServer(t)
	if err := s.Serve(context.Background(), strings.NewReader(""), io.Discard); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	var ran atomic.Bool
	if s.Go(func(context.Context) { ran.Store(true) }) {
		t.Error("Go() = true after Serve had returned")
	}
	s.wg.Wait()
	if ran.Load() {
		t.Error("Go started work after Serve had returned")
	}
}

// TestGo_DuringDrainStartsNothing covers the same firing while Serve is still
// waiting, where adding to what it waits for is a data race.
func TestGo_DuringDrainStartsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(WithLogger(log.New(io.Discard, "", 0)))
		release := make(chan struct{})
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
			<-release
			return nil, nil
		})

		in := strings.NewReader(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		served := make(chan error, 1)
		go func() { served <- s.Serve(t.Context(), in, io.Discard) }()
		synctest.Wait() // Serve is draining, behind the handler.

		var ran atomic.Bool
		if s.Go(func(context.Context) { ran.Store(true) }) {
			t.Error("Go() = true while Serve was draining")
		}
		synctest.Wait()
		if ran.Load() {
			t.Error("Go started work while Serve was draining")
		}

		close(release)
		if err := <-served; err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
	})
}

// TestServe_DrainTimeoutAbandonsWedgedHandler verifies Serve's shutdown-time
// drain is bounded by drainTimeout: a request handler that never returns
// must not block Serve from returning after EOF forever, since a wedged
// handler otherwise leaves the whole process orphaned (see internal/server's
// watchClientProcess, whose ClientGone teardown path depends on Serve
// actually returning within a bounded time).
func TestServe_DrainTimeoutAbandonsWedgedHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logBuf bytes.Buffer
		s := NewServer(WithLogger(log.New(&logBuf, "", 0)))
		s.drainTimeout = 50 * time.Millisecond

		block := make(chan struct{})
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
			<-block // never released: simulates a wedged handler
			return nil, nil
		})

		pr, pw := io.Pipe()
		var out bytes.Buffer
		go func() {
			_, _ = pw.Write([]byte(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)))
			_ = pw.Close()
		}()

		done := make(chan error, 1)
		go func() { done <- s.Serve(context.Background(), pr, &out) }()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve() did not return within the bounded drain timeout; the wedged handler blocked shutdown")
		}

		// Release the abandoned handler so its goroutine can finish: a
		// synctest bubble deadlocks if it exits with a goroutine still
		// durably blocked, even though drain itself is exactly what let
		// Serve return without waiting for it.
		close(block)
		synctest.Wait()

		if got := logBuf.String(); !strings.Contains(got, "shutdown drain timed out") {
			t.Fatalf("log output = %q, want it to mention the drain timeout", got)
		}
	})
}

func TestServe_SessionEndSurroundsCancel(t *testing.T) {
	var (
		s     *Server
		steps []string
	)
	state := func(step string) {
		if s.Context().Err() == nil {
			steps = append(steps, step+" live")
			return
		}
		steps = append(steps, step+" canceled")
	}
	s = NewServer(WithSessionEnd(func() func() {
		state("before")
		return func() { state("after") }
	}))
	if err := s.Serve(t.Context(), strings.NewReader(""), io.Discard); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if want := []string{"before live", "after canceled"}; !slices.Equal(steps, want) {
		t.Errorf("steps = %q, want %q", steps, want)
	}
}

func TestServe_WithDrainTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(WithLogger(log.New(io.Discard, "", 0)), WithDrainTimeout(time.Second))
		block := make(chan struct{})
		defer close(block)
		var out bytes.Buffer
		in := &bytes.Buffer{}
		s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) {
			<-block
			return nil, nil
		})
		in.WriteString(frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
		start := time.Now()
		if err := s.Serve(t.Context(), in, &out); err != nil {
			t.Fatalf("Serve: %v", err)
		}
		if got := time.Since(start); got != time.Second {
			t.Errorf("Serve returned after %s, want 1s", got)
		}
	})
}
