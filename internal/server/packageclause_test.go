package server

import (
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// A file without a package clause is offered one where gopls offers it.
func TestHandleCompletion_PackageClause(t *testing.T) {
	s, root := newModuleServer(t, map[string]string{
		"lib/a.go": "package lib\n",
		"two/a.go": "package a\n",
		"two/b.go": "package two\n",
	})
	all := []string{"package lib", "package lib_test", "package main"}
	tests := []struct {
		name, file, src string // "<>" marks the cursor
		want            []string
		at              int // the line and column accepting the first item starts at
	}{
		{name: "empty file", file: "lib/new.go", src: "<>", want: all},
		{name: "the keyword being typed", file: "lib/new.go", src: "pack<>", want: all},
		{name: "after the keyword", file: "lib/new.go", src: "package <>", want: all},
		{name: "below a comment", file: "lib/new.go", src: "// Doc.\n<>\nfunc F() {}\n", want: all},
		{name: "files that disagree", file: "two/new.go", src: "<>", want: []string{"package two", "package a", "package two_test", "package a_test", "package main"}},
		{name: "a directory with no package yet", file: "my-tool/main.go", src: "<>", want: []string{"package mytool", "package mytool_test", "package main"}},
		{name: "in a comment", file: "lib/new.go", src: "// Doc.<>\n"},
		{name: "after another word", file: "lib/new.go", src: "foo<>"},
		{name: "below a declaration", file: "lib/new.go", src: "\nfunc F() {}\n<>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := strings.Replace(tt.src, "<>", "", 1)
			path := writeModuleFile(t, root, tt.file, src)
			openDoc(t, s, path, src)
			offset := strings.Index(tt.src, "<>")
			pos, ok := offsetRangeToLSP([]byte(src), offset, offset)
			if !ok {
				t.Fatal("no position for the cursor")
			}

			items, _ := completionAt(t, s, path, pos.Start)
			var labels []string
			for i := range items {
				labels = append(labels, items[i].Label)
			}
			if !slices.Equal(labels, tt.want) {
				t.Fatalf("labels = %q, want %q", labels, tt.want)
			}
			if len(items) == 0 {
				return
			}
			edit, ok := items[0].TextEdit.(*protocol.InsertReplaceEdit)
			if !ok {
				t.Fatalf("TextEdit = %#v", items[0].TextEdit)
			}
			applyFileEdits(t, path, []protocol.TextEdit{{Range: edit.Replace, NewText: edit.NewText}})
			// Accepting replaces what was typed of the clause.
			got := string(mustReadFile(t, path))
			if strings.Count(got, "pack") != 1 || !strings.Contains(got, tt.want[0]) {
				t.Errorf("file = %q, want one %q", got, tt.want[0])
			}
		})
	}
}
