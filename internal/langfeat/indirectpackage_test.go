package langfeat_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// indirectModule has a main.go that reaches the types of dep only through mid.
func indirectModule(main string) map[string]string {
	return map[string]string{
		"dep/dep.go": `package dep

type Kind int

const (
	First Kind = iota
	Second
)

type Shape interface{ Sides() int }

type Square struct{}

func (Square) Sides() int { return 4 }

type Triangle struct{}

func (*Triangle) Sides() int { return 3 }
`,
		"mid/mid.go": `package mid

import "example.com/m/dep"

var (
	K dep.Kind
	S dep.Shape
)

func Set(dep.Kind) {}
`,
		"main.go": main,
	}
}

func TestCompletion_ConstantsOfAPackageNotImported(t *testing.T) {
	text, offset, _, ok := unmark("package main\n\nimport \"example.com/m/mid\"\n\nfunc main() { mid.Set(‸) }\n")
	if !ok {
		t.Fatal("no cursor")
	}
	root := writeModule(t, indirectModule(text))
	file := filepath.Join(root, "main.go")
	cp := checkModuleFile(t, moduleEngine(t, root), file)

	items, err := langfeat.Completion(cp, []byte(text), file, offset)
	if err != nil {
		t.Fatalf("Completion: %v", err)
	}
	for _, want := range []string{"dep.First", "dep.Second"} {
		if !slices.ContainsFunc(items, func(i langfeat.CompletionItem) bool { return i.Label == want }) {
			t.Errorf("Completion did not offer %s", want)
		}
	}
}

func TestRefactorings_FillSwitchOfAPackageNotImported(t *testing.T) {
	const imports = "package main\n\nimport \"example.com/m/mid\"\n\n"
	runActionCases(t, []actionCase{
		{
			name: "constants", file: "main.go",
			kind: langfeat.KindFillSwitch, title: "Add cases for dep.Kind",
			files:    indirectModule(imports + "func main() {\n\tswitch mid.K‸ {\n\t}\n}\n"),
			contains: map[string][]string{"main.go": {"case dep.First:", "case dep.Second:", `"example.com/m/dep"`}},
		},
		{
			// The symbolic variable is unused until the default case uses it.
			name: "types", file: "main.go", broken: true,
			kind: langfeat.KindFillSwitch, title: "Add cases for dep.Shape",
			files:    indirectModule(imports + "func main() {\n\tswitch s := mid.S.(type) {‸\n\t}\n}\n"),
			contains: map[string][]string{"main.go": {"case dep.Square:", "case *dep.Triangle:"}},
		},
	})
}
