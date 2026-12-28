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
		"go:embed with no import":  "package p\n\n//go:embed a.txt\nvar text string\n",
		"go:embed, embed unused":   "package p\n\nimport \"embed\"\n\n//go:embed a.txt\nvar text string\n",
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

// The choices goimports leaves to chance or to its module cache search are
// made from what the chooser knows, without goimports resolving anything.
func TestOrganizeImportsChoosing_WithoutGoimports(t *testing.T) {
	standard := map[string][]string{
		"template": {"html/template", "text/template"},
		"rand":     {"math/rand", "math/rand/v2"},
		"fmt":      {"fmt"},
	}
	choose := langfeat.PackageChooser{
		Name: func(importPath string) string {
			if importPath == "example.com/x/argocd" {
				return "service"
			}
			return ""
		},
		Declares: func(string, []string) bool { return false },
		Standard: func(name string, _ []string) ([]string, bool) { return standard[name], true },
		Choose:   func(string, []string) (string, string, bool) { return "", "", false },
	}
	tests := []struct {
		name, sibling, src, want string
	}{
		{
			name: "the first of two standard packages",
			src:  "package p\n\nvar _ = template.New\n",
			want: "package p\n\nimport \"html/template\"\n\nvar _ = template.New\n",
		},
		{
			name:    "the standard package a sibling imports",
			sibling: "package p\n\nimport \"text/template\"\n\nvar _ = template.Must\n",
			src:     "package p\n\nvar _ = template.New\n",
			want:    "package p\n\nimport \"text/template\"\n\nvar _ = template.New\n",
		},
		{
			name: "math/rand/v2 before math/rand",
			src:  "package p\n\nvar _ = rand.Perm\n",
			want: "package p\n\nimport \"math/rand/v2\"\n\nvar _ = rand.Perm\n",
		},
		{
			name: "a name no known package has",
			src:  "package p\n\nvar _, _ = lone.New, fmt.Println\n",
			want: "package p\n\nimport \"fmt\"\n\nvar _, _ = lone.New, fmt.Println\n",
		},
		{
			name: "an unknown import that may be the missing one is kept",
			src:  "package p\n\nimport \"example.com/x/go-thing\"\n\nvar _ = other.New\n",
			want: "package p\n\nimport \"example.com/x/go-thing\"\n\nvar _ = other.New\n",
		},
		{
			name: "a mistyped import goes once nothing is missing",
			src:  "package p\n\nimport \"fmtt\"\n\nvar _ = fmt.Println\n",
			want: "package p\n\nimport \"fmt\"\n\nvar _ = fmt.Println\n",
		},
		{
			name: "the name a path does not tell is written",
			src:  "package p\n\nimport \"example.com/x/argocd\"\n\nvar _ = service.New\n",
			want: "package p\n\nimport service \"example.com/x/argocd\"\n\nvar _ = service.New\n",
		},
		{
			name: "a lowercase name beside a dot import",
			src:  "package p\n\nimport . \"math\"\n\nvar _, _ = fmt.Sprint, Pi\n",
			want: "package p\n\nimport (\n\t\"fmt\"\n\t. \"math\"\n)\n\nvar _, _ = fmt.Sprint, Pi\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.sibling != "" {
				if err := os.WriteFile(filepath.Join(dir, "sibling.go"), []byte(tt.sibling), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", t.TempDir())
			got, err := langfeat.OrganizeImportsChoosing(filepath.Join(dir, "a.go"), []byte(tt.src), "", choose)
			if err != nil {
				t.Fatalf("OrganizeImportsChoosing: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("OrganizeImportsChoosing =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}
