package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sync"
	"time"
)

// outcome is how one request ended.
type outcome string

const (
	outcomeOK      outcome = "ok"
	outcomeError   outcome = "error"
	outcomeTimeout outcome = "timeout"
)

// rpcVersion is the JSON-RPC version every message names.
const rpcVersion = "2.0"

var errServerGone = errors.New("goplsbench: server closed the connection")

// reply is the result of one request.
type reply struct {
	outcome outcome
	result  json.RawMessage
	elapsed time.Duration
	err     error
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type diagnostic struct {
	Message string `json:"message"`
}

// diagEvent is one textDocument/publishDiagnostics notification and when it arrived.
type diagEvent struct {
	at    time.Time
	path  string
	diags []diagnostic
}

type response struct {
	at  time.Time
	msg message
}

// client is an LSP client over one byte stream.
//
// Writes go through a queue so that a server that stops reading its input
// cannot block the caller past its deadline.
type client struct {
	settings json.RawMessage
	queue    chan []byte
	gone     chan struct{}
	quit     chan struct{}
	wg       sync.WaitGroup

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan response
	diags   []diagEvent
	active  map[string]bool
	updated chan struct{}
}

// newClient starts a client reading from r and writing to w.
//
// settings answers workspace/configuration requests from the server.
func newClient(r io.Reader, w io.Writer, settings json.RawMessage) *client {
	c := &client{
		settings: settings,
		queue:    make(chan []byte, 1024),
		gone:     make(chan struct{}),
		quit:     make(chan struct{}),
		pending:  map[string]chan response{},
		active:   map[string]bool{},
		updated:  make(chan struct{}),
	}
	c.wg.Add(1)
	go c.writeLoop(w)
	go c.readLoop(bufio.NewReaderSize(r, 1<<16))
	return c
}

// close stops the writer. The reader stops when the stream ends.
func (c *client) close() {
	close(c.quit)
}

// wait blocks until the writer has stopped; call it after the stream is closed.
func (c *client) wait() {
	c.wg.Wait()
}

// alive reports whether the server's output stream is still open.
func (c *client) alive() bool {
	select {
	case <-c.gone:
		return false
	default:
		return true
	}
}

func (c *client) writeLoop(w io.Writer) {
	defer c.wg.Done()
	for {
		select {
		case body := <-c.queue:
			if err := writeMessage(w, body); err != nil {
				return
			}
		case <-c.quit:
			return
		}
	}
}

func (c *client) readLoop(r *bufio.Reader) {
	defer close(c.gone)
	for {
		body, err := readMessage(r)
		if err != nil {
			return
		}
		now := time.Now()
		var msg message
		if err := json.Unmarshal(body, &msg); err != nil {
			return
		}
		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			c.answer(&msg)
		case msg.Method != "":
			c.receive(now, &msg)
		default:
			c.mu.Lock()
			ch := c.pending[string(msg.ID)]
			delete(c.pending, string(msg.ID))
			c.mu.Unlock()
			if ch != nil {
				ch <- response{at: now, msg: msg}
			}
		}
	}
}

// answer replies to a request the server sent to the client.
func (c *client) answer(msg *message) {
	var result any
	switch msg.Method {
	case "workspace/configuration":
		var params struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		items := make([]json.RawMessage, len(params.Items))
		for i := range items {
			items[i] = c.settings
		}
		result = items
	case "workspace/applyEdit":
		result = map[string]any{"applied": false}
	}
	body, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{rpcVersion, msg.ID, result})
	if err != nil {
		return
	}
	select {
	case c.queue <- body:
	case <-c.quit:
	default:
		// A full queue means the server is not reading; the reader must not block on it.
	}
}

// receive records a notification from the server.
func (c *client) receive(at time.Time, msg *message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch msg.Method {
	case "textDocument/publishDiagnostics":
		var params struct {
			URI         string       `json:"uri"`
			Diagnostics []diagnostic `json:"diagnostics"`
		}
		if json.Unmarshal(msg.Params, &params) != nil {
			return
		}
		c.diags = append(c.diags, diagEvent{at: at, path: uriPath(params.URI), diags: params.Diagnostics})
	case "$/progress":
		var params struct {
			Token json.RawMessage `json:"token"`
			Value struct {
				Kind string `json:"kind"`
			} `json:"value"`
		}
		if json.Unmarshal(msg.Params, &params) != nil {
			return
		}
		switch params.Value.Kind {
		case "begin":
			c.active[string(params.Token)] = true
		case "end":
			delete(c.active, string(params.Token))
		}
	default:
		return
	}
	close(c.updated)
	c.updated = make(chan struct{})
}

// busy reports whether the server has unfinished work done progress.
func (c *client) busy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.active) > 0
}

func (c *client) send(ctx context.Context, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("goplsbench: encode message: %w", err)
	}
	select {
	case c.queue <- body:
		return nil
	case <-c.gone:
		return errServerGone
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// notify sends a notification.
func (c *client) notify(ctx context.Context, method string, params any) error {
	return c.send(ctx, struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{rpcVersion, method, params})
}

// call sends a request and waits at most timeout for its response.
//
// A request that times out is canceled with $/cancelRequest.
func (c *client) call(ctx context.Context, method string, params any, timeout time.Duration) reply {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ch := make(chan response, 1)
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	key := fmt.Sprint(id)
	c.pending[key] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}()

	start := time.Now()
	err := c.send(ctx, struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{rpcVersion, id, method, params})
	if err != nil {
		return failedReply(err, time.Since(start))
	}
	select {
	case r := <-ch:
		return responseReply(&r, start)
	case <-c.gone:
		// The response may have been the last thing the server wrote.
		select {
		case r := <-ch:
			return responseReply(&r, start)
		default:
			return reply{outcome: outcomeError, err: errServerGone, elapsed: time.Since(start)}
		}
	case <-ctx.Done():
		cancelCtx, done := context.WithTimeout(context.Background(), time.Second)
		defer done()
		_ = c.notify(cancelCtx, "$/cancelRequest", map[string]any{"id": id})
		return failedReply(context.Cause(ctx), time.Since(start))
	}
}

func responseReply(r *response, start time.Time) reply {
	out := reply{outcome: outcomeOK, result: r.msg.Result, elapsed: r.at.Sub(start)}
	if r.msg.Error != nil {
		out.outcome = outcomeError
		out.err = fmt.Errorf("goplsbench: server error %d: %s", r.msg.Error.Code, r.msg.Error.Message)
	}
	return out
}

func failedReply(err error, elapsed time.Duration) reply {
	o := outcomeError
	if errors.Is(err, context.DeadlineExceeded) {
		o = outcomeTimeout
	}
	return reply{outcome: o, err: err, elapsed: elapsed}
}

// waitDiagnostics waits until deadline for diagnostics of path, published at
// or after since, that satisfy match, and returns their arrival time.
func (c *client) waitDiagnostics(ctx context.Context, path string, since, deadline time.Time, match func([]diagnostic) bool) (time.Time, bool) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	next := 0
	for {
		c.mu.Lock()
		for ; next < len(c.diags); next++ {
			e := &c.diags[next]
			if !e.at.Before(since) && e.path == path && match(e.diags) {
				at := e.at
				c.mu.Unlock()
				return at, true
			}
		}
		updated := c.updated
		c.mu.Unlock()
		select {
		case <-updated:
		case <-c.gone:
			return time.Time{}, false
		case <-ctx.Done():
			return time.Time{}, false
		}
	}
}

// fileURI returns the file URI of an absolute path.
func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// uriPath returns the path of a file URI, or uri itself for any other scheme.
func uriPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return uri
	}
	return u.Path
}
