package graph

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeTree writes files (slash-separated relative path to content) into a
// new temp directory and returns it, symlinks resolved as go list reports it.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return root
}

func TestDirectoryFiltersMatcher_FollowsGopls(t *testing.T) {
	tests := []struct {
		filters  DirectoryFilters
		dir      string
		excluded bool
	}{
		{DirectoryFilters{"-a"}, "a", true},
		{DirectoryFilters{"-a"}, "a/b", true},
		{DirectoryFilters{"-a"}, "ab", false},
		{DirectoryFilters{"-a"}, "x/a", false},
		{DirectoryFilters{"-a", "+a/b"}, "a/b", false},
		{DirectoryFilters{"-a", "+a/b"}, "a/c", true},
		{DirectoryFilters{"-**/node_modules"}, "node_modules", true},
		{DirectoryFilters{"-**/node_modules"}, "x/y/node_modules/z", true},
		{DirectoryFilters{"-**/node_modules"}, "xnode_modules", false},
		{DirectoryFilters{"-", "+a"}, "a", false},
		{DirectoryFilters{"-", "+a"}, "b", true},
		{DirectoryFilters{"a"}, "a", false},
	}
	for _, tt := range tests {
		if got := tt.filters.matcher()(tt.dir); got != tt.excluded {
			t.Errorf("%q excludes %q = %v, want %v", tt.filters, tt.dir, got, tt.excluded)
		}
	}
}

func TestLoad_DirectoryFiltersKeepImportedPackages(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":                "module m\n\ngo 1.26\n",
		"app/app.go":            "package app\n\nimport \"m/skip/used\"\n\nvar _ = used.V\n",
		"skip/used/u.go":        "package used\n\nvar V int\n",
		"skip/unused/u.go":      "package unused\n",
		"skip/unused/x_test.go": "package unused_test\n\nimport \"testing\"\n\nfunc TestX(*testing.T) {}\n",
	})
	filters := DirectoryFilters{"-skip"}
	snap, err := Load(Options{Dir: root, DirectoryFilters: &filters}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p, ok := snap.Package("m/skip/used"); !ok || !p.Root {
		t.Errorf("m/skip/used = %+v, want a workspace package: an included package imports it", p)
	}
	for _, path := range []string{"m/skip/unused", "m/skip/unused_test"} {
		if _, ok := snap.Package(path); ok {
			t.Errorf("%s is loaded, want excluded", path)
		}
	}
	if slices.Contains(snap.Order, "m/skip/unused") {
		t.Error("excluded package is still in Order")
	}
}

func TestLoad_EnvAndBuildFlagsSelectFiles(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":      "module m\n\ngo 1.26\n",
		"p/p.go":      "package p\n",
		"p/tagged.go": "//go:build e2e\n\npackage p\n",
	})
	tests := []struct {
		name  string
		opts  Options
		files int
	}{
		{"default", Options{}, 1},
		{"buildFlags", Options{BuildFlags: []string{"-tags=e2e"}}, 2},
		{"env", Options{Env: map[string]string{"GOFLAGS": "-tags=e2e"}}, 2},
	}
	keys := map[string]string{}
	for _, tt := range tests {
		tt.opts.Dir = root
		snap, err := Load(tt.opts, "./...")
		if err != nil {
			t.Fatalf("%s: Load: %v", tt.name, err)
		}
		p, ok := snap.Package("m/p")
		if !ok || len(p.GoFiles) != tt.files {
			t.Errorf("%s: GoFiles = %+v, want %d", tt.name, p, tt.files)
		}
		for name, fp := range keys {
			if fp == snap.BuildFlagsFingerprint() {
				t.Errorf("%s and %s share fingerprint %s", tt.name, name, fp)
			}
		}
		keys[tt.name] = snap.BuildFlagsFingerprint()
		if snap.ConfigKey() != tt.opts.ConfigKey() {
			t.Errorf("%s: ConfigKey = %q, want %q", tt.name, snap.ConfigKey(), tt.opts.ConfigKey())
		}
	}
}

func TestLoadCacheFor_RejectsOtherConfiguration(t *testing.T) {
	withTestCacheDir(t)
	root := writeTree(t, map[string]string{"go.mod": "module m\n\ngo 1.26\n", "p/p.go": "package p\n"})
	opts := Options{Dir: root, Env: map[string]string{"GOWORK": "off"}}
	patterns := []string{"./..."}
	snap, err := Load(opts, patterns...)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := SaveCache(root, patterns, opts.BuildFlags, snap); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	if cached, ok := LoadCacheFor(t.Context(), opts, patterns); !ok || cached.ConfigKey() != opts.ConfigKey() {
		t.Errorf("LoadCacheFor(same config) ok = %v, want the saved snapshot", ok)
	}
	filters := DirectoryFilters{"-p"}
	for name, other := range map[string]Options{
		"default": {Dir: root},
		"env":     {Dir: root, Env: map[string]string{"GOWORK": "off", "X": "1"}},
		"filters": {Dir: root, Env: opts.Env, DirectoryFilters: &filters},
	} {
		if _, ok := LoadCacheFor(t.Context(), other, patterns); ok {
			t.Errorf("LoadCacheFor(%s) served a cache of another configuration", name)
		}
	}
}

