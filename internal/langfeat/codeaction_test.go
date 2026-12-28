package langfeat_test

import (
	"sort"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// applyEdits applies edits (assumed non-overlapping) to src, in descending
// start-offset order so earlier offsets stay valid as later ones are
// applied.
func applyEdits(src string, edits []langfeat.Edit) string {
	sorted := append([]langfeat.Edit(nil), edits...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Range.StartOffset > sorted[j].Range.StartOffset })
	b := []byte(src)
	for _, e := range sorted {
		tail := append([]byte(e.NewText), b[e.Range.EndOffset:]...)
		b = append(b[:e.Range.StartOffset], tail...)
	}
	return string(b)
}

// TestOrganizeImportsActionChoosing checks that the one edit is confined to
// the changed lines and that applying it gives what OrganizeImports does.
func TestOrganizeImportsActionChoosing(t *testing.T) {
	tests := []struct {
		name string
		src  string
		adds string
		kept bool // already organized: no action
	}{
		{name: "a missing import", src: "package foo\n\nfunc F() {\n\tfmt.Println(\"hi\")\n}\n", adds: `"fmt"`},
		{name: "unsorted imports", src: "package foo\n\nimport (\n\t\"strconv\"\n\t\"fmt\"\n)\n\nfunc F() string {\n\treturn fmt.Sprintf(\"%s\", strconv.Itoa(1))\n}\n"},
		{name: "an unused import", src: "package foo\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc F() {\n\tfmt.Println(\"hi\")\n}\n"},
		{name: "no trailing newline, so the edit reaches the end", src: "package foo\n\nfunc F() {\n\tfmt.Println(\"hi\")\n}"},
		{name: "already organized", src: "package foo\n", kept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := t.TempDir() + "/foo.go"
			text := []byte(tt.src)
			action, ok, err := langfeat.OrganizeImportsActionChoosing(file, text, "", langfeat.PackageChooser{})
			if err != nil {
				t.Fatalf("OrganizeImportsActionChoosing: %v", err)
			}
			if ok == tt.kept {
				t.Fatalf("ok = %v, want %v", ok, !tt.kept)
			}
			if tt.kept {
				return
			}
			if action.Kind != langfeat.ActionSourceOrganizeImports {
				t.Errorf("Kind = %v, want ActionSourceOrganizeImports", action.Kind)
			}
			if len(action.Edits) != 1 {
				t.Fatalf("len(Edits) = %d, want 1", len(action.Edits))
			}
			if edit := action.Edits[0]; edit.Range.StartOffset == 0 && edit.Range.EndOffset == len(text) {
				t.Errorf("edit spans the whole file ([0, %d)), want it confined to the changed lines", len(text))
			}
			want, err := langfeat.OrganizeImports(file, text, "")
			if err != nil {
				t.Fatalf("OrganizeImports: %v", err)
			}
			got := applyEdits(tt.src, action.Edits)
			if got != string(want) {
				t.Errorf("applying the edit = %q, want %q", got, want)
			}
			if !strings.Contains(got, tt.adds) {
				t.Errorf("applying the edit = %q, want it to import %s", got, tt.adds)
			}
		})
	}
}

