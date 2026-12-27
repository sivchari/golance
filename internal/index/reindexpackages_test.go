package index

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// twoChangedModule is a module in which a and b are changed together, imported
// directly by both, mid and zz, and through mid by n.
func twoChangedModule(t *testing.T) (dir string, change func()) {
	t.Helper()
	dir = t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "a/a.go", "package a\n\nfunc V() int { return 0 }\n")
	writeFile(t, dir, "b/b.go", "package b\n\nfunc V() int { return 0 }\n")
	writeFile(t, dir, "both/both.go", "package both\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/b\"\n)\n\nvar X = a.V() + b.V()\n")
	writeFile(t, dir, "mid/mid.go", "package mid\n\nimport \"example.com/app/a\"\n\nvar M = a.V()\n")
	writeFile(t, dir, "n/n.go", "package n\n\nimport \"example.com/app/mid\"\n\nvar N int = mid.M\n")
	writeFile(t, dir, "zz/zz.go", "package zz\n\nimport \"example.com/app/a\"\n\nvar Z string = a.V()\n")
	return dir, func() {
		writeFile(t, dir, "a/a.go", "package a\n\nfunc V() string { return \"\" }\n")
		writeFile(t, dir, "b/b.go", "package b\n\nfunc V() string { return \"\" }\n")
	}
}

func shortPaths(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = strings.TrimPrefix(p, "example.com/app/")
	}
	return out
}

// Every affected package is checked once, after what it imports, the nearest
// to a change first, and what it records then is of the new state.
func TestReindexPackages_Order(t *testing.T) {
	dir, change := twoChangedModule(t)
	snap, db, cas := buildReplaced(t, dir, &Options{})
	change()
	changed := []string{"example.com/app/a", "example.com/app/b"}
	want := []string{"a", "b", "both", "mid", "zz", "n"}

	if got := shortPaths(Affected(snap, changed)); !slices.Equal(got, want) {
		t.Errorf("Affected = %q, want %q", got, want)
	}

	var checked []string
	opts := &Options{Checked: func(pkgPath string, err error) {
		checked = append(checked, pkgPath)
		if err != nil {
			t.Errorf("Checked(%s): %v", pkgPath, err)
		}
		got, _ := diagnosticsByFile(t, db, dir, false)
		switch pkgPath {
		case "example.com/app/both", "example.com/app/zz":
			if msgs := got[filepath.ToSlash(strings.TrimPrefix(pkgPath, "example.com/app/")+"/"+filepath.Base(pkgPath)+".go")]; len(msgs) != 0 {
				t.Errorf("%s records %q when checked, want the new state", pkgPath, msgs)
			}
		}
	}}
	if _, err := ReindexPackages(context.Background(), snap, db, cas, changed, readFileDisk, opts); err != nil {
		t.Fatalf("ReindexPackages: %v", err)
	}
	if got := shortPaths(checked); !slices.Equal(got, want) {
		t.Errorf("checked %q, want %q", got, want)
	}
	got, _ := diagnosticsByFile(t, db, dir, false)
	checkDiagnostics(t, got, map[string][]string{"n/n.go": {"5: cannot use mid.M (variable of type string) as int value in variable declaration"}})
}

// What depends on a changed package that cannot be read keeps what it records;
// the rest is checked.
func TestReindexPackages_UnreadablePackage(t *testing.T) {
	dir, change := twoChangedModule(t)
	snap, db, cas := buildReplaced(t, dir, &Options{})
	change()
	unreadable := errors.New("unreadable")
	reader := func(path string) ([]byte, error) {
		if filepath.Base(path) == "a.go" {
			return nil, unreadable
		}
		return readFileDisk(path)
	}

	var checked []string
	opts := &Options{Checked: func(pkgPath string, _ error) { checked = append(checked, pkgPath) }}
	_, err := ReindexPackages(context.Background(), snap, db, cas, []string{"example.com/app/a", "example.com/app/b"}, reader, opts)
	if !errors.Is(err, unreadable) {
		t.Fatalf("ReindexPackages = %v, want %v", err, unreadable)
	}
	if got, want := shortPaths(checked), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("checked %q, want %q", got, want)
	}
}
