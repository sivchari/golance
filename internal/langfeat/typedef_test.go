package langfeat_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

func TestTypeDefinitions_CrossPackage(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, "typedef", "typedef.go")
	text, err := reader.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	got, err := langfeat.TypeDefinitions(cp, path, mustIndex(t, text, "UseRemote typedefdep.Remote"))
	if err != nil || len(got) != 1 {
		t.Fatalf("TypeDefinitions = %+v, %v, want one result", got, err)
	}
	if got[0].SameFile != "" {
		t.Errorf("SameFile = %q, want \"\" (a cross-package result)", got[0].SameFile)
	}
	if got[0].PkgPath != "example.com/langfeatmod/typedefdep" {
		t.Errorf("PkgPath = %q, want typedefdep's import path", got[0].PkgPath)
	}
	if got[0].ObjPath == "" {
		t.Error("ObjPath is empty, want a resolvable objectpath")
	}
}

// A predeclared type, basic or named, is declared in GOROOT's builtin.go.
func TestTypeDefinitions_Builtin(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, "builtinuse", "builtinuse.go")
	text, err := reader.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	tests := []struct {
		name     string
		at       string
		declName string // top-level identifier wantBuiltinDeclPosition looks up
	}{
		{name: "basic type (var of type int)", at: "Answer int", declName: "int"},
		{name: "predeclared named type (param of type error)", at: "err error", declName: "error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := langfeat.TypeDefinitions(cp, path, mustIndex(t, text, tt.at))
			if err != nil || len(got) != 1 || got[0].Builtin == nil {
				t.Fatalf("TypeDefinitions = %+v, %v, want one Builtin result", got, err)
			}
			if got[0].SameFile != "" || got[0].PkgPath != "" {
				t.Errorf("TypeDefinitions = %+v, want only Builtin set", got[0])
			}
			decl := got[0].Builtin
			if !strings.HasSuffix(filepath.ToSlash(decl.Filename), "builtin/builtin.go") {
				t.Errorf("Builtin.Filename = %s, want it to end in builtin/builtin.go", decl.Filename)
			}
			wantLine, wantCol := wantBuiltinDeclPosition(t, tt.declName)
			if decl.Line != wantLine || decl.Col != wantCol {
				t.Errorf("Builtin position = %d:%d, want %d:%d (%s's own declaration)", decl.Line, decl.Col, wantLine, wantCol, tt.declName)
			}
		})
	}
}
