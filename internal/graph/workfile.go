package graph

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// AllPackagesPattern is the load pattern covering every package below the
// load directory.
const AllPackagesPattern = "./..."

// File names and values of the go command that golance reads itself.
const (
	goModFile  = "go.mod"
	goWorkFile = "go.work"
	goWorkOff  = "off"
	envGOFLAGS = "GOFLAGS"
)

// FindWorkFile returns the go.work file the go command uses in dir, given an
// explicit GOWORK value (empty when unset), or "" when workspace mode is off.
func FindWorkFile(dir, gowork string) string {
	switch gowork {
	case goWorkOff:
		return ""
	case "":
	default:
		return gowork
	}
	for d := filepath.Clean(dir); ; {
		candidate := filepath.Join(d, goWorkFile)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// WorkModuleDirs returns the absolute module directories workFile lists in
// its use directives, or nil if it cannot be read or parsed, or if ctx is done
// before the go command says.
func WorkModuleDirs(ctx context.Context, workFile string) []string {
	if workFile == "" {
		return nil
	}
	fi, err := os.Stat(filepath.Clean(workFile))
	if err != nil {
		return nil
	}
	key := workFileVersion{path: workFile, size: fi.Size(), modTime: fi.ModTime()}

	workDirsMu.Lock()
	defer workDirsMu.Unlock()
	if dirs, ok := workDirsMemo[key]; ok {
		return dirs
	}
	dirs, ok := readWorkModuleDirs(ctx, workFile)
	if ok {
		workDirsMemo[key] = dirs
	}
	return dirs
}

// workFileVersion identifies one on-disk state of a go.work file.
type workFileVersion struct {
	path    string
	size    int64
	modTime time.Time
}

// workDirsMemo avoids running the go command again for an unchanged go.work:
// the graph cache consults WorkModuleDirs on every load and save.
var (
	workDirsMu   sync.Mutex
	workDirsMemo = make(map[workFileVersion][]string)
)

// readWorkModuleDirs parses workFile with "go work edit -json", the go
// command's own parser.
func readWorkModuleDirs(ctx context.Context, workFile string) ([]string, bool) {
	cmd := exec.CommandContext(ctx, "go", "work", "edit", "-json")
	cmd.Args = append(cmd.Args, filepath.Clean(workFile))
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	var parsed struct {
		Use []struct{ DiskPath string }
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, false
	}
	dirs := make([]string, 0, len(parsed.Use))
	for _, use := range parsed.Use {
		dir := filepath.FromSlash(use.DiskPath)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(filepath.Dir(workFile), dir)
		}
		dirs = append(dirs, filepath.Clean(dir))
	}
	return dirs, true
}

// Within reports whether path is dir or lies below it.
func Within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// WorkspacePatterns returns the load patterns covering opts.Dir's workspace.
// Under a go.work that includes opts.Dir, that is one pattern per used
// module, as gopls loads them: "./..." alone matches only modules below
// opts.Dir and fails outright at a go.work root that is not itself a module.
// Once ctx is done the go command is not waited for, and the answer is not to
// be used.
func WorkspacePatterns(ctx context.Context, opts Options) []string {
	gowork := opts.Env["GOWORK"]
	if gowork == "" {
		gowork = os.Getenv("GOWORK")
	}
	moduleDirs := WorkModuleDirs(ctx, FindWorkFile(opts.Dir, gowork))
	dir := filepath.Clean(opts.Dir)
	covered := slices.ContainsFunc(moduleDirs, func(m string) bool {
		return Within(m, dir) || Within(dir, m)
	})
	if !covered {
		return []string{AllPackagesPattern}
	}

	patterns := make([]string, 0, len(moduleDirs))
	for _, m := range moduleDirs {
		rel, err := filepath.Rel(dir, m)
		switch {
		case err == nil && rel == ".":
			// It matches no module nested below, so those keep their own.
			patterns = append(patterns, AllPackagesPattern)
		case Within(dir, m):
			patterns = append(patterns, "./"+filepath.ToSlash(rel)+"/...")
		default:
			patterns = append(patterns, filepath.ToSlash(m)+"/...")
		}
	}
	slices.Sort(patterns)
	return slices.Compact(patterns)
}
