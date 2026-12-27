package server

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"go.lsp.dev/protocol"
)

// platformModule declares Total once per platform, each on what only that
// platform's build of a dependency has. sys.Handle differs on Windows, so a
// Windows file only checks against dependencies, and packages of the
// workspace, that were all built for Windows. Whatever the host, three of the
// four declarations are excluded.
var platformModule = map[string]string{
	"go.mod": "module example.com/app\n\ngo 1.25\n\nrequire example.com/sys v0.0.0\n\nreplace example.com/sys => ./sys\n",

	"sys/go.mod":            "module example.com/sys\n\ngo 1.25\n",
	"sys/handle.go":         "//go:build !windows\n\npackage sys\n\ntype Handle = int\n",
	"sys/handle_windows.go": "package sys\n\ntype Handle = uintptr\n",
	"sys/sys_linux.go":      "package sys\n\ntype Info struct{ Total uint64 }\n\nfunc Sysinfo(*Info) {}\n",
	"sys/sys_darwin.go":     "package sys\n\nfunc Sysctl() uint64 { return 1 }\n",
	"sys/sys_other.go":      "//go:build !linux && !darwin && !windows\n\npackage sys\n\nfunc Physmem() uint64 { return 1 }\n",
	// A package of no platform but Windows, which a host's graph lacks.
	"sys/win/win.go": "//go:build windows\n\npackage win\n\ntype Releaser interface{ Release() }\n\nfunc GlobalMemory() uint64 { return 1 }\n",

	// lib is outside what a rename of mem's declarations checks from source.
	"lib/lib.go": "package lib\n\nimport \"example.com/sys\"\n\nfunc Open() sys.Handle { var h sys.Handle; return h }\n",

	"mem/mem.go": `package mem

import "example.com/sys"

func Handle() sys.Handle { var h sys.Handle; return h }

type Buffer struct{}

func (Buffer) «release»Release() {}

func (Buffer) «size»Size() int { return 0 }
`,
	"mem/mem_linux.go":  "package mem\n\nimport \"example.com/sys\"\n\nfunc «linux»Total() uint64 {\n\tvar info sys.Info\n\tsys.Sysinfo(&info)\n\treturn info.Total\n}\n",
	"mem/mem_darwin.go": "package mem\n\nimport \"example.com/sys\"\n\nfunc «darwin»Total() uint64 { return sys.Sysctl() }\n",
	"mem/mem_windows.go": `package mem

import "example.com/sys/win"

var _ win.Releaser = Buffer{}

func «windows»Total() uint64 { return win.GlobalMemory() }
`,
	"mem/mem_other.go": "//go:build !linux && !darwin && !windows\n\npackage mem\n\nimport \"example.com/sys\"\n\nfunc «other»Total() uint64 { return sys.Physmem() }\n",

	// Each platform's Open returns a type of its own, which the shared main.go
	// calls a method of.
	"mem/file.go":         "//go:build !windows\n\npackage mem\n\ntype File struct{}\n\nfunc (File) «sync»Sync() {}\n\nfunc Open() File { return File{} }\n",
	"mem/file_windows.go": "package mem\n\ntype winFile struct{}\n\nfunc (winFile) Sync() {}\n\nfunc Open() winFile { return winFile{} }\n",

	"main.go": "package main\n\nimport \"example.com/app/mem\"\n\nfunc main() { mem.Open().Sync(); println(mem.«host»Total()) }\n",
	"main_windows.go": `package main

import (
	"example.com/app/lib"
	"example.com/app/mem"
)

func init() {
	var a uintptr = lib.Open()
	var b uintptr = mem.Handle()
	println(a, b, mem.«caller»Total())
}
`,

	// Nothing provides what this file imports, on any platform.
	"gone/gone.go":         "package gone\n\nfunc «stray»Stray() {}\n",
	"gone/gone_windows.go": "package gone\n\nimport \"example.com/absent\"\n\nfunc init() { absent.Use(Stray) }\n",
}

// TestRename_AcrossPlatforms renames what each platform declares for itself,
// on dependencies only that platform's build has, from any of its places.
func TestRename_AcrossPlatforms(t *testing.T) {
	module, marks := renameMarks(platformModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])
	platforms := []string{"linux", "darwin", "windows", "freebsd"}

	want := []string{
		"main.go:5", "main_windows.go:11", "mem/mem_darwin.go:5", "mem/mem_linux.go:5",
		"mem/mem_other.go:7", "mem/mem_windows.go:7",
	}
	var total *protocol.WorkspaceEdit
	for _, from := range []string{"host", "caller", "linux", "darwin", "windows", "other"} {
		t.Run("from_"+from, func(t *testing.T) {
			mark := marks[from]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, "Physical")
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			if got := editedLines(t, root, edit); !slices.Equal(got, want) {
				t.Errorf("edits at %v, want %v", got, want)
			}
			total = edit
		})
	}
	if total != nil {
		// gone does not compile for Windows, and main imports mem.
		vetAll(t, applyRename(t, root, total), ".", platforms)
	}

	for _, tt := range []struct {
		label, newName, refused string
		want                    []string
	}{
		// Only the Windows build of a dependency requires the method.
		{label: "release", newName: "Free", refused: "Releaser"},
		{label: "size", newName: "Len", want: []string{"mem/mem.go:11"}},
		// The Windows build of the call in main.go names another type's method.
		{label: "sync", newName: "Flush", want: []string{"main.go:5", "mem/file.go:7", "mem/file_windows.go:5"}},
		{label: "stray", newName: "Lost", refused: "example.com/absent"},
	} {
		t.Run(tt.label, func(t *testing.T) {
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused != "" {
				checkRefused(t, edit, err, tt.refused)
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			if got := editedLines(t, root, edit); !slices.Equal(got, tt.want) {
				t.Errorf("edits at %v, want %v", got, tt.want)
			}
		})
	}
}

// editedLines returns the file and line of every edit of edit, in order.
func editedLines(t *testing.T, root string, edit *protocol.WorkspaceEdit) []string {
	t.Helper()
	var out []string
	for _, u := range slices.Sorted(maps.Keys(edit.Changes)) {
		rel, err := filepath.Rel(root, u.FsPath())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range edit.Changes[u] {
			out = append(out, fmt.Sprintf("%s:%d", filepath.ToSlash(rel), e.Range.Start.Line+1))
		}
	}
	slices.Sort(out)
	return out
}
