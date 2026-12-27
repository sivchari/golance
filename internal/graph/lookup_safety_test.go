package graph

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestLookup_UntidyGoMod looks a package up in a module Load can only load
// with the temporary go.mod, without writing the user's.
func TestLookup_UntidyGoMod(t *testing.T) {
	f := newUntidyFixture(t)

	pkgs, err := new(Finder).Lookup(context.Background(), Options{Dir: f.dir}, []string{toolsPackagesPath})
	if err != nil {
		t.Fatal(err)
	}
	if p := pkgs[toolsPackagesPath]; p == nil || len(p.GoFiles) == 0 {
		t.Errorf("%s = %+v, want its files", toolsPackagesPath, p)
	}
	f.assertUntouched(t)
}

// TestLookup_DoesNotAddRequirements keeps an import nobody has saved from
// changing go.mod, even for a user whose builds may (-mod=mod).
func TestLookup_DoesNotAddRequirements(t *testing.T) {
	const goMod = "module example.com/m\n\ngo 1.26\n"
	root := writeTree(t, map[string]string{"go.mod": goMod, "a/a.go": "package a\n"})

	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	const depMod = "module example.org/dep\n\ngo 1.26\n"
	for name, content := range map[string]string{"go.mod": depMod, "dep.go": "package dep\n"} {
		entry, err := w.Create("example.org/dep@v1.0.0/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	proxy := writeTree(t, map[string]string{
		"example.org/dep/@v/list":        "v1.0.0\n",
		"example.org/dep/@v/v1.0.0.info": `{"Version":"v1.0.0"}`,
		"example.org/dep/@v/v1.0.0.mod":  depMod,
		"example.org/dep/@v/v1.0.0.zip":  archive.String(),
	})

	opts := Options{Dir: root, Env: map[string]string{
		"GOPROXY":    "file://" + filepath.ToSlash(proxy),
		"GOSUMDB":    "off",
		"GOMODCACHE": t.TempDir(),
		"GOFLAGS":    "-mod=mod -modcacherw",
	}}
	if _, err := new(Finder).Lookup(context.Background(), opts, []string{"example.org/dep"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Clean(filepath.Join(root, "go.mod")))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != goMod {
		t.Errorf("go.mod after a lookup:\n%s", got)
	}
}

// toolsPackagesPath is the package the untidy fixture imports.
const toolsPackagesPath = "golang.org/x/tools/go/packages"

// TestFinder_ReadsGoEnvOncePerConfiguration spares lookups a run of go env,
// without missing a change of settings or of go env -w.
func TestFinder_ReadsGoEnvOncePerConfiguration(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	root := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.26\n", "a/a.go": "package a\n"})
	goEnv := filepath.Join(t.TempDir(), "env")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(goEnv, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	opts := Options{Dir: root, Env: map[string]string{"GOENV": goEnv}}
	var f Finder
	flags := func(opts Options, wantReads int, want ...string) {
		t.Helper()
		got, err := f.goFlags(t.Context(), &opts)
		if err != nil {
			t.Fatal(err)
		}
		if f.reads != wantReads || !slices.Equal(got, want) {
			t.Errorf("GOFLAGS = %q after %d runs of go env, want %q after %d", got, f.reads, want, wantReads)
		}
	}

	if err := f.Prime(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	flags(opts, 1)
	flags(opts, 1)

	write("GOFLAGS=-mod=mod\n")
	flags(opts, 2, "-mod=mod")
	flags(opts, 2, "-mod=mod")

	opts.Env = map[string]string{"GOENV": goEnv, "GOFLAGS": "-tags=e2e"}
	flags(opts, 3, "-tags=e2e")
}
