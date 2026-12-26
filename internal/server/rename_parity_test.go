package server

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// docModule declares, each independently of the others, one symbol per way a
// doc comment can mention what it documents.
var docModule = map[string]string{
	"go.mod": "module example.com/renamedoc\n\ngo 1.23\n",
	"doccase/doccase.go": `package doccase

// GenericBox holds a value of type T -- the motivating case: a generic
// type's own doc comment, gopls's rename rewrites it exactly like a
// non-generic one.
type «GenericBox»GenericBox[T any] struct {
	Value T
}

// LateMention docs don't open with the type's own name: this sentence
// mentions LateMention only here, mid-sentence, not as the first word.
type «LateMention»LateMention struct{}

// MultiOccur is documented across several lines.
//
// MultiOccur is mentioned again here, and once more: MultiOccur.
type «MultiOccur»MultiOccur struct{}

/* BlockDocType is documented via a block comment mentioning BlockDocType twice: BlockDocType. */
type «BlockDocType»BlockDocType struct{}

type «NoDocType»NoDocType struct{}

// PlainMethodHolder is PlainMethod's receiver.
type PlainMethodHolder struct{}

// PlainMethod does something plain.
func (h PlainMethodHolder) «PlainMethod»PlainMethod() int { return 0 }

// QualMethodHolder is QualMethod's receiver.
type QualMethodHolder struct{}

// QualMethodHolder.QualMethod does something receiver-qualified.
func (h QualMethodHolder) «QualMethod»QualMethod() int { return 0 }

// StarQualMethodHolder is StarQualMethod's receiver.
type StarQualMethodHolder struct{}

// (*StarQualMethodHolder).StarQualMethod does something star-qualified.
func (h *StarQualMethodHolder) «StarQualMethod»StarQualMethod() int { return 0 }

// UnrelatedHelper is unrelated but mentions UnrelatedTarget in passing: an
// UnrelatedTarget-like helper.
type UnrelatedHelper struct{}

// UnrelatedTarget holds a value used by SubUnrelatedTarget and
// UnrelatedTargets elsewhere -- neither of which is a whole-word match.
type «UnrelatedTarget»UnrelatedTarget struct{}
`,
}

// embedModule embeds a type both within its own package and across one, each
// referred to by the promoted field's name, beside a field that only shares
// that name.
var embedModule = map[string]string{
	"go.mod": "module example.com/renameembed\n\ngo 1.23\n",
	"box/box.go": `package box

type «box»Box struct {
	Value int
}

// Wrapper embeds Box within the box package itself.
type Wrapper struct {
	Box
	Label string
}

func NewWrapper() Wrapper {
	return Wrapper{Box: Box{Value: 1}, Label: "w"}
}
`,
	"container/container.go": `package container

import "example.com/renameembed/box"

// Container embeds box.Box across a package boundary.
type Container struct {
	box.Box
	Name string
}

func New() Container {
	return Container{Box: box.Box{Value: 7}, Name: "x"}
}

func Get(c Container) int {
	return c.Box.Value
}

// Other has a field that happens to share Box's name but is not an
// embedding: a plain string field, unrelated to box.Box.
type Other struct {
	Box string
}

func NewOther() Other {
	return Other{Box: "not the type"}
}
`,
}

// renamedCopy renames the identifier marked label of module to newName and
// returns the root of a copy with the edits applied.
func renamedCopy(t *testing.T, module map[string]string, label, newName string) string {
	t.Helper()
	files, marks := renameMarks(module)
	s, paths := newIndexedServerOver(t, files)
	mark := marks[label]
	edit, err := renameAt(t, s, paths[mark.file], mark.pos, newName)
	if err != nil || edit == nil {
		t.Fatalf("rename %s = %v, %v; want edits", label, edit, err)
	}
	return applyRename(t, filepath.Dir(paths[goModName]), edit)
}

// assertSameAsGopls fails t unless gopls, renaming the identifier marked
// label of module to newName, leaves every file as renamed has it.
func assertSameAsGopls(t *testing.T, module map[string]string, label, newName, renamed string) {
	t.Helper()
	requireGopls(t)
	files, marks := renameMarks(module)
	dir := t.TempDir()
	for name, text := range files {
		writeModuleFile(t, dir, name, text)
	}
	mark := marks[label]
	// The marked lines are ASCII, so the column counts bytes too.
	position := mark.file + ":" + strconv.Itoa(int(mark.pos.Line)+1) + ":" + strconv.Itoa(int(mark.pos.Character)+1)
	cmd := exec.Command("gopls", "rename", "-w", position, newName) //nolint:gosec // fixture positions
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), goplsCacheEnv(t.TempDir())...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gopls rename: %v\n%s", err, out)
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		got := mustReadFile(t, filepath.Join(renamed, filepath.FromSlash(name)))
		want := mustReadFile(t, filepath.Join(dir, filepath.FromSlash(name)))
		if !bytes.Equal(got, want) {
			t.Errorf("%s after renaming:\n%s\ngopls:\n%s", name, got, want)
		}
	}
}

func vetModule(t *testing.T, root string) {
	t.Helper()
	cmd := exec.Command("go", "vet", "./...")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("go vet after renaming: %v\n%s", err, out)
	}
}

