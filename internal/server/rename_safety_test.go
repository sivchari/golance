package server

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/rpc"
)

// renameModule holds one package per rename hazard. «label» marks the
// identifier a case renames.
var renameModule = map[string]string{
	goModName: "module example.com/rn\n\ngo 1.26\n",
	"assigned/a.go": `package assigned

type I interface{ «i»M() }

type T struct{}

func (T) «t»M() {}

type U struct{}

func (U) «u»M() {}

type P struct{}

func (*P) M() {}

var _ I = T{}
var _ I = &P{}

func Use(i I, u U) { i.M(); u.M() }
`,
	"embed/a.go": `package embed

type I interface{ «ei»M() }

type J interface {
	I
	N()
}

type Base struct{}

func (Base) «ebase»M() {}
func (Base) N()        {}

type Outer struct{ Base }

type Wrap struct{ I }

var (
	_ I = Outer{}
	_ J = Base{}
	_ I = Wrap{}
)

func Use(j J, o Outer, w Wrap) { j.«ejm»M(); o.M(); w.M() }
`,
	"shared/a.go": `package shared

type I interface{ «si»M() }

type K interface{ M() }

type T struct{}

func (T) M() {}

type U struct{}

func (U) M() {}

var (
	_ I = T{}
	_ K = T{}
	_ K = U{}
)

func Use(i I, k K) { i.M(); k.M() }
`,
	"generic/a.go": `package generic

type G[V any] interface{ «g»Get() V }

type Box[V any] struct{ v V }

func (b Box[V]) «gbox»Get() V { return b.v }

type N struct{}

func (N) «gn»Get() int { return 0 }

var (
	_ G[string] = Box[string]{}
	_ G[int]    = N{}
)

func Use[V any](g G[V]) V { return g.Get() }

func Direct() int { return Box[int]{}.Get() + Use[int](N{}) }
`,
	"constraint/a.go": `package constraint

type Named interface{ «cn»Name() string }

type T struct{}

func (T) «ct»Name() string { return "" }

func Join[N Named](ns ...N) string { return ns[0].Name() }

var _ = Join(T{})
`,
	"asserted/a.go": `package asserted

type I interface{ «ai»M() }

type T struct{}

func (T) M() {}

func F(x any) {
	if v, ok := x.(I); ok {
		v.M()
	}
}

var _ = func() int { F(T{}); return 0 }
`,
	"std/a.go": `package std

import (
	"fmt"
	"io"
	"sort"
)

type S struct{}

func (S) «stds»String() string { return "" }

var _ fmt.Stringer = S{}

type R struct{}

func (R) «stdr»Read(p []byte) (int, error) { return 0, nil }

var _ io.Reader = R{}

type E struct{}

func (E) «stde»Error() string { return "" }

var _ error = E{}

type L []int

func (l L) Len() int           { return len(l) }
func (l L) «stdless»Less(i, j int) bool { return l[i] < l[j] }
func (l L) Swap(i, j int)      { l[i], l[j] = l[j], l[i] }

var _ = func() int { sort.Sort(L{}); return 0 }

type MS interface {
	fmt.Stringer
	Other()
}

type M struct{}

func (M) «stdm»String() string { return "" }
func (M) «stdmo»Other()        {}

var _ MS = M{}

func Use(m MS) { _ = m.«stdmsu»String(); m.Other() }

type Own interface{ «stdown»Close() error }

type C struct{}

func (C) Close() error { return nil }

var (
	_ Own       = C{}
	_ io.Closer = C{}
)
`,
	"tests/a.go": `package tests

type I interface{ «ti»M() }

func Run(i I) { i.M() }
`,
	"tests/in_test.go": `package tests

import "testing"

type fakeIn struct{}

func (fakeIn) M() {}

func TestIn(t *testing.T) { Run(fakeIn{}) }
`,
	"tests/ex_test.go": `package tests_test

import (
	"testing"

	"example.com/rn/tests"
)

type fakeEx struct{}

func (fakeEx) «tfex»M() {}

func TestEx(t *testing.T) { tests.Run(fakeEx{}) }
`,
	"spread/api/api.go": `package api

type I interface{ «pi»M() }
`,
	"spread/impl/impl.go": `package impl

type T struct{}

func (T) «pt»M() {}
`,
	"spread/wire/wire.go": `package wire

import (
	"example.com/rn/spread/api"
	"example.com/rn/spread/impl"
)

var _ api.I = impl.T{}
`,
	// lone cannot name api.I, so renaming api.I.M leaves it alone.
	"spread/lone/lone.go": `package lone

type L struct{}

func (L) M() {}
`,
	"clash/a.go": `package clash

import "strings"

var «x»x int

var y int

func F() {
	«v»v := 1
	w := 2
	_ = v + w + x + y
}

type S struct {
	«fa»A int
	B    int
}

func (S) «meth»M() {}

func G() {
	«local»local := 1
	{
		«other»other := 2
		_ = local + other
	}
}

func H() {
	outer := 1
	{
		«in»in := 2
		_ = outer + in
	}
}

func «exp»Exported() {}

type «e»E struct{}

type Holder struct{ E }

func UseE(h Holder) E { return h.E }

func «pf»P(«ps»strs string) string { return strings.ToUpper(strs) }

type Emb1 struct{ «f1»F1 int }

type Emb2 struct{ F2 int }

type Both struct {
	Emb1
	Emb2
}

func UseBoth(b Both) int { return b.F2 }

type Conv struct{ «conv»C int }

var _ = struct{ C int }(Conv{})
`,
	"clashuse/u.go": `package clashuse

import "example.com/rn/clash"

func F() { clash.Exported() }
`,
	"broken/a.go": `package broken

type I interface{ «bi»M() }

type T struct{}

func (T) M() {}

var _ I = T{}

func «bf»F() {
	undefined()
}

func G() { F() }
`,
}