// TestUnusedImportFix pins the file the fix leaves. A //line directive, as
// generated files have, does not move the lines it removes.
func TestUnusedImportFix(t *testing.T) {
	tests := []struct {
		name string
		src  string
		at   string
		want string // "" for no fix
	}{
		{
			name: "the only import",
			src:  "package foo\n\nimport \"fmt\"\n\nfunc F() int {\n\treturn 1\n}\n",
			at:   `"fmt"`,
			want: "package foo\n\nfunc F() int {\n\treturn 1\n}\n",
		},
		{
			name: "one of several",
			src:  "package foo\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc F() {\n\tfmt.Println(\"hi\")\n}\n",
			at:   `"strings"`,
			want: "package foo\n\nimport (\n\t\"fmt\"\n)\n\nfunc F() {\n\tfmt.Println(\"hi\")\n}\n",
		},
		{
			name: "after a //line past the end",
			src:  "package foo\n\n//line gen.y:900\nimport \"fmt\"\n\nfunc F() int {\n\treturn 1\n}\n",
			at:   `"fmt"`,
			want: "package foo\n\n//line gen.y:900\nfunc F() int {\n\treturn 1\n}\n",
		},
		{
			name: "after a //line before it",
			src:  "package foo\n\n//line gen.y:1\nimport \"fmt\"\n\nfunc F() int {\n\treturn 1\n}\n",
			at:   `"fmt"`,
			want: "package foo\n\n//line gen.y:1\nfunc F() int {\n\treturn 1\n}\n",
		},
		{name: "not an import", src: "package foo\n\nfunc F() int {\n\treturn 1\n}\n", at: "return"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, ok, err := langfeat.UnusedImportFix(t.TempDir()+"/foo.go", []byte(tt.src), strings.Index(tt.src, tt.at))
			if err != nil {
				t.Fatalf("UnusedImportFix: %v", err)
			}
			if ok != (tt.want != "") {
				t.Fatalf("ok = %v, want %v", ok, !ok)
			}
			if !ok {
				return
			}
			if got := applyEdits(tt.src, action.Edits); got != tt.want {
				t.Errorf("result = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnusedVarFix(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		at      string
		offered bool
		want    string // checked if set
	}{
		{
			name:    "the only variable of a short declaration",
			src:     "package p\n\nfunc F() {\n\tx := 1\n\t_ = 2\n}\n",
			at:      "x := 1",
			offered: true,
			want:    "package p\n\nfunc F() {\n\t_ = 1\n\t_ = 2\n}\n",
		},
		{
			name:    "one of a short declaration's",
			src:     "package p\n\nfunc F() {\n\ta, err := foo()\n\t_ = err\n}\n\nfunc foo() (int, error) { return 0, nil }\n",
			at:      "a, err",
			offered: true,
			want:    "package p\n\nfunc F() {\n\t_, err := foo()\n\t_ = err\n}\n\nfunc foo() (int, error) { return 0, nil }\n",
		},
		{
			name:    "a var declaration",
			src:     "package p\n\nfunc F() {\n\tvar x int\n\t_ = 0\n}\n",
			at:      "x int",
			offered: true,
			want:    "package p\n\nfunc F() {\n\tvar _ int\n\t_ = 0\n}\n",
		},
		{
			// A field named like the variable is not another mention of it.
			name:    "a field key of the same name",
			src:     "package p\n\ntype T struct{ x int }\n\nfunc f() {\n\tx := g()\n\t_ = T{x: 1}\n}\n",
			at:      "x :=",
			offered: true,
		},
		{name: "assigned again: blanking would not compile", src: "package p\n\nfunc f() {\n\tx := 1\n\tx = 2\n}\n", at: "x :="},
		{name: "a type switch guard: blanking would not compile", src: "package p\n\nfunc f(v any) {\n\tswitch x := v.(type) {\n\t}\n}\n", at: "x :="},
		{name: "a range variable is not handled", src: "package p\n\nfunc F(m map[string]int) {\n\tfor k, v := range m {\n\t\t_ = k\n\t\t_ = v\n\t}\n}\n", at: "v := range"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, ok, err := langfeat.UnusedVarFix("p.go", []byte(tt.src), strings.Index(tt.src, tt.at))
			if err != nil {
				t.Fatalf("UnusedVarFix: %v", err)
			}
			if ok != tt.offered {
				t.Fatalf("ok = %v, want %v", ok, tt.offered)
			}
			if tt.want == "" {
				return
			}
			if got := applyEdits(tt.src, action.Edits); got != tt.want {
				t.Errorf("result = %q, want %q", got, tt.want)
			}
		})
	}
}

// Applying an add-import action gives the file as gofmt would leave it with the
// import added and the name qualified.
func TestAddImportFix_Result(t *testing.T) {
	tests := []struct {
		name      string
		src, want string
	}{
		{
			name: "no import",
			src:  "package p\n\nfunc F() {\n\tNew()\n}\n",
			want: "package p\n\nimport \"example.com/dep\"\n\nfunc F() {\n\tdep.New()\n}\n",
		},
		{
			name: "a standard library import on one line",
			src:  "package p\n\nimport \"fmt\"\n\nfunc F() {\n\tfmt.Println()\n\tNew()\n}\n",
			want: "package p\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/dep\"\n)\n\nfunc F() {\n\tfmt.Println()\n\tdep.New()\n}\n",
		},
		{
			name: "several groups",
			src: "package p\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\n\t\"example.com/a\"\n\n\t\"example.com/z\"\n)\n\n" +
				"func F() {\n\tfmt.Println(os.Args, a.A, z.Z)\n\tNew()\n}\n",
			want: "package p\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\n\t\"example.com/a\"\n\t\"example.com/dep\"\n\n\t\"example.com/z\"\n)\n\n" +
				"func F() {\n\tfmt.Println(os.Args, a.A, z.Z)\n\tdep.New()\n}\n",
		},
		{
			name: "comments",
			src: "// Package p does p.\npackage p\n\n// The imports.\nimport (\n\t// fmt prints.\n\t\"fmt\" // out\n\n\t\"example.com/z\" // z\n) // end\n\n" +
				"// F prints.\nfunc F() {\n\tfmt.Println(z.Z)\n\tNew() // new\n}\n",
			want: "// Package p does p.\npackage p\n\n// The imports.\nimport (\n\t// fmt prints.\n\t\"fmt\" // out\n\n\t\"example.com/dep\"\n\t\"example.com/z\" // z\n) // end\n\n" +
				"// F prints.\nfunc F() {\n\tfmt.Println(z.Z)\n\tdep.New() // new\n}\n",
		},
		{
			name: "cgo alone",
			src:  "package p\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\n\nfunc F() {\n\tC.free(nil)\n\tNew()\n}\n",
			want: "package p\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\nimport \"example.com/dep\"\n\nfunc F() {\n\tC.free(nil)\n\tdep.New()\n}\n",
		},
		{
			name: "cgo beside another import",
			src:  "package p\n\n// #include <stdlib.h>\nimport \"C\"\n\nimport \"fmt\"\n\nfunc F() {\n\tfmt.Println(C.int(0))\n\tNew()\n}\n",
			want: "package p\n\n// #include <stdlib.h>\nimport \"C\"\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/dep\"\n)\n\nfunc F() {\n\tfmt.Println(C.int(0))\n\tdep.New()\n}\n",
		},
	}
	candidate := []langfeat.ImportCandidate{{PackageName: "dep", ImportPath: "example.com/dep"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actions, err := langfeat.AddImportFix(t.TempDir()+"/p.go", []byte(tt.src), "", strings.Index(tt.src, "New()"), "New", candidate)
			if err != nil {
				t.Fatalf("AddImportFix: %v", err)
			}
			if got := applyEdits(tt.src, actions[0].Edits); got != tt.want {
				t.Errorf("result = %q, want %q", got, tt.want)
			}
		})
	}
}

// Completion, the add-import fix and organize imports write the same import of
// a package, naming it only where its path does not tell its name, as gopls
// does.
func TestAddImportFix_ImportAsCompletionAndOrganizeImports(t *testing.T) {
	tests := []struct {
		path, pkg, want string
	}{
		{"example.com/go-yaml", "yaml", `"example.com/go-yaml"`},
		{"example.com/conf.v2", "conf", `"example.com/conf.v2"`},
		{"example.com/lib/v2", "lib", `"example.com/lib/v2"`},
		{"example.com/server", "srv", `srv "example.com/server"`},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			file := t.TempDir() + "/p.go"
			body := func(line string) string { return "package p\n\nfunc F() {\n\t" + line + "\n}\n" }

			completed := langfeat.UnimportedPackageItems(file, []byte(body(tt.pkg)), "", tt.pkg,
				[]langfeat.UnimportedPackageCandidate{{Name: tt.pkg, ImportPath: tt.path}})
			if len(completed) != 1 {
				t.Fatalf("completion items = %v, want one", completed)
			}
			fixed, err := langfeat.AddImportFix(file, []byte(body("New()")), "", strings.Index(body("New()"), "New"), "New",
				[]langfeat.ImportCandidate{{PackageName: tt.pkg, ImportPath: tt.path}})
			if err != nil {
				t.Fatalf("AddImportFix: %v", err)
			}
			used := body(tt.pkg + ".New()")
			organized, err := langfeat.OrganizeImportsChoosing(file, []byte(used), "", langfeat.PackageChooser{
				Name:             func(string) string { return "" },
				Declares:         func(string, []string) bool { return false },
				StandardDeclares: func(string, []string) bool { return false },
				Choose:           func(string, []string) (string, string, bool) { return tt.path, tt.pkg, true },
			})
			if err != nil {
				t.Fatalf("OrganizeImportsChoosing: %v", err)
			}

			for way, got := range map[string]string{
				"completion":       applyEdits(body(tt.pkg), completed[0].AdditionalTextEdits),
				"add-import fix":   applyEdits(body("New()"), fixed[0].Edits),
				"organize imports": string(organized),
			} {
				if !strings.Contains(got, "\nimport "+tt.want+"\n") {
					t.Errorf("%s gives %q, want import %s", way, got, tt.want)
				}
			}
		})
	}
}

// Each candidate is its own action, which imports it and qualifies the name.
func TestAddImportFix_MultipleCandidates(t *testing.T) {
	file := t.TempDir() + "/foo.go"
	src := "package foo\n\nfunc F() {\n\tFoo()\n}\n"
	candidates := []langfeat.ImportCandidate{
		{PackageName: "bar", ImportPath: "example.com/bar"},
		{PackageName: "baz", ImportPath: "example.com/baz"},
	}

	actions, err := langfeat.AddImportFix(file, []byte(src), "", strings.Index(src, "Foo()"), "Foo", candidates)
	if err != nil {
		t.Fatalf("AddImportFix: %v", err)
	}
	if len(actions) != len(candidates) {
		t.Fatalf("len(actions) = %d, want %d", len(actions), len(candidates))
	}
	for i, c := range candidates {
		got := applyEdits(src, actions[i].Edits)
		if !strings.Contains(got, `"`+c.ImportPath+`"`) || !strings.Contains(got, c.PackageName+".Foo()") {
			t.Errorf("result = %q, want it to import %s and call %s.Foo", got, c.ImportPath, c.PackageName)
		}
	}
}
