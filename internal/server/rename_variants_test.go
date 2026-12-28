package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rpc"
)

// variantModule has names that build constraints, test files and the less
// common declaration forms resolve in more than one way. «label» marks the
// identifier a case renames.
var variantModule = map[string]string{
	goModName: "module example.com/rv\n\ngo 1.26\n",
	// The two platform files declare the same names, one of them excluded
	// wherever the test runs.
	"plat/plat.go":         "package plat\n\nfunc Use() int {\n\tvar o opener\n\to.«method»close()\n\treturn «open»open() + shared\n}\n\nvar «shared»shared = 1\n",
	"plat/open_linux.go":   "package plat\n\ntype opener struct{}\n\nfunc (opener) close() {}\n\nfunc «openlinux»open() int { return shared }\n",
	"plat/open_darwin.go":  "package plat\n\ntype opener struct{}\n\nfunc (opener) close() {}\n\nfunc open() int { return shared }\n",
	"plat/open_windows.go": "package plat\n\ntype opener struct{}\n\nfunc (opener) close() {}\n\nfunc «openwindows»open() int { return shared }\n",
	// A tagged test file uses a name of the package under another
	// configuration.
	"tagged/tagged.go":   "package tagged\n\nfunc «tagged»Helper() {}\n",
	"tagged/e2e_test.go": "//go:build e2e\n\npackage tagged_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/rv/tagged\"\n)\n\nfunc TestE2E(t *testing.T) { tagged.«e2ehelper»Helper() }\n",
	// export_test.go declares a method that hides a promoted one.
	"hide/hide.go":        "package hide\n\ntype Base struct{}\n\nfunc (Base) «hidden»M() {}\n\ntype T struct{ Base }\n\nfunc Use(t T) { t.M() }\n",
	"hide/export_test.go": "package hide\n\nfunc (T) M() {}\n",
	// Names that something the type checker does not see refers to.
	"outside/outside.go": "package outside\n\nimport _ \"unsafe\"\n\n//go:linkname now time.Now\nfunc «linked»now()\n\nfunc «asm»add(a, b int) int\n\nfunc Use() int { return add(1, 2) }\n",
	"asmcall/asmcall.go": "package asmcall\n\nfunc «called»called() {}\n\nfunc trampoline()\n",
	"asmcall/layout.go": `package asmcall

type «frame»frame struct{ «slot»slot, «spare»spare int }

const «width»width = 8

var _ = frame{slot: width}
`,
	// The go_asm.h names of a type, one of its fields and a constant.
	"asmcall/asmcall_arm64.s": "#include \"go_asm.h\"\n\nTEXT ·trampoline(SB),0,$0\n\tCALL ·called(SB)\n\tMOVD $frame__size, R0\n\tMOVD $frame_slot, R0\n\tMOVD $const_width, R0\n\tRET\n",
	"asmcall/asmcall_amd64.s": "#include \"go_asm.h\"\n\nTEXT ·trampoline(SB),0,$0\n\tCALL ·called(SB)\n\tMOVQ $frame__size, AX\n\tMOVQ $frame_slot, AX\n\tMOVQ $const_width, AX\n\tRET\n",
	// A generator is a program of its own, whose names are not the command's.
	"gen/main.go": "package main\n\nfunc «kept»version() string { return \"1\" }\n\nfunc main() { println(version()) }\n",
	"gen/gen.go":  "//go:build ignore\n\npackage main\n\nfunc «generated»version() string { return \"gen\" }\n\nfunc main() { println(version()) }\n",
	// An exported name of a generator is none its directory's importers call.
	"tool/tool.go":    "package tool\n\nfunc Table() int { return 1 }\n",
	"tool/gen.go":     "//go:build ignore\n\npackage main\n\nfunc «mktable»Table() int { return 2 }\n\nfunc main() { println(Table()) }\n",
	"tool/use/use.go": "package use\n\nimport \"example.com/rv/tool\"\n\nvar V = tool.Table()\n",
	// The excluded file of an earlier package has zed checked again, for
	// another platform, before zed's own units.
	"early/early.go":         "package early\n",
	"early/early_windows.go": "package early\n\nimport \"example.com/rv/zed\"\n\nfunc Use(s zed.S) { s.Run() }\n",
	"zed/zed.go":             "package zed\n\ntype S struct{ Name int }\n\nfunc (S) «collide»Run() {}\n",
	// A command's own external test is the one package that can import it.
	"app/main.go":      "package main\n\nfunc «command»Run() int { return 1 }\n\nfunc main() { println(Run()) }\n",
	"app/main_test.go": "package main_test\n\nimport (\n\t\"testing\"\n\n\tm \"example.com/rv/app\"\n)\n\nfunc TestRun(t *testing.T) { m.Run() }\n",
	"forms/forms.go": `package forms

type S struct{ n int }

func («recv»s S) A() int { return s.n }
func (s S) B() int       { return s.n }

func Switch(x any) int {
	switch «sym»v := x.(type) {
	case int:
		return v
	case string:
		return len(v)
	}
	return 0
}

func Label() {
«label»outer:
	for {
		break outer
	}
}

type Inner struct{ N int }

type Outer struct{ *Inner }

func Embedded(o Outer) int { return o.«emb»Inner.N }

type List[«tparam»E any] struct{ items []E }

func (l List[E]) First() E { return l.items[0] }

func «generic»Map[T any](in []T, f func(T) T) []T {
	for i := range in {
		in[i] = f(in[i])
	}
	return in
}

var _ = Map[int](nil, nil)
`,
}

