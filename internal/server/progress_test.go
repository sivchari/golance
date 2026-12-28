package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// tellLocked records a message about work under way: "create", "begin",
// "report" or "end" for progress, "show" or "log" and the text for
// window/showMessage and window/logMessage. c.mu must be held.
func (c *sessionClient) tellLocked(method string, params json.RawMessage) {
	var p struct {
		Token   any    `json:"token"`
		Message string `json:"message"`
		Value   struct {
			Kind string `json:"kind"`
		} `json:"value"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		c.t.Errorf("unmarshal %s: %v", method, err)
		return
	}
	switch method {
	case protocol.MethodWindowShowMessage:
		c.told = append(c.told, "show "+p.Message)
		return
	case protocol.MethodWindowLogMessage:
		c.told = append(c.told, "log "+p.Message)
		return
	case protocol.MethodProgress:
		c.told = append(c.told, p.Value.Kind)
	default:
		c.told = append(c.told, "create")
	}
	c.tokens = append(c.tokens, fmt.Sprint(p.Token))
}

// heard returns what c was told about work under way, and the progress tokens
// it named.
func (c *sessionClient) heard() (told, tokens []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.told), slices.Compact(slices.Clone(c.tokens))
}

func TestIndexProgress(t *testing.T) {
	const supported = `{"window":{"workDoneProgress":true}}`
	const (
		failed = "show golance: build index: "
		logged = "log golance: building index"
		done   = "log golance: building index: 2 type-checked, 0 resolved from cache, 0 unchanged, 0 error(s)"
	)

	for _, tt := range []struct {
		name, capabilities, createReply string
		last                            string   // the prefix of the message that ends the wait
		want                            []string // without the report of the failed build
	}{
		{name: "created then reported", capabilities: supported, last: "end", want: []string{"create", "begin", "report", "end"}},
		{name: "no work done progress", capabilities: `{}`, last: done, want: []string{logged, done}},
		{name: "a refused token", capabilities: supported, createReply: "error", last: failed, want: []string{"create"}},
		{name: "no answer to create", capabilities: supported, createReply: "none", last: failed, want: []string{"create"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := writeModule(t, map[string]string{goModName: "module example.com/p\n\ngo 1.26\n", "p.go": "package p\n"})
			// The build reports its packages and leaves no index, which the
			// server says once it has ended.
			original := indexerCommand
			t.Cleanup(func() { indexerCommand = original })
			indexerCommand = func(ctx context.Context, _ string) *exec.Cmd {
				return exec.CommandContext(ctx, "sh", "-c", `printf 'PROGRESS 1 2\nPROGRESS 2 2\nSTATS processed=2 skipped=0 errors=0 typechecked=2\n'; exit 1`)
			}

			c := newSessionClient(t)
			c.createReply = tt.createReply
			c.start(root, tt.capabilities, `null`)
			// The create request is not ordered with the messages sent beside
			// it, so the last one does not mean that all have arrived.
			var told, tokens []string
			eventually(t, "the end of the build", func() bool {
				told, tokens = c.heard()
				ended := slices.ContainsFunc(told, func(m string) bool { return strings.HasPrefix(m, tt.last) })
				told = slices.Compact(slices.DeleteFunc(told, func(m string) bool { return strings.HasPrefix(m, failed) }))
				return ended && len(told) >= len(tt.want)
			})
			if !slices.Equal(told, tt.want) {
				t.Errorf("told %q, want %q", told, tt.want)
			}
			if len(tokens) > 1 {
				t.Errorf("tokens %q, want one", tokens)
			}
		})
	}
}

// A token the client sent with its request is one it knows: it is used as it
// is, a number included, without asking for it to be created.
func TestStartProgress_ClientToken(t *testing.T) {
	s, out := newNotifyCaptureServer(t)
	s.workDoneProgress.Store(true)

	s.startProgress("golance/command", "title", protocol.Integer(7)).end("")
	written := out.String()
	if n := strings.Count(written, `"token":7`); n != 2 || strings.Contains(written, protocol.MethodWindowWorkDoneProgressCreate) {
		t.Errorf("sent %q, want a begin and an end on token 7 and no create", written)
	}
}
