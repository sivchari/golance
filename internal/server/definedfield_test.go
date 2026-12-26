package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// definedFieldDep declares the defined types in files checked before the
// struct's, as prometheus' option types do.
var definedFieldDep = map[string]string{
	"dep/counter.go": `// Package dep is a dependency.
package dep

// CounterOpts configures a counter.
type CounterOpts Opts

// CounterVecOpts configures a counter vector.
type CounterVecOpts struct {
	CounterOpts
}

// NewCounter returns nothing.
func NewCounter(opts CounterOpts) string { return opts.Name }
`,
	"dep/gauge.go": `package dep

// GaugeOpts configures a gauge.
type GaugeOpts Opts

// NewGauge returns nothing.
func NewGauge(opts GaugeOpts) string { return opts.Name }
`,
	"dep/metric.go": `package dep

import "time"

// Labels labels.
type Labels map[string]string

// Opts holds options.
type Opts struct {
	// Name names it.
	Name string

	ConstLabels Labels

	now func() time.Time
}
`,
}

// identicalFieldDep declares two structs that are identical yet separate.
const identicalFieldDep = `package dep

// SecretKey selects a key of a secret.
type SecretKey struct{ Key string }

// ConfigKey selects a key of a config map.
type ConfigKey struct{ Key string }
`

const identicalFieldMain = `package main

import "example.com/dep"

func main() {
	_ = dep.SecretKey{
		Key: "s",
	}
	_ = dep.ConfigKey{
		Key: "c",
	}
}
`

// TestField_IdenticalStructs checks that the fields of two dependency structs
// declared alike stay two fields.
func TestField_IdenticalStructs(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/p\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n")
	writeModuleFile(t, root, "dep/go.mod", "module example.com/dep\n\ngo 1.26\n")
	writeModuleFile(t, root, "dep/dep.go", identicalFieldDep)
	file := writeModuleFile(t, root, "main.go", identicalFieldMain)
	s := newTestServerAtRoot(t, root)
	openDoc(t, s, file, identicalFieldMain)

	got := highlightedLines(t, s, file, identicalFieldMain, strings.LastIndex(identicalFieldMain, "Key:"))
	if want := []uint32{9}; !slices.Equal(got, want) {
		t.Errorf("highlighted lines = %v, want %v", got, want)
	}
}

// highlightedLines returns the lines highlighted for the word at offset of
// src, the content of file.
func highlightedLines(t *testing.T, s *Server, file, src string, offset int) []uint32 {
	t.Helper()
	line, col := lineColForByteOffset([]byte(src), offset)
	result, err := s.handleDocumentHighlight(context.Background(), mustMarshal(t, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     protocol.Position{Line: line - 1, Character: col - 1},
		},
	}))
	if err != nil {
		t.Fatalf("handleDocumentHighlight: %v", err)
	}
	highlights, ok := result.([]protocol.DocumentHighlight)
	if !ok {
		t.Fatalf("handleDocumentHighlight result = %T, want []protocol.DocumentHighlight", result)
	}
	lines := make([]uint32, len(highlights))
	for i := range highlights {
		lines[i] = highlights[i].Range.Start.Line
	}
	return lines
}

// sharedFieldModule is a workspace whose package aaa names one of the types
// defined from another before main names both.
var sharedFieldModule = map[string]string{
	goModName:        "module example.com/sf\n\ngo 1.26\n",
	"lib/counter.go": "package lib\n\ntype CounterOpts Opts\n",
	"lib/gauge.go":   "package lib\n\ntype GaugeOpts Opts\n",
	"lib/metric.go":  "package lib\n\ntype Opts struct{ «name»Name string }\n",
	"aaa/aaa.go":     "package aaa\n\nimport \"example.com/sf/lib\"\n\nfunc Default() lib.CounterOpts { return lib.CounterOpts{} }\n",
	"main.go":        "package main\n\nimport (\n\t_ \"example.com/sf/aaa\"\n\t\"example.com/sf/lib\"\n)\n\nfunc main() {\n\tc := lib.CounterOpts{Name: \"c\"}\n\tg := lib.GaugeOpts{Name: \"g\"}\n\tprintln(c.Name, g.Name)\n}\n",
}