func TestRename_Variants(t *testing.T) {
	module, marks := renameMarks(variantModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label, newName string
		refused        string
		// want are fragments the renamed files must contain.
		want map[string][]string
		// platforms are GOOS values the renamed module must also vet on.
		platforms []string
	}{
		{
			label: "open", newName: "openFile", platforms: []string{"linux", "darwin", "windows"},
			want: map[string][]string{"plat/open_linux.go": {"func openFile()"}, "plat/open_darwin.go": {"func openFile()"}, "plat/open_windows.go": {"func openFile()"}},
		},
		{
			label: "method", newName: "shut", platforms: []string{"linux", "darwin", "windows"},
			want: map[string][]string{"plat/open_linux.go": {"func (opener) shut()"}, "plat/plat.go": {"o.shut()"}},
		},
		{
			label: "shared", newName: "common", platforms: []string{"linux", "darwin", "windows"},
			want: map[string][]string{"plat/open_linux.go": {"return common"}, "plat/open_windows.go": {"return common"}},
		},
		{
			label: "tagged", newName: "Assist",
			want: map[string][]string{"tagged/e2e_test.go": {"tagged.Assist()"}},
		},
		{
			// Renaming the promoted method alone would leave the call in the
			// test build naming nothing.
			label: "hidden", newName: "Z",
			want: map[string][]string{"hide/export_test.go": {"func (T) Z()"}, "hide/hide.go": {"func (Base) Z()", "t.Z()"}},
		},
		{label: "kept", newName: "release", want: map[string][]string{"gen/main.go": {"func release()", "println(release())"}, "gen/gen.go": {"func version()"}}},
		{label: "generated", newName: "release", want: map[string][]string{"gen/gen.go": {"func release()", "println(release())"}, "gen/main.go": {"func version()"}}},
		{label: "mktable", newName: "Rows", want: map[string][]string{"tool/gen.go": {"func Rows()", "println(Rows())"}, "tool/use/use.go": {"tool.Table()"}}},
		{label: "command", newName: "Start", want: map[string][]string{"app/main.go": {"func Start()", "println(Start())"}, "app/main_test.go": {"m.Start()"}}},
		{label: "collide", newName: "Name", refused: "would not compile"},
		{label: "recv", newName: "self", want: map[string][]string{"forms/forms.go": {"func (self S) A() int { return self.n }", "func (self S) B()"}}},
		{label: "sym", newName: "w", want: map[string][]string{"forms/forms.go": {"switch w := x.(type)", "return w\n", "len(w)"}}},
		{label: "label", newName: "loop", want: map[string][]string{"forms/forms.go": {"loop:\n", "break loop"}}},
		{label: "emb", newName: "Core", want: map[string][]string{"forms/forms.go": {"type Core struct", "*Core }", "o.Core.N"}}},
		{label: "tparam", newName: "V", want: map[string][]string{"forms/forms.go": {"type List[V any] struct{ items []V }"}}},
		{label: "generic", newName: "Apply", want: map[string][]string{"forms/forms.go": {"func Apply[T any]", "Apply[int](nil, nil)"}}},
		{label: "generic", newName: "Label", refused: "Label"},
		{label: "linked", newName: "clock", refused: "go:linkname"},
		{label: "asm", newName: "sum", refused: "implemented outside Go"},
		{label: "called", newName: "invoked", refused: "refers to it by name"},
		{label: "frame", newName: "record", refused: "refers to it by name"},
		{label: "slot", newName: "cell", refused: "refers to it by name"},
		{label: "width", newName: "breadth", refused: "refers to it by name"},
		// Assembly names nothing of this one.
		{label: "spare", newName: "extra", want: map[string][]string{"asmcall/layout.go": {"slot, extra int"}}},
	} {
		t.Run(tt.label+"_"+tt.newName, func(t *testing.T) {
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused != "" {
				var refusal *rpc.Error
				if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, tt.refused) {
					t.Errorf("rename = %v; want a refusal mentioning %q", err, tt.refused)
				}
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			renamed := applyRename(t, root, edit)
			for name, fragments := range tt.want {
				got := string(mustReadFile(t, filepath.Join(renamed, name)))
				for _, f := range fragments {
					if !strings.Contains(got, f) {
						t.Errorf("%s after renaming lacks %q:\n%s", name, f, got)
					}
				}
			}
			platforms := tt.platforms
			if platforms == nil {
				platforms = []string{runtime.GOOS}
			}
			vetAll(t, renamed, "./"+filepath.ToSlash(filepath.Dir(mark.file)), platforms)
		})
	}
}