// renameCase renames the identifier marked label to newName.
type renameCase struct {
	label   string
	newName string
	// refused is a fragment of the message the rename must be refused with,
	// empty if it must succeed.
	refused string
	// edits counts the occurrences a successful rename must rewrite, doc
	// comments aside.
	edits int
}

var renameCases = []renameCase{
	{label: "i", newName: "Z", edits: 6},
	{label: "t", newName: "Z", refused: "no longer assignable to interface I"},
	{label: "u", newName: "Z", edits: 2},
	{label: "ei", newName: "Z", edits: 5},
	{label: "ebase", newName: "Z", refused: "no longer assignable to interface"},
	{label: "ejm", newName: "Z", edits: 5},
	{label: "si", newName: "Z", edits: 6},
	{label: "g", newName: "Z", edits: 5},
	{label: "gbox", newName: "Z", refused: "no longer assignable to interface G"},
	{label: "gn", newName: "Z", refused: "no longer assignable to interface G"},
	{label: "cn", newName: "Z", edits: 3},
	{label: "ct", newName: "Z", refused: "no longer assignable to interface Named"},
	{label: "ai", newName: "Z", edits: 3},
	{label: "stds", newName: "Z", refused: "interface Stringer"},
	{label: "stdr", newName: "Z", refused: "interface Reader"},
	{label: "stde", newName: "Z", refused: "interface error"},
	{label: "stdless", newName: "Z", refused: "interface Interface"},
	{label: "stdm", newName: "Z", refused: "interface Stringer"},
	{label: "stdmo", newName: "Z", refused: "interface MS"},
	{label: "stdmsu", newName: "Z", refused: "standard library"},
	{label: "stdown", newName: "Z", refused: "interface Closer"},
	{label: "ti", newName: "Z", edits: 4},
	{label: "tfex", newName: "Z", refused: "no longer assignable to interface I"},
	{label: "pi", newName: "Z", edits: 2},
	{label: "pt", newName: "Z", refused: "no longer assignable to interface I"},
	{label: "x", newName: "y", refused: "y"},
	{label: "v", newName: "w", refused: "w"},
	{label: "local", newName: "other", refused: "other"},
	{label: "other", newName: "local", refused: "local"},
	{label: "in", newName: "outer", refused: "outer"},
	{label: "fa", newName: "B", refused: "B"},
	{label: "fa", newName: "M", refused: "M"},
	{label: "meth", newName: "B", refused: "B"},
	{label: "exp", newName: "exported", refused: "exported"},
	{label: "exp", newName: "func", refused: "identifier"},
	{label: "exp", newName: "_", refused: "identifier"},
	{label: "exp", newName: "1a", refused: "identifier"},
	{label: "exp", newName: "Exported", refused: "same"},
	{label: "e", newName: "Q", edits: 4},
	{label: "ps", newName: "strings", refused: "strings"},
	{label: "f1", newName: "F2", refused: "F2"},
	{label: "pf", newName: "init", refused: "init"},
	{label: "conv", newName: "D", refused: "D"},
	{label: "bi", newName: "Z", refused: "error"},
	{label: "bf", newName: "Z", refused: "error"},
}