// TestRename_FieldSharedByDefinedTypes checks that renaming a field renames
// it under every type defined from its struct.
func TestRename_FieldSharedByDefinedTypes(t *testing.T) {
	requireGopls(t)
	renamed := renamedCopy(t, sharedFieldModule, "name", "Title")
	vetModule(t, renamed)
	assertSameAsGopls(t, sharedFieldModule, "name", "Title", renamed)
}

// definedFieldUser names one of the defined types in its API, so that its
// export data describes that type too.
const definedFieldUser = `package aaa

import "example.com/dep"

// Default configures the default counter.
func Default() dep.CounterOpts { return dep.CounterOpts{} }
`

const definedFieldMain = `package main

import (
	_ "example.com/aaa"
	"example.com/dep"
)

func a() {
	_ = dep.NewCounter(dep.CounterOpts{
		Name: "c",
	})
}

func b() {
	_ = dep.NewGauge(dep.GaugeOpts{
		Name: "g",
	})
}

func main() {}
`

// TestField_SharedByDefinedTypes checks that a field of a dependency's struct
// is one field through every type defined from it, as gopls has it: hover
// names the struct declaring it and highlight finds both literals' keys.
func TestField_SharedByDefinedTypes(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/p\n\ngo 1.26\n\nrequire (\n\texample.com/aaa v0.0.0\n\texample.com/dep v0.0.0\n)\n\nreplace (\n\texample.com/aaa => ./aaa\n\texample.com/dep => ./dep\n)\n")
	writeModuleFile(t, root, "dep/go.mod", "module example.com/dep\n\ngo 1.26\n")
	writeModuleFile(t, root, "aaa/go.mod", "module example.com/aaa\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ../dep\n")
	writeModuleFile(t, root, "aaa/aaa.go", definedFieldUser)
	for name, src := range definedFieldDep {
		writeModuleFile(t, root, name, src)
	}
	file := writeModuleFile(t, root, "main.go", definedFieldMain)
	s := newTestServerAtRoot(t, root)
	openDoc(t, s, file, definedFieldMain)

	for _, literal := range []string{"dep.CounterOpts{\n\t\t", "dep.GaugeOpts{\n\t\t"} {
		got := hoverValue(t, s, file, definedFieldMain, literal, "Name")
		if !strings.Contains(got, "[`(dep.Opts).Name` on pkg.go.dev]") {
			t.Errorf("hover on %q = %q, want the link of Opts.Name", literal, got)
		}
	}

	lines := highlightedLines(t, s, file, definedFieldMain, strings.LastIndex(definedFieldMain, "Name"))
	if want := []uint32{9, 15}; !slices.Equal(lines, want) {
		t.Errorf("highlighted lines = %v, want %v", lines, want)
	}

	line, col := lineColForByteOffset([]byte(definedFieldMain), strings.LastIndex(definedFieldMain, "Name"))
	references, err := s.handleReferences(context.Background(), mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     protocol.Position{Line: line - 1, Character: col - 1},
		},
	}))
	if err != nil {
		t.Fatalf("handleReferences: %v", err)
	}
	locations, ok := references.(protocol.LocationSlice)
	if !ok {
		t.Fatalf("handleReferences result = %T, want protocol.LocationSlice", references)
	}
	var found []uint32
	for i := range locations {
		if locations[i].URI == uri.File(file) {
			found = append(found, locations[i].Range.Start.Line)
		}
	}
	slices.Sort(found)
	if want := []uint32{9, 15}; !slices.Equal(found, want) {
		t.Errorf("referenced lines = %v, want %v", found, want)
	}
}
