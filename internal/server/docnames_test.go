package server

import (
	"strings"
	"testing"
)

func TestHandleHover_BracketedNames(t *testing.T) {
	const src = `package main

import "strings"

type local struct{ low int }

func (local) do() {}

// Doc names [local], [local.low], [local.do], [local.gone], [*local], [len]
// and [strings.gone], [strings.Gone], [strings.Builder.gone].
//
// Not [gone], not [gone.here], not x[local], not [local]s.
//
//	code [local]
func Doc() {
	var b strings.Builder
	_ = b
}
`
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/names\n\ngo 1.26\n")
	file := writeModuleFile(t, root, "main.go", src)
	s := newTestServerAtRoot(t, root)
	openDoc(t, s, file, src)
	got := hoverValue(t, s, file, src, "func ", "Doc")

	at := func(before, name string) string {
		return "(" + linkURI(file) + "#" + position(t, file, before, name) + ")"
	}
	for _, want := range []string{
		"[local]" + at("type ", "local"),
		"[local.low]" + at("struct{ ", "low"),
		"[local.do]" + at("func (local) ", "do"),
		"[local.gone]" + at("type ", "local"),
		`[\*local]` + at("type ", "local"),
		"[len](file://",
		"[strings.gone]" + at("import ", `"strings"`),
		"[strings.Gone]" + at("import ", `"strings"`),
		"[strings.Builder.gone](file://",
		`Not \[gone], not \[gone.here], not x\[local], not \[local]s.`,
		"\n\tcode [local]\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("hover = %q, want it to contain %q", got, want)
		}
	}
}