// renameMarks strips the «label» markers from module, returning the file and
// position each one marked.
func renameMarks(module map[string]string) (files map[string]string, marks map[string]struct {
	file string
	pos  protocol.Position
}) {
	files = make(map[string]string, len(module))
	marks = map[string]struct {
		file string
		pos  protocol.Position
	}{}
	for name, text := range module {
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			for {
				before, rest, ok := strings.Cut(line, "«")
				if !ok {
					break
				}
				label, after, _ := strings.Cut(rest, "»")
				pos, _ := overlay.UTF16PositionForByteOffset([]byte(before), len(before))
				marks[label] = struct {
					file string
					pos  protocol.Position
				}{name, protocol.Position{Line: uint32(i), Character: pos.Character}}
				line = before + after
			}
			lines[i] = line
		}
		files[name] = strings.Join(lines, "\n")
	}
	return files, marks
}

// vetRenamed applies edit to a copy of the module at root and fails t unless
// go vet accepts it.
func vetRenamed(t *testing.T, root string, edit *protocol.WorkspaceEdit) {
	t.Helper()
	renamed := t.TempDir()
	if err := os.CopyFS(renamed, os.DirFS(root)); err != nil {
		t.Fatalf("copy module: %v", err)
	}
	var dirs []string
	for u, edits := range edit.Changes {
		rel, err := filepath.Rel(root, u.FsPath())
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("rename edits %s, outside the workspace", u.FsPath())
		}
		writeModuleFile(t, renamed, filepath.ToSlash(rel), applyTextEdits(t, mustReadFile(t, u.FsPath()), edits))
		dirs = append(dirs, "./"+filepath.ToSlash(filepath.Dir(rel))+"/...")
	}
	slices.Sort(dirs)
	cmd := exec.Command("go", append([]string{"vet"}, slices.Compact(dirs)...)...) //nolint:gosec // fixture packages
	cmd.Dir = renamed
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("go vet after renaming: %v\n%s", err, out)
	}
}

func renameAt(t *testing.T, s *Server, file string, pos protocol.Position, newName string) (*protocol.WorkspaceEdit, error) {
	t.Helper()
	result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
		NewName: newName,
	}))
	edit, _ := result.(*protocol.WorkspaceEdit)
	return edit, err
}

// TestRename_NeverBreaksTheBuild asserts that a rename either edits everything
// the change needs or is refused with the reason.
func TestRename_NeverBreaksTheBuild(t *testing.T) {
	module, marks := renameMarks(renameModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range renameCases {
		t.Run(tt.label+"_"+tt.newName, func(t *testing.T) {
			mark, ok := marks[tt.label]
			if !ok {
				t.Fatalf("no mark %q", tt.label)
			}
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused != "" {
				checkRefused(t, edit, err, tt.refused)
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			if count := countCodeEdits(t, edit); count != tt.edits {
				t.Errorf("rename edits %d occurrences, want %d", count, tt.edits)
			}
			vetRenamed(t, root, edit)
		})
	}
}

// checkRefused fails t unless err refuses the rename mentioning want.
func checkRefused(t *testing.T, edit *protocol.WorkspaceEdit, err error, want string) {
	t.Helper()
	var refusal *rpc.Error
	if errors.As(err, &refusal) && strings.Contains(refusal.Message, want) {
		return
	}
	var changed []uri.URI
	if edit != nil {
		changed = slices.Collect(maps.Keys(edit.Changes))
	}
	t.Errorf("rename = %v, edits of %v; want a refusal mentioning %q", err, changed, want)
}

// countCodeEdits counts edit's edits outside comments.
func countCodeEdits(t *testing.T, edit *protocol.WorkspaceEdit) int {
	t.Helper()
	count := 0
	for u, edits := range edit.Changes {
		text := string(mustReadFile(t, u.FsPath()))
		for _, e := range edits {
			if !insideComment(text, e.Range) {
				count++
			}
		}
	}
	return count
}

// insideComment reports whether r starts after a line comment marker.
func insideComment(text string, r protocol.Range) bool {
	lines := strings.Split(text, "\n")
	line := lines[r.Start.Line]
	i := strings.Index(line, "//")
	return i >= 0 && int(r.Start.Character) > i
}
