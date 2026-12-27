package server

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/filestat"
)

var freshModule = map[string]string{
	goModName:    "module example.com/fresh\n\ngo 1.26\n",
	"main.go":    "package main\n\nimport \"example.com/fresh/lib\"\n\nfunc main() {\n\tgreet()\n\tlib.Hi()\n}\n",
	"other.go":   "package main\n\n// greet says one.\nfunc greet() {}\n",
	"lib/lib.go": "package lib\n\n// Hi says one.\nfunc Hi() {}\n",
}

const greetTwo = "package main\n\n// greet says two.\nfunc greet() {}\n"

type freshSession struct {
	*sessionClient
	root string
}

// newFreshSession opens main.go of freshModule in a session with
// capabilities, whose file cache asks the file system again after recheck, and
// waits until a hover over main.go's call is answered.
func newFreshSession(t *testing.T, capabilities string, recheck time.Duration) *freshSession {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, freshModule)
	prebuildIndex(t, root)

	c := &freshSession{sessionClient: newSessionClient(t), root: root}
	c.s.files = c.s.newFileCache(filestat.WithRecheck(recheck))
	c.s.moduleVersions.Stat = c.s.files.Stat
	c.start(root, capabilities, `null`)
	if strings.Contains(capabilities, "didChangeWatchedFiles") {
		eventually(t, "the watchers to be registered", c.s.files.Watching)
	}
	c.open(c.path("main.go"))
	eventually(t, "the first hover", func() bool { return strings.Contains(c.hoverGreet(), "says one") })
	return c
}

const watching = `{"workspace":{"didChangeWatchedFiles":{"dynamicRegistration":true}}}`

func (c *freshSession) path(name string) string { return filepath.Join(c.root, name) }

func (c *freshSession) write(name, content string) {
	c.t.Helper()
	if err := os.WriteFile(c.path(name), []byte(content), 0o600); err != nil {
		c.t.Fatalf("write %s: %v", name, err)
	}
}

func (c *freshSession) report(name string, kind protocol.FileChangeType) {
	c.notify(protocol.MethodWorkspaceDidChangeWatchedFiles,
		fmt.Sprintf(`{"changes":[{"uri":%q,"type":%d}]}`, uri.File(c.path(name)), kind))
}

// hoverGreet is what hovering over main.go's call of greet says.
func (c *freshSession) hoverGreet() string {
	c.t.Helper()
	return c.hover(5, 2)
}

// hoverHi is what hovering over main.go's call into lib says.
func (c *freshSession) hoverHi() string {
	c.t.Helper()
	return c.hover(6, 6)
}

func (c *freshSession) hover(line, character int) string {
	c.t.Helper()
	return string(c.call(protocol.MethodTextDocumentHover, fmt.Sprintf(
		`{"textDocument":{"uri":%q},"position":{"line":%d,"character":%d}}`, uri.File(c.path("main.go")), line, character)))
}

// A change the client reports shows in the next answer, however long the
// file cache would otherwise trust what it saw.
func TestFreshness_ReportedChange(t *testing.T) {
	tests := []struct {
		name   string
		change func(c *freshSession)
		want   func(hover string) bool
		// eventually is set where the answer waits for the graph to reload.
		eventually bool
	}{
		{
			name: "a file changed",
			change: func(c *freshSession) {
				c.write("other.go", greetTwo)
				c.report("other.go", protocol.FileChangeTypeChanged)
			},
			want: func(h string) bool { return strings.Contains(h, "says two") },
		},
		{
			name: "a build constraint added",
			change: func(c *freshSession) {
				c.write("other.go", "//go:build never\n\n"+freshModule["other.go"])
				c.report("other.go", protocol.FileChangeTypeChanged)
			},
			want:       func(h string) bool { return !strings.Contains(h, "says one") },
			eventually: true,
		},
		{
			name: "a file removed",
			change: func(c *freshSession) {
				if err := os.Remove(c.path("other.go")); err != nil {
					c.t.Fatalf("remove: %v", err)
				}
				c.report("other.go", protocol.FileChangeTypeDeleted)
			},
			want:       func(h string) bool { return !strings.Contains(h, "says one") },
			eventually: true,
		},
		{
			name: "a file added",
			change: func(c *freshSession) {
				c.write("other.go", "package main\n")
				c.write("added.go", greetTwo)
				c.report("other.go", protocol.FileChangeTypeChanged)
				c.report("added.go", protocol.FileChangeTypeCreated)
			},
			want:       func(h string) bool { return strings.Contains(h, "says two") },
			eventually: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFreshSession(t, watching, time.Hour)
			tt.change(c)
			if tt.eventually {
				eventually(t, "the change to show", func() bool { return tt.want(c.hoverGreet()) })
				return
			}
			if got := c.hoverGreet(); !tt.want(got) {
				t.Errorf("hover = %s", got)
			}
		})
	}
}

