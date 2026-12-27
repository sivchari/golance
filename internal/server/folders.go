package server

// The primary session loads one workspace from one root directory. With
// several workspace folders, the root is chosen to cover as many as it can: a
// folder containing the others, or the directory of a go.work using their
// modules. Each folder left out gets a session of its own (see sessions.go).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"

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

// openRoot records what loading root covers, and loads the modules of the
// workspace folders it does not.
func (s *Server) openRoot(root string, folders []string) {
	if s.set == nil {
		return
	}
	s.set.setRoot(root, rootSessionKey(root, s.goworkSetting()))
	if len(folders) < 2 {
		return
	}
	for _, folder := range uncoveredFolders(root, folders) {
		s.set.addFolder(folder)
	}
}

// addFolder loads the module or go.work governing a workspace folder, if that
// is not the opened root's, and keeps it loaded.
func (set *sessionSet) addFolder(folder string) {
	key, needed, _ := set.primary.ownerOf(folder + string(filepath.Separator))
	if !needed {
		return
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	if s := set.sessionLocked(key); s != nil {
		set.folders[folder] = key
		s.stopIdleTimerLocked()
	}
}

// removeFolder releases what only folder kept loaded. The opened root stays
// loaded whatever folder it came from.
func (set *sessionSet) removeFolder(folder string) {
	set.mu.Lock()
	key, ok := set.folders[folder]
	delete(set.folders, folder)
	s := set.others[key]
	set.mu.Unlock()
	if ok && s != nil {
		set.release(s)
	}
}

// handleDidChangeWorkspaceFolders answers
// workspace/didChangeWorkspaceFolders.
func (s *Server) handleDidChangeWorkspaceFolders(_ context.Context, params json.RawMessage) error {
	var p protocol.DidChangeWorkspaceFoldersParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	if s.set == nil {
		return nil
	}
	for i := range p.Event.Removed {
		s.files.RemoveRoot(p.Event.Removed[i].URI.FsPath())
		s.set.removeFolder(p.Event.Removed[i].URI.FsPath())
	}
	for i := range p.Event.Added {
		s.files.AddRoot(p.Event.Added[i].URI.FsPath())
		s.set.addFolder(p.Event.Added[i].URI.FsPath())
	}
	return nil
}
