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

func TestServe_RejectsRequests(t *testing.T) {
	const (
		initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
		shutdown   = `{"jsonrpc":"2.0","id":2,"method":"shutdown"}`
	)
	tests := []struct {
		name   string
		frames []string // the last one, with id 3, is rejected
		want   int32
	}{
		{
			name:   "unknown method",
			frames: []string{initialize, `{"jsonrpc":"2.0","id":3,"method":"textDocument/bogus"}`},
			want:   methodNotFoundCode,
		},
		{
			name:   "before initialize",
			frames: []string{`{"jsonrpc":"2.0","id":3,"method":"textDocument/hover"}`},
			want:   serverNotInitializedCode,
		},
		{
			name:   "after shutdown",
			frames: []string{initialize, shutdown, `{"jsonrpc":"2.0","id":3,"method":"textDocument/hover"}`},
			want:   invalidRequestCode,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t)
			for _, method := range []string{"initialize", "shutdown", "textDocument/hover"} {
				s.Handle(method, Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
			}
			var in strings.Builder
			for _, body := range tt.frames {
				in.WriteString(frame(t, body))
			}
			var out bytes.Buffer
			if err := s.Serve(context.Background(), strings.NewReader(in.String()), &out); err != nil {
				t.Fatalf("Serve() error = %v", err)
			}
			f := frameForID(t, readFrames(t, out.Bytes()), 3)
			errObj, _ := f["error"].(map[string]any)
			if errObj["code"] != float64(tt.want) {
				t.Errorf("response = %v, want error code %d", f, tt.want)
			}
		})
	}
}

func TestExit_CodeSaysWhetherShutdownCameFirst(t *testing.T) {
	const (
		initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
		shutdown   = `{"jsonrpc":"2.0","id":2,"method":"shutdown"}`
		exit       = `{"jsonrpc":"2.0","method":"exit"}`
	)
	tests := []struct {
		name   string
		frames []string
		want   int
	}{
		{name: "after shutdown", frames: []string{initialize, shutdown, exit}, want: 0},
		{name: "without shutdown", frames: []string{initialize, exit}, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t)
			s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
			s.Handle("shutdown", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })

			var in strings.Builder
			for _, body := range tt.frames {
				in.WriteString(frame(t, body))
			}
			err := s.Serve(context.Background(), strings.NewReader(in.String()), &bytes.Buffer{})
			var exitErr *ExitError
			if !errors.As(err, &exitErr) || exitErr.Code != tt.want {
				t.Fatalf("Serve() error = %v, want *ExitError with code %d", err, tt.want)
			}
		})
	}
}

// TestCancelRequest asserts that a canceled request is answered with what its
// handler returns: a result computed without observing the cancellation is not
// discarded.
func TestCancelRequest(t *testing.T) {
	tests := []struct {
		name     string
		answer   func(ctx context.Context) (any, error) // once ctx is canceled
		wantCode any
		want     any
	}{
		{
			name:     "the handler gives up",
			answer:   func(ctx context.Context) (any, error) { return nil, ctx.Err() },
			wantCode: float64(requestCancelledCode),
		},
		{
			name:   "the handler has its result",
			answer: func(context.Context) (any, error) { return "done", nil },
			want:   "done",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newTestServer(t)
				s.Handle("initialize", Interactive, func(context.Context, json.RawMessage) (any, error) { return nil, nil })
				s.Handle("slow", Background, func(ctx context.Context, _ json.RawMessage) (any, error) {
					<-ctx.Done()
					return tt.answer(ctx)
				})

				in := strings.NewReader(
					frame(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`) +
						frame(t, `{"jsonrpc":"2.0","id":2,"method":"slow","params":{}}`) +
						// One that names no request is ignored.
						frame(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":99}}`) +
						frame(t, `{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":2}}`),
				)
				var out bytes.Buffer
				if err := s.Serve(context.Background(), in, &out); err != nil {
					t.Fatalf("Serve() error = %v", err)
				}
				f := frameForID(t, readFrames(t, out.Bytes()), 2)
				errObj, _ := f["error"].(map[string]any)
				if errObj["code"] != tt.wantCode || f["result"] != tt.want {
					t.Errorf("response = %v, want error code %v and result %v", f, tt.wantCode, tt.want)
				}
			})
		})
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

func TestRequest_ReturnsWhatTheClientAnswers(t *testing.T) {
	tests := []struct {
		name    string
		reply   message
		want    string
		wantErr string
	}{
		{name: "result", reply: message{Result: json.RawMessage(`{"ok":true}`)}, want: `{"ok":true}`},
		{name: "error", reply: message{Error: &wireError{Code: internalErrorCode, Message: "not supported"}}, wantErr: "not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newTestServer(t)
				out := newSyncBuffer()
				s.conn = newConn(out)

				var result json.RawMessage
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					result, err = s.Request(context.Background(), "client/registerCapability", map[string]string{"id": "watch-go"})
				}()

				// Reply as the client would, echoing back the id Request assigned.
				reply := tt.reply
				reply.ID = waitForFrame(t, out)
				s.dispatchResponse(&reply)

				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("Request() did not return after its response was dispatched")
				}
				if tt.wantErr != "" {
					var rpcErr *Error
					if !errors.As(err, &rpcErr) || rpcErr.Message != tt.wantErr {
						t.Errorf("Request() error = %v, want an *Error wrapping %q", err, tt.wantErr)
					}
					return
				}
				if err != nil || string(result) != tt.want {
					t.Errorf("Request() = %s, %v, want %s", result, err, tt.want)
				}
			})
		})
	}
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

// TestGo_OnceDrainingStartsNothing covers a timer or a watcher firing as the
// session ends: while Serve waits, adding to what it waits for is a data
// race, and once it returned nothing waits at all.
func TestGo_OnceDrainingStartsNothing(t *testing.T) {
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
		if s.Go(func(context.Context) { ran.Store(true) }) {
			t.Error("Go() = true after Serve had returned")
		}
		synctest.Wait()
		if ran.Load() {
			t.Error("Go started work after Serve had returned")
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

// TestServe_WithDrainTimeout asserts that a handler that never returns holds
// Serve no longer than the drain timeout: a wedged one must not leave the
// process orphaned.
func TestServe_WithDrainTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logBuf bytes.Buffer
		s := NewServer(WithLogger(log.New(&logBuf, "", 0)), WithDrainTimeout(time.Second))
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
		if got := logBuf.String(); !strings.Contains(got, "shutdown drain timed out") {
			t.Errorf("log output = %q, want it to mention the drain timeout", got)
		}
	})
}
