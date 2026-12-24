package server

// A golance session loads one workspace from one root directory. With several
// workspace folders, that root has to cover all of them: a folder containing
// the others, or the directory of a go.work using their modules. Unrelated
// modules cannot share a root; the first folder's workspace is loaded and the
// user is told about the rest, which still get single-file features.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
)

// The module files golance looks for.
const (
	goModFile  = "go.mod"
	goWorkFile = "go.work"
)

// workspaceFolderPaths returns the client's workspace folder directories.
func workspaceFolderPaths(p *protocol.InitializeParams) []string {
	folders, ok := p.WorkspaceFolders.Get()
	if !ok {
		return nil
	}
	paths := make([]string, len(folders))
	for i := range folders {
		paths[i] = folders[i].URI.FsPath()
	}
	return paths
}

// workspaceRoot picks the directory to load for folders, which is non-empty.
func workspaceRoot(folders []string) string {
	if len(folders) == 1 {
		return folders[0]
	}
	for _, candidate := range folders {
		containsAll := !slices.ContainsFunc(folders, func(f string) bool { return !graph.Within(candidate, f) })
		if containsAll && (nearestDirWith(candidate, goModFile) != "" || nearestDirWith(candidate, goWorkFile) != "") {
			return candidate
		}
	}
	for _, folder := range folders {
		work := graph.FindWorkFile(folder, os.Getenv("GOWORK"))
		if work == "" {
			continue
		}
		moduleDirs := graph.WorkModuleDirs(work)
		coversAll := !slices.ContainsFunc(folders, func(f string) bool { return !usedByWork(work, moduleDirs, f) })
		if coversAll {
			return filepath.Dir(work)
		}
	}
	return folders[0]
}

// usedByWork reports whether loading the go.work file work covers folder:
// folder is its directory, or lies inside or around one of moduleDirs.
func usedByWork(work string, moduleDirs []string, folder string) bool {
	if filepath.Clean(folder) == filepath.Dir(work) {
		return true
	}
	return slices.ContainsFunc(moduleDirs, func(m string) bool {
		return graph.Within(m, folder) || graph.Within(folder, m)
	})
}

// uncoveredFolders returns the folders whose packages loading root does not
// include.
func uncoveredFolders(root string, folders []string) []string {
	work := graph.FindWorkFile(root, os.Getenv("GOWORK"))
	moduleDirs := graph.WorkModuleDirs(work)
	return slices.DeleteFunc(slices.Clone(folders), func(folder string) bool {
		if len(moduleDirs) > 0 {
			return usedByWork(work, moduleDirs, folder)
		}
		// Without go.work, "./..." stops at nested module boundaries.
		return graph.Within(root, folder) && nearestDirWith(folder, goModFile) == nearestDirWith(root, goModFile)
	})
}

// nearestDirWith returns the closest directory at or above dir containing a
// file called name, or "".
func nearestDirWith(dir, name string) string {
	for d := filepath.Clean(dir); ; {
		if _, err := os.Stat(filepath.Join(d, name)); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// warnUncoveredFolders tells the user which workspace folders were left out
// of the loaded workspace, and why that is not silent breakage.
func (s *Server) warnUncoveredFolders(root string, folders []string) {
	if len(folders) < 2 {
		return
	}
	left := uncoveredFolders(root, folders)
	if len(left) == 0 {
		return
	}
	msg := "golance: loaded " + root + " only; no cross-package features in " + strings.Join(left, ", ") +
		". Add a go.work using these modules to load them together."
	s.logger.Print(msg)
	s.logMessage(msg)
}