// applyRename returns a copy of the module at root with edit applied.
func applyRename(t *testing.T, root string, edit *protocol.WorkspaceEdit) string {
	t.Helper()
	renamed := t.TempDir()
	if err := os.CopyFS(renamed, os.DirFS(root)); err != nil {
		t.Fatalf("copy module: %v", err)
	}
	for u, edits := range edit.Changes {
		rel, err := filepath.Rel(root, u.FsPath())
		if err != nil {
			t.Fatalf("relative path of %s: %v", u.FsPath(), err)
		}
		writeModuleFile(t, renamed, filepath.ToSlash(rel), applyTextEdits(t, mustReadFile(t, u.FsPath()), edits))
	}
	return renamed
}

// vetAll vets the package in dir of the module at root for each platform,
// with and without the e2e tag.
func vetAll(t *testing.T, root, dir string, platforms []string) {
	t.Helper()
	for _, goos := range platforms {
		for _, tags := range []string{"", "e2e"} {
			if out, err := vetFor(root, goos, tags, dir); err != nil {
				t.Errorf("go vet (GOOS=%s tags=%q) after renaming: %v\n%s", goos, tags, err, out)
			}
		}
	}
}

// vetFor runs go vet on the package in dir of the module at root for goos
// with the build tags.
func vetFor(root, goos, tags, dir string) ([]byte, error) {
	cmd := exec.Command("go", "vet", "-tags="+tags, dir) //nolint:gosec // fixture packages
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=0")
	return cmd.CombinedOutput()
}

// TestReferences_ExcludedFile asserts that a query in a file build
// constraints exclude is answered, although the index has nothing of it.
func TestReferences_ExcludedFile(t *testing.T) {
	module, marks := renameMarks(variantModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label string
		want  []string // file:line
	}{
		{"openwindows", []string{"plat/open_windows.go:7", "plat/plat.go:6"}},
		{"e2ehelper", []string{"tagged/e2e_test.go:11", "tagged/tagged.go:3"}},
		{"generated", []string{"gen/gen.go:5", "gen/gen.go:7"}},
	} {
		t.Run(tt.label, func(t *testing.T) {
			mark := marks[tt.label]
			position := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[mark.file])},
				Position:     mark.pos,
			}
			result, err := s.handleReferences(context.Background(), mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: position,
				Context:                    protocol.ReferenceContext{IncludeDeclaration: true},
			}))
			if err != nil {
				t.Fatalf("references: %v", err)
			}
			locs, ok := result.(protocol.LocationSlice)
			if !ok {
				t.Fatalf("references result type = %T", result)
			}
			var got []string
			for _, l := range locs {
				rel, err := filepath.Rel(root, l.URI.FsPath())
				if err != nil {
					t.Fatalf("relative path: %v", err)
				}
				got = append(got, fmt.Sprintf("%s:%d", filepath.ToSlash(rel), l.Range.Start.Line+1))
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("references = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("incoming calls", func(t *testing.T) {
		mark := marks["openwindows"]
		items, err := s.handlePrepareCallHierarchy(context.Background(), mustMarshal(t, &protocol.CallHierarchyPrepareParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[mark.file])},
				Position:     mark.pos,
			},
		}))
		if err != nil {
			t.Fatalf("prepareCallHierarchy: %v", err)
		}
		prepared, ok := items.([]protocol.CallHierarchyItem)
		if !ok || len(prepared) != 1 {
			t.Fatalf("prepareCallHierarchy = %#v, want one item", items)
		}
		result, err := s.handleIncomingCalls(context.Background(), mustMarshal(t, &protocol.CallHierarchyIncomingCallsParams{Item: prepared[0]}))
		if err != nil {
			t.Fatalf("incomingCalls: %v", err)
		}
		calls, ok := result.([]protocol.CallHierarchyIncomingCall)
		if !ok || len(calls) != 1 || calls[0].From.Name != "Use" || len(calls[0].FromRanges) != 1 {
			t.Errorf("incomingCalls = %#v, want one call from Use", result)
		}
	})
}
