package typecheck

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func TestLangVersion(t *testing.T) {
	current := build.Default.ReleaseTags[len(build.Default.ReleaseTags)-1]
	tests := []struct {
		name, goVersion, want string
	}{
		{"none", "", ""},
		{"language_version", "go1.20", "go1.20"},
		{"release_version", "go1.21.3", "go1.21.3"},
		{"release_candidate", "go1.21rc1", "go1.21rc1"},
		{"toolchain_version", current, current},
		{"toolchain_patch_release", current + ".9", current + ".9"},
		{"newer_than_toolchain", "go1.999", current},
		{"invalid", "one.two", ""},
		{"without_prefix", "1.21", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LangVersion(tt.goVersion); got != tt.want {
				t.Errorf("LangVersion(%q) = %q, want %q", tt.goVersion, got, tt.want)
			}
		})
	}
}

func TestCheckPackage_GoVersion(t *testing.T) {
	const src = "package p\n\nfunc F() {\n\tfor range 10 {\n\t}\n}\n"
	tests := []struct {
		name      string
		src       string
		goVersion string
		wantError string
	}{
		{"no_version", src, "", ""},
		{"new_enough", src, "go1.22", ""},
		{"too_old", src, "go1.21", "requires go1.22 or later"},
		{"newer_than_toolchain", src, "go1.999", ""},
		{"file_upgrades", "//go:build go1.22\n\n" + src, "go1.21", ""},
		{"file_downgrades", "//go:build go1.21\n\n" + src, "go1.22", "requires go1.22 or later"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "a.go", tt.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			want := LangVersion(tt.goVersion)
			pkg, _, errs := CheckPackage(fset, []*ast.File{f}, "p", nil, WithGoVersion(want))
			switch {
			case tt.wantError == "" && len(errs) != 0:
				t.Errorf("errors = %v, want none", errs)
			case tt.wantError != "" && (len(errs) != 1 || !strings.Contains(errs[0].Msg, tt.wantError)):
				t.Errorf("errors = %v, want one containing %q", errs, tt.wantError)
			}
			if got := pkg.GoVersion(); got != want {
				t.Errorf("GoVersion() = %q, want %q", got, want)
			}
		})
	}
}
