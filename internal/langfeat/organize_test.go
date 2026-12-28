package langfeat_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"golang.org/x/tools/imports"
)

// TestOrganizeImports_NothingToAdd checks that a file missing no import is
// organized as goimports does, without the go command goimports asks for its
// environment first.
func TestOrganizeImports_NothingToAdd(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sibling.go"), []byte("package p\n\nvar table struct{ Name string }\n\ntype T struct{}\n\nfunc (T) M() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.go")
	sources := map[string]string{
		"nothing to change":        "package p\n\nimport \"fmt\"\n\nfunc f() { fmt.Println(table.Name) }\n",
		"unused in a group":        "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc f() { fmt.Println() }\n",
		"the only import":          "package p\n\nimport \"strings\"\n\nfunc f() {}\n",
		"with comments":            "package p\n\nimport (\n\t// The printer.\n\t\"fmt\" // for Println\n\t// Unused.\n\t\"strings\" // gone\n\n\t\"example.com/x/yaml\"\n)\n\nfunc f() { fmt.Println(yaml.Marshal) }\n",
		"unused alias, blank, dot": "package p\n\nimport (\n\ts \"strings\"\n\t_ \"embed\"\n\t. \"math\"\n)\n\n//go:embed a.txt\nvar text string\n\nvar _ = Pi\n",
		"cgo":                      "package p\n\n// #include <stdio.h>\nimport \"C\"\n\nimport \"os\"\n\nfunc f() {}\n",
		"groups out of order":      "package p\n\nimport (\n\t\"example.com/x/yaml\"\n\t\"os\"\n\t\"fmt\"\n)\n\nfunc f() { fmt.Println(yaml.Marshal, os.Args) }\n",
	}
	locals := []string{"", "example.com/x"}
	want := map[string]string{}
	for _, local := range locals {
		imports.LocalPrefix = local
		for name, src := range sources {
			out, err := imports.Process(file, []byte(src), nil)
			if err != nil {
				t.Fatalf("%s: imports.Process: %v", name, err)
			}
			want[local+name] = string(out)
		}
	}
	imports.LocalPrefix = ""

	t.Setenv("PATH", t.TempDir())
	for _, local := range locals {
		for name, src := range sources {
			t.Run(name+", local "+local, func(t *testing.T) {
				got, err := langfeat.OrganizeImports(file, []byte(src), local)
				if err != nil {
					t.Fatalf("OrganizeImports: %v", err)
				}
				if string(got) != want[local+name] {
					t.Errorf("OrganizeImports =\n%s\nwant, as goimports,\n%s", got, want[local+name])
				}
			})
		}
	}
}
