package server

// This file decides which session a file belongs to: the one loading its
// most specific module, or the go.work that uses that module, as the go
// command would resolve it from the file's own directory.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sivchari/golance/internal/graph"
)

const (
	envGOWORK     = "GOWORK"
	envGOROOT     = "GOROOT"
	envGOMODCACHE = "GOMODCACHE"
	goWorkOff     = "off"
	vendorDir     = "vendor"
)

// sessionKey identifies a session by what it loads.
type sessionKey struct {
	root string
	// ignoreWork marks a module that an enclosing go.work does not use,
	// which only loads with GOWORK=off.
	ignoreWork bool
}

// moduleKey returns the key of the session loading the module or go.work
// that governs the files of dir, ok=false for a directory in no module.
func moduleKey(dir, gowork string) (sessionKey, bool) {
	// A vendored package belongs to the module vendoring it.
	dir = vendoringDir(dir)
	mod := nearestDirWith(dir, goModFile)
	if mod == "" {
		return sessionKey{}, false
	}
	work := graph.FindWorkFile(mod, gowork)
	if work == "" {
		return sessionKey{root: mod}, true
	}
	if slices.Contains(graph.WorkModuleDirs(context.Background(), work), mod) {
		return sessionKey{root: filepath.Dir(work)}, true
	}
	return sessionKey{root: mod, ignoreWork: true}, true
}

// documentKey is moduleKey for the file at path. A go.work belongs to the
// session loading it, whether or not its directory holds a module.
func documentKey(path, gowork string) (sessionKey, bool) {
	dir := filepath.Dir(path)
	if gowork == "" && filepath.Base(path) == goWorkFile {
		return sessionKey{root: dir}, true
	}
	return moduleKey(dir, gowork)
}

// vendoringDir returns dir, or for a vendored one the directory above its
// vendor tree.
func vendoringDir(dir string) string {
	sep := string(filepath.Separator)
	if at := strings.Index(dir+sep, sep+vendorDir+sep); at >= 0 {
		return dir[:at]
	}
	return dir
}

func isVendored(dir string) bool { return vendoringDir(dir) != dir }

// rootSessionKey returns the key of what loading the opened root covers: the
// go.work there if it includes root (see graph.WorkspacePatterns), else the
// module root belongs to. It is zero for a root in neither.
func rootSessionKey(root, gowork string) sessionKey {
	work := graph.FindWorkFile(root, gowork)
	covered := slices.ContainsFunc(graph.WorkModuleDirs(context.Background(), work), func(m string) bool {
		return graph.Within(m, root) || graph.Within(root, m)
	})
	if covered {
		return sessionKey{root: filepath.Dir(work)}
	}
	return sessionKey{root: nearestDirWith(root, goModFile)}
}

// goDirs are the trees whose files belong to no module of the workspace even
// though they have go.mod files of their own: GOROOT and the module cache.
var goDirs = sync.OnceValue(func() []string {
	out, err := exec.Command("go", "env", envGOROOT, envGOMODCACHE).Output()
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
})

// isToolchainOrModCache reports whether dir lies in GOROOT or the module
// cache, as env or else the go command names them.
func isToolchainOrModCache(dir string, env map[string]string) bool {
	trees := goDirs()
	for _, name := range []string{envGOROOT, envGOMODCACHE} {
		if v := env[name]; v != "" {
			trees = append(slices.Clone(trees), v)
		}
	}
	return slices.ContainsFunc(trees, func(tree string) bool { return graph.Within(tree, dir) })
}

// goworkSetting returns the GOWORK value s's loads run under, "" if unset.
func (s *Server) goworkSetting() string {
	if load := s.primary().config.load.Load(); load != nil {
		if v := load.Env[envGOWORK]; v != "" {
			return v
		}
	}
	return os.Getenv(envGOWORK)
}