func TestRename_DocComment_MatchesGopls(t *testing.T) {
	requireGopls(t)
	for _, tt := range []struct {
		name, label, newName string
	}{
		{"generic type, doc starts with its own name", "GenericBox", "ContainerBox"},
		{"doc does not start with the renamed name", "LateMention", "EarlyMention"},
		{"name mentioned only on a later line", "MultiOccur", "Combined"},
		{"block comment doc", "BlockDocType", "ChunkType"},
		{"no doc comment", "NoDocType", "RenamedDocless"},
		{"method doc starts with the plain method name", "PlainMethod", "PlainMethodRenamed"},
		{"method doc uses the Recv.Method form", "QualMethod", "QualMethodRenamed"},
		{"method doc uses the (*Recv).Method form", "StarQualMethod", "StarQualMethodRenamed"},
		{"unrelated words and substrings stay", "UnrelatedTarget", "UnrelatedRenamed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			renamed := renamedCopy(t, docModule, tt.label, tt.newName)
			vetModule(t, renamed)
			assertSameAsGopls(t, docModule, tt.label, tt.newName, renamed)
		})
	}
}

// TestRename_DocComment_NeverTouchesUnrelatedWord needs no gopls: only the
// renamed declaration's own doc comment changes, and only whole words of it.
func TestRename_DocComment_NeverTouchesUnrelatedWord(t *testing.T) {
	renamed := renamedCopy(t, docModule, "UnrelatedTarget", "UnrelatedRenamed")
	content := string(mustReadFile(t, filepath.Join(renamed, "doccase", "doccase.go")))
	for _, want := range []string{
		"// UnrelatedHelper is unrelated but mentions UnrelatedTarget in passing: an\n// UnrelatedTarget-like helper.",
		"// UnrelatedRenamed holds a value used by SubUnrelatedTarget and\n// UnrelatedTargets elsewhere -- neither of which is a whole-word match.",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("renamed file lacks %q:\n%s", want, content)
		}
	}
}

func TestRename_EmbeddedTypeRenamesPromotedFieldKeys(t *testing.T) {
	renamed := renamedCopy(t, embedModule, "box", "RenamedBox")
	for name, wants := range map[string][]string{
		"box/box.go": {"type RenamedBox struct", "\tRenamedBox\n\tLabel", "Wrapper{RenamedBox: RenamedBox{Value: 1}"},
		"container/container.go": {
			"box.RenamedBox\n\tName", "Container{RenamedBox: box.RenamedBox{Value: 7}", "c.RenamedBox.Value",
			// The field that only shares the name.
			"\tBox string", "Other{Box: \"not the type\"}",
		},
	} {
		content := string(mustReadFile(t, filepath.Join(renamed, filepath.FromSlash(name))))
		for _, want := range wants {
			if !strings.Contains(content, want) {
				t.Errorf("%s lacks %q:\n%s", name, want, content)
			}
		}
	}
	vetModule(t, renamed)
}

func TestRename_EmbeddedTypeMatchesGopls(t *testing.T) {
	requireGopls(t)
	renamed := renamedCopy(t, embedModule, "box", "RenamedBox")
	assertSameAsGopls(t, embedModule, "box", "RenamedBox", renamed)
}

// TestRename_EditsEveryReferenceAcrossFiles renames over the module
// internal/xref's tests share, whose uses reach dependents and an in-package
// test.
func TestRename_EditsEveryReferenceAcrossFiles(t *testing.T) {
	root := os.DirFS(filepath.Join("..", "xref", "testdata", "module"))
	module := make(map[string]string)
	err := fs.WalkDir(root, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(root, name)
		module[name] = string(data)
		return err
	})
	if err != nil {
		t.Fatalf("read the module: %v", err)
	}
	module["impl/impl.go"] = strings.Replace(module["impl/impl.go"], "type Person", "type «person»Person", 1)
	files, marks := renameMarks(module)
	s, paths := newIndexedServerOver(t, files)
	mark := marks["person"]
	edit, err := renameAt(t, s, paths[mark.file], mark.pos, "Human")
	if err != nil || edit == nil {
		t.Fatalf("rename = %v, %v; want edits", edit, err)
	}

	got := make(map[string]int)
	for u, edits := range edit.Changes {
		rel, err := filepath.Rel(filepath.Dir(paths[goModName]), u.FsPath())
		if err != nil {
			t.Fatalf("relative path of %s: %v", u.FsPath(), err)
		}
		got[filepath.ToSlash(rel)] = len(edits)
	}
	// impl.go has its doc comment's mention too.
	want := map[string]int{"impl/impl.go": 5, "user/user.go": 2, "user2/user2.go": 1, "inpkgtest/inpkgtest_test.go": 2}
	if !maps.Equal(got, want) {
		t.Errorf("rename edits %v, want %v", got, want)
	}
}

func TestHandleRename_Canceled(t *testing.T) {
	files, marks := renameMarks(embedModule)
	s, paths := newIndexedServerOver(t, files)
	mark := marks["box"]

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.handleRename(ctx, mustMarshal(t, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[mark.file])},
			Position:     mark.pos,
		},
		NewName: "RenamedBox",
	}))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("rename with a canceled context: error = %v, want context.Canceled", err)
	}
}
