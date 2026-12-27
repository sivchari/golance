package analysis

import (
	"go/ast"
	"go/build"
	"go/types"
	"go/version"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	goanalysis "golang.org/x/tools/go/analysis"
)

// toolchainVersion returns the newest language version this binary's
// type-checker knows, such as "go1.26".
func toolchainVersion() string {
	tags := build.Default.ReleaseTags
	return tags[len(tags)-1]
}

// goVersions serves ModuleGoVersion, which has no Driver to cache in.
var goVersions modules

// ModuleGoVersion returns the language version of the module enclosing dir,
// such as "go1.26", or the toolchain's outside any module.
func ModuleGoVersion(dir string) string { return goVersions.lookup(dir).GoVersion }

// modules resolves the module enclosing a directory, rereading a go.mod only
// when it changes.
type modules struct {
	mu    sync.Mutex
	byMod map[string]moduleEntry
}

type moduleEntry struct {
	modified time.Time
	module   goanalysis.Module
}

// ModuleVersions reports the Go version of the module enclosing a directory.
// The zero value is ready to use, and safe for concurrent use.
type ModuleVersions struct {
	// Stat, if set before the first use, stands in for os.Stat.
	Stat func(path string) (fs.FileInfo, error)

	modules modules
}

// GoVersion returns the version, such as "go1.26", of the module dir belongs
// to.
func (v *ModuleVersions) GoVersion(dir string) string {
	stat := v.Stat
	if stat == nil {
		stat = os.Stat
	}
	return v.modules.lookupWith(dir, stat).GoVersion
}

// dependencyModule returns the module of an imported package. The standard
// library has none: its declared version is the toolchain's, which would
// forbid inlining any of it into older modules.
func (d *Driver) dependencyModule(dir string) goanalysis.Module {
	if rel, err := filepath.Rel(d.stdlib, dir); err == nil && filepath.IsLocal(rel) {
		return goanalysis.Module{}
	}
	return d.modules.lookup(dir)
}

// goroot returns the GOROOT of the user's go command. The one compiled into
// this binary is that of the machine that built it.
func goroot() string {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return os.Getenv("GOROOT")
	}
	return strings.TrimSpace(string(out))
}

// lookup returns the module dir belongs to. A directory outside any module
// is treated as written for the toolchain's own version.
func (m *modules) lookup(dir string) goanalysis.Module {
	return m.lookupWith(dir, os.Stat)
}

// lookupWith is lookup finding go.mod files with stat.
func (m *modules) lookupWith(dir string, stat func(string) (fs.FileInfo, error)) goanalysis.Module {
	for d := dir; ; d = filepath.Dir(d) {
		path := filepath.Join(d, "go.mod")
		if info, err := stat(path); err == nil && !info.IsDir() {
			return m.read(path, info.ModTime())
		}
		if filepath.Dir(d) == d {
			return goanalysis.Module{GoVersion: toolchainVersion()}
		}
	}
}

func (m *modules) read(path string, modified time.Time) goanalysis.Module {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.byMod[path]; ok && e.modified.Equal(modified) {
		return e.module
	}

	mod := parseModule(path)
	if m.byMod == nil {
		m.byMod = make(map[string]moduleEntry)
	}
	m.byMod[path] = moduleEntry{modified: modified, module: mod}
	return mod
}

// parseModule reads the module a go.mod declares.
func parseModule(path string) goanalysis.Module {
	// A go.mod without a go line predates the line: cmd/go compiles it as 1.16
	// (gover.DefaultGoModVersion).
	mod := goanalysis.Module{GoVersion: "go1.16"}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return mod
	}
	f, err := modfile.ParseLax(path, data, nil)
	if err != nil {
		return mod
	}
	if f.Go != nil {
		mod.GoVersion = "go" + f.Go.Version
	}
	if f.Module != nil {
		mod.Path, mod.Version = f.Module.Mod.Path, f.Module.Mod.Version
	}
	return mod
}

// withFileVersions returns a copy of info that records each file's language
// version, which analyzers consult before suggesting newer constructs. It
// follows go/types: a file's build constraint overrides the module version,
// but never below go1.21.
func withFileVersions(info *types.Info, files []*ast.File, moduleVersion string) *types.Info {
	out := *info
	out.FileVersions = make(map[*ast.File]string, len(files))
	for _, f := range files {
		v := moduleVersion
		if version.IsValid(f.GoVersion) {
			v = f.GoVersion
			if version.Compare(v, "go1.21") < 0 {
				v = "go1.21"
			}
		}
		out.FileVersions[f] = v
	}
	return &out
}
