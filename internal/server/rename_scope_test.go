package server

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rpc"
)

// scopeModule holds renames whose effect reaches code that does not name what
// is renamed, and renames that concern less than every dependent.
var scopeModule = map[string]string{
	"go.mod": "module example.com/scope\n\ngo 1.25\n",

	// Embedding under a new name hides what was promoted by that name.
	"base/base.go": "package base\n\ntype «tee»Tee struct{}\n",
	"wrap/wrap.go": `package wrap

import "example.com/scope/base"

type S struct{}

func (S) Uhu() {}

type X struct {
	base.Tee
	S
}

type I interface{ Uhu() }
`,
	"far/far.go": "package far\n\nimport \"example.com/scope/wrap\"\n\nvar _ wrap.I = wrap.X{}\n",

	// A second struct type of the same fields is convertible to the first.
	"conv/conv.go": `package conv

type A struct{ «count»count int }

type B struct{ count int }

func NewB() B { return B{} }
`,
	"convuse/use.go": "package convuse\n\nimport \"example.com/scope/conv\"\n\nvar _ = conv.A(conv.NewB())\n",

	// An unexported method an interface requires, met through embedding in
	// another package.
	"mark/mark.go": `package mark

type I interface{ mark() }

type T struct{}

func (T) «mark»mark() {}

func Use(I) {}
`,
	"markuse/use.go": "package markuse\n\nimport \"example.com/scope/mark\"\n\ntype X struct{ mark.T }\n\nfunc G() { mark.Use(X{}) }\n",

	// Unexported members that concern their own package only.
	"own/own.go": `package own

type S struct{ «secret»secret int }

func (s S) «helper»helper() int { return s.secret }

func (S) «pulled»pulled() {}

func «lonely»lonely() {}

type «ptr»ptr struct{}

func (*ptr) reached() {}

func Get(s S) int { return s.helper() }
`,
	"ownpull/pull.go": "package ownpull\n\nimport (\n\t\"example.com/scope/own\"\n\t_ \"unsafe\"\n)\n\n//go:linkname pulled example.com/scope/own.S.pulled\nfunc pulled(own.S)\n",
	// Reaching a symbol takes no import of its package.
	"stray/stray.go": "package stray\n\nimport _ \"unsafe\"\n\n//go:linkname reach example.com/scope/own.lonely\nfunc reach()\n\n//go:linkname method example.com/scope/own.(*ptr).reached\nfunc method()\n",
	"ownuse/use.go":  "package ownuse\n\nimport \"example.com/scope/own\"\n\nvar _ = own.Get(own.S{})\n",

	// Dependents whose other function bodies play no part.
	"lib/lib.go": "package lib\n\nfunc «load»Load() int { return 1 }\n",
	"app/app.go": `package app

import (
	"fmt"

	"example.com/scope/lib"
)

func init() { fmt.Println() }

func Pick[V any](v V) V { return v }

func Sum(a int) (total int) {
	total = a
	return
}

func Run() int { return lib.Load() + Sum(Pick(1)) }
`,

	"cmd/tool/main.go": `package main

import "fmt"

type runner interface{ «ifm»run() }

type job struct{}

func (job) «conc»run() {}

var _ runner = job{}

func «main»main() {
	«local»items := []int{}
	«qualifier»fmt.«std»Println(«builtin»len(items))
}
`,
}

func TestRename_ReachBeyondTheName(t *testing.T) {
	module, marks := renameMarks(scopeModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label, newName string
		refused        string
		edits          int
	}{
		{label: "tee", newName: "Uhu", refused: "Uhu"},
		{label: "tee", newName: "Zed", edits: 2},
		{label: "count", newName: "total", refused: "convert"},
		{label: "mark", newName: "stamp", refused: "no longer assignable to interface I"},
		{label: "secret", newName: "hidden", edits: 2},
		{label: "helper", newName: "read", edits: 2},
		{label: "pulled", newName: "drawn", refused: "go:linkname"},
		{label: "lonely", newName: "alone", refused: "go:linkname"},
		// The symbol of its method spells the type's name.
		{label: "ptr", newName: "ref", refused: "go:linkname"},
		{label: "load", newName: "Fetch", edits: 2},
	} {
		t.Run(tt.label+"_"+tt.newName, func(t *testing.T) {
			mark := marks[tt.label]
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

func TestHandlePrepareRename_DecidesFromTheDeclaration(t *testing.T) {
	module, marks := renameMarks(scopeModule)
	s, paths := newIndexedServerOver(t, module)

	for _, tt := range []struct {
		label    string
		refused  string
		accepted bool
	}{
		{label: "local", accepted: true},
		{label: "ifm", accepted: true},
		// Only the uses show that rename refuses this one.
		{label: "conc", accepted: true},
		{label: "main", refused: "func main"},
		{label: "std", refused: "standard library"},
		{label: "builtin", refused: "builtin"},
		{label: "qualifier", accepted: true},
	} {
		t.Run(tt.label, func(t *testing.T) {
			mark := marks[tt.label]
			result, err := s.handlePrepareRename(context.Background(), mustMarshal(t, &protocol.PrepareRenameParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths[mark.file])},
					Position:     mark.pos,
				},
			}))
			if tt.refused != "" {
				var refusal *rpc.Error
				if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, tt.refused) {
					t.Errorf("prepareRename = %v, %v; want a refusal mentioning %q", result, err, tt.refused)
				}
				return
			}
			if err != nil {
				t.Fatalf("prepareRename: %v", err)
			}
			if _, ok := result.(*protocol.Range); ok != tt.accepted {
				t.Errorf("prepareRename = %v, want a range: %t", result, tt.accepted)
			}
		})
	}
}