// So does a change to the file that declares an imported name, read for its
// documentation.
func TestFreshness_ReportedChangeOfADeclaringFile(t *testing.T) {
	c := newFreshSession(t, watching, time.Hour)
	eventually(t, "lib's documentation", func() bool { return strings.Contains(c.hoverHi(), "Hi says one") })
	c.write("lib/lib.go", "package lib\n\n// Hi says two.\nfunc Hi() {}\n")
	if got := c.hoverHi(); !strings.Contains(got, "Hi says one") {
		t.Errorf("hover before the report = %s, want the remembered file", got)
	}
	c.report("lib/lib.go", protocol.FileChangeTypeChanged)
	eventually(t, "lib's new documentation", func() bool { return strings.Contains(c.hoverHi(), "Hi says two") })
}

// What the editor does with a document shows at once, reported by a watcher
// or not.
func TestFreshness_DocumentEvents(t *testing.T) {
	open := func(c *freshSession) {
		c.open(c.path("other.go"))
	}
	edit := func(c *freshSession) {
		c.change(c.path("other.go"), 2, greetTwo)
	}
	save := func(c *freshSession) { c.save(c.path("other.go"), greetTwo) }
	closeIt := func(c *freshSession) { c.closeFile(c.path("other.go")) }
	tests := []struct {
		name  string
		steps []func(c *freshSession)
		want  string
	}{
		{name: "an unsaved edit", steps: []func(*freshSession){open, edit}, want: "says two"},
		{name: "closed without saving", steps: []func(*freshSession){open, edit, closeIt}, want: "says one"},
		{name: "saved", steps: []func(*freshSession){open, edit, save}, want: "says two"},
		{name: "saved and closed", steps: []func(*freshSession){open, edit, save, closeIt}, want: "says two"},
		{name: "changed on disk, then opened and closed", steps: []func(*freshSession){
			func(c *freshSession) { c.write("other.go", greetTwo) }, open, closeIt,
		}, want: "says two"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFreshSession(t, watching, time.Hour)
			for _, step := range tt.steps {
				step(c)
				c.hoverGreet()
			}
			// A request about one document does not wait for what was told
			// of another to be applied.
			eventually(t, "a hover that "+tt.want, func() bool { return strings.Contains(c.hoverGreet(), tt.want) })
		})
	}
}

// A client that watches is not asked about on every request: what it has not
// reported is answered from memory, until a check behind an answer finds it.
func TestFreshness_UnreportedChange(t *testing.T) {
	t.Run("remembered until checked", func(t *testing.T) {
		c := newFreshSession(t, watching, time.Hour)
		c.write("other.go", greetTwo)
		if got := c.hoverGreet(); !strings.Contains(got, "says one") {
			t.Errorf("hover = %s, want the remembered file", got)
		}
	})
	t.Run("found by a check", func(t *testing.T) {
		c := newFreshSession(t, watching, 10*time.Millisecond)
		c.write("other.go", greetTwo)
		eventually(t, "the change to be found", func() bool { return strings.Contains(c.hoverGreet(), "says two") })
	})
	t.Run("a new file found by a check", func(t *testing.T) {
		c := newFreshSession(t, watching, 10*time.Millisecond)
		c.write("other.go", "package main\n")
		c.write("added.go", greetTwo)
		eventually(t, "the new file to be found", func() bool { return strings.Contains(c.hoverGreet(), "says two") })
	})
	t.Run("diagnostics follow what a check found", func(t *testing.T) {
		c := newFreshSession(t, watching, 10*time.Millisecond)
		c.awaitClean(c.path("main.go"))
		c.write("other.go", "package main\n\nfunc greet(int) {}\n")
		eventually(t, "a diagnostic for the call", func() bool {
			c.hoverGreet() // the request behind which the check runs
			messages, _ := c.published(c.path("main.go"))
			return slices.ContainsFunc(messages, func(m string) bool { return strings.Contains(m, "not enough arguments") })
		})
	})
	t.Run("a client that does not watch", func(t *testing.T) {
		c := newFreshSession(t, `{}`, time.Hour)
		c.write("other.go", greetTwo)
		if got := c.hoverGreet(); !strings.Contains(got, "says two") {
			t.Errorf("hover = %s, want the file as it is", got)
		}
	})
}
