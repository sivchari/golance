package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

var importRuleFiles = map[string]string{
	"go.mod":                   "module example.com/m\n\ngo 1.26\n\nrequire example.org/dep v0.0.0\n\nreplace example.org/dep => ./_dep\n",
	"_dep/go.mod":              "module example.org/dep\n\ngo 1.26\n",
	"_dep/internal/x/x.go":     "package x\n\nconst Name = \"x\"\n",
	"lib/internal/secret/s.go": "package secret\n\nconst Name = \"s\"\n",
	"lib/use.go":               "package lib\n\nimport \"example.com/m/lib/internal/secret\"\n\nconst A = secret.Name\n",
	"lib/use_test.go":          "package lib_test\n\nimport _ \"example.com/m/lib/internal/secret\"\n",
	"own/a.go":                 "package own\n\nimport \"example.com/m/lib/internal/secret\"\n\nvar _ int = secret.Name\n",
	"own/b.go":                 "package own\n\nconst B = 1\n",
	"stdint/a.go":              "package stdint\n\nimport _ \"internal/race\"\n",
	"usedep/a.go":              "package usedep\n\nimport \"example.org/dep/internal/x\"\n\nvar _ int = x.Name\n",
	"program/main.go":          "package main\n\nconst Name = \"p\"\n\nfunc main() {}\n",
	"program/main_test.go":     "package main_test\n\nimport _ \"example.com/m/program\"\n",
	"useprog/a.go":             "package useprog\n\nimport \"example.com/m/program\"\n\nvar _ int = program.Name\n",
	"mixed/a.go":               "package alpha\n\nconst A = 1\n",
	"mixed/b.go":               "// Doc.\npackage beta\n\nconst B = 1\n",
	"mixed/c.go":               "package alpha\n\nconst C = A\n",
	"usemixed/a.go":            "package usemixed\n\nimport \"example.com/m/mixed\"\n\nvar _ int = \"s\"\n",
	"mixedtest/x.go":           "package x\n",
	"mixedtest/y_test.go":      "package y\n",
	"edited/a.go":              "package edited\n",
	"split/a.go":               "package split\n",
	"split/b.go":               "package split\n",
}

func internalNotAllowed(path string) string {
	return "2:7-2:7 go list use of internal package " + path + " not allowed"
}

func invalidInternal(at, path string) string {
	return fmt.Sprintf("%s compiler could not import %s (invalid use of internal package %q)", at, path, path)
}

// TestImportRules_SayWhatGoplsSays covers the imports the go command rejects
// and the files it cannot put in one package. The expected diagnostics are
// those of gopls v0.24.0.
func TestImportRules_SayWhatGoplsSays(t *testing.T) {
	s, log, root := newAnalysisServer(t, importRuleFiles)
	const (
		inner   = "example.com/m/lib/internal/secret"
		depOnly = "example.org/dep/internal/x"
		program = "example.com/m/program"
	)
	found := func(dir, first, firstFile, second, secondFile string) string {
		return fmt.Sprintf("0:0-0:0 go list found packages %s (%s) and %s (%s) in %s", first, firstFile, second, secondFile, filepath.Join(root, dir))
	}
	mixed := found("mixed", "alpha", "a.go", "beta", "b.go")
	mixedTest := found("mixedtest", "x", "x.go", "y", "y_test.go")

	tests := []struct {
		file string
		want []string
	}{
		{file: "own/a.go", want: []string{internalNotAllowed(inner), invalidInternal("2:7-2:42", inner)}},
		{file: "own/b.go"},
		{file: "lib/use.go"},
		{file: "lib/use_test.go"},
		{file: "stdint/a.go", want: []string{internalNotAllowed("internal/race")}},
		{file: "usedep/a.go", want: []string{internalNotAllowed(depOnly), invalidInternal("2:7-2:35", depOnly)}},
		{file: "useprog/a.go", want: []string{
			fmt.Sprintf("2:7-2:30 compiler %q imported as main and not used", program),
			fmt.Sprintf("2:7-2:7 go list import %q is a program, not an importable package", program),
			"4:12-4:19 compiler undefined: program",
		}},
		{file: "program/main_test.go"},
		{file: "mixed/a.go", want: []string{mixed}},
		{file: "mixed/b.go", want: []string{mixed, "1:0-1:7 compiler package beta; expected package alpha"}},
		{file: "mixed/c.go", want: []string{mixed}},
		{file: "mixedtest/x.go", want: []string{mixedTest}},
		{file: "mixedtest/y_test.go", want: []string{mixedTest, "0:0-0:7 compiler package y; expected package x"}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			slices.Sort(tt.want)
			didOpenFile(t, s, path, importRuleFiles[tt.file])
			log.await(t, path, "as gopls publishes", describedAs(tt.want...))
		})
	}

	t.Run("an unsaved import", func(t *testing.T) {
		path := filepath.Join(root, "edited", "a.go")
		didOpenFile(t, s, path, importRuleFiles["edited/a.go"])
		log.await(t, path, "clean", describedAs())
		didChangeFile(t, s, path, 2, "package edited\n\nimport _ \""+inner+"\"\n")
		log.await(t, path, "with the internal import", describedAs(internalNotAllowed(inner), invalidInternal("2:9-2:44", inner)))
		didChangeFile(t, s, path, 3, "package edited\n")
		log.await(t, path, "clean again", describedAs())
	})

	t.Run("an unsaved package clause", func(t *testing.T) {
		a, b := filepath.Join(root, "split", "a.go"), filepath.Join(root, "split", "b.go")
		didOpenFile(t, s, a, importRuleFiles["split/a.go"])
		didOpenFile(t, s, b, importRuleFiles["split/b.go"])
		log.await(t, a, "clean", describedAs())
		log.await(t, b, "clean", describedAs())
		split := found("split", "split", "a.go", "other", "b.go")
		didChangeFile(t, s, b, 2, "package other\n")
		log.await(t, a, "with the mix", describedAs(split))
		log.await(t, b, "with the mix", describedAs(split, "0:0-0:7 compiler package other; expected package split"))
		didChangeFile(t, s, b, 3, "package split\n")
		log.await(t, a, "clean again", describedAs())
		log.await(t, b, "clean again", describedAs())
	})
}