func TestWorkspacePatterns(t *testing.T) {
	root := writeTree(t, map[string]string{
		"ws/go.work":        "go 1.26\n\nuse (\n\t./a\n\t\"./b\"\n\t../out\n)\n",
		"ws/a/go.mod":       "module a\n\ngo 1.26\n",
		"ws/a/sub/s.go":     "package sub\n",
		"ws/b/go.mod":       "module b\n\ngo 1.26\n",
		"ws/stray/s.go":     "package stray\n",
		"out/go.mod":        "module out\n\ngo 1.26\n",
		"dot/go.work":       "go 1.26\n\nuse (\n\t.\n\t./nested\n)\n",
		"dot/go.mod":        "module d\n\ngo 1.26\n",
		"dot/nested/go.mod": "module n\n\ngo 1.26\n",
		"plain/go.mod":      "module p\n\ngo 1.26\n",
	})
	out := filepath.ToSlash(filepath.Join(root, "out")) + "/..."
	tests := []struct {
		name string
		opts Options
		want []string
	}{
		{"no go.work", Options{Dir: "plain"}, []string{"./..."}},
		{"go.work root", Options{Dir: "ws"}, []string{"./a/...", "./b/...", out}},
		{"use of the root itself", Options{Dir: "dot"}, []string{"./...", "./nested/..."}},
		{"GOWORK=off", Options{Dir: "ws", Env: map[string]string{"GOWORK": "off"}}, []string{"./..."}},
		{"directory go.work does not use", Options{Dir: "ws/stray"}, []string{"./..."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOWORK", "")
			tt.opts.Dir = filepath.Join(root, filepath.FromSlash(tt.opts.Dir))
			want := slices.Sorted(slices.Values(tt.want))
			if got := WorkspacePatterns(t.Context(), tt.opts); !slices.Equal(got, want) {
				t.Errorf("WorkspacePatterns = %q, want %q", got, want)
			}
		})
	}
}

// "./..." matches no package of a module nested below, even one a go.work uses.
func TestLoad_GoWorkRootUsingItselfAndNestedModule(t *testing.T) {
	t.Setenv("GOWORK", "")
	root := writeTree(t, map[string]string{
		"go.work":       "go 1.26\n\nuse (\n\t.\n\t./nested\n)\n",
		"go.mod":        "module example.com/d\n\ngo 1.26\n",
		"d.go":          "package d\n",
		"nested/go.mod": "module example.com/n\n\ngo 1.26\n",
		"nested/n.go":   "package n\n",
	})
	opts := Options{Dir: root}
	snap, err := Load(opts, WorkspacePatterns(t.Context(), opts)...)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, path := range []string{"example.com/d", "example.com/n"} {
		if p, ok := snap.Package(path); !ok || !p.Root {
			t.Errorf("%s = %+v, want a workspace package", path, p)
		}
	}
}

func TestLoad_GoWorkRootWithOutsideModule(t *testing.T) {
	t.Setenv("GOWORK", "")
	root := writeTree(t, map[string]string{
		"ws/go.work":  "go 1.26\n\nuse (\n\t./a\n\t../out\n)\n",
		"ws/a/go.mod": "module example.com/a\n\ngo 1.26\n",
		"ws/a/a.go":   "package a\n",
		"out/go.mod":  "module example.com/out\n\ngo 1.26\n",
		"out/o.go":    "package out\n",
	})
	opts := Options{Dir: filepath.Join(root, "ws")}
	snap, err := Load(opts, WorkspacePatterns(t.Context(), opts)...)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, path := range []string{"example.com/a", "example.com/out"} {
		if p, ok := snap.Package(path); !ok || !p.Root {
			t.Errorf("%s = %+v, want a workspace package", path, p)
		}
	}
	if !slices.Contains(moduleFiles(opts.Dir), filepath.Join(root, "out", "go.mod")) {
		t.Error("a used module's go.mod does not count towards cache staleness")
	}
}

func TestLoad_ExcludesNodeModulesByDefault(t *testing.T) {
	root := writeTree(t, map[string]string{
		"go.mod":                       "module m\n\ngo 1.26\n",
		"p/p.go":                       "package p\n",
		"web/node_modules/dep/go/d.go": "package dep\n",
	})
	snap, err := Load(Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := snap.Package("m/web/node_modules/dep/go"); ok {
		t.Error("a package under node_modules is part of the workspace")
	}
	if _, ok := snap.Package("m/p"); !ok {
		t.Error("m/p is missing")
	}
}
