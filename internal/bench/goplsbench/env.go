package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// goEnv is the part of `go env` that every server shares with the user.
type goEnv struct {
	GOPATH     string
	GOMODCACHE string
	GOCACHE    string
	GOENV      string
	GOVERSION  string
}

func readGoEnv(ctx context.Context, dir string) (goEnv, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOPATH", "GOMODCACHE", "GOCACHE", "GOENV", "GOVERSION")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return goEnv{}, fmt.Errorf("goplsbench: go env: %w", err)
	}
	var env goEnv
	if err := json.Unmarshal(out, &env); err != nil {
		return goEnv{}, fmt.Errorf("goplsbench: decode go env: %w", err)
	}
	return env, nil
}

// serverEnv returns the environment of a server whose home directory is home.
//
// Everything that decides where gopls or golance keep caches and settings
// points under home, and variables configuring either server are dropped, so
// a run neither reads nor writes the user's own state. GOENV still names the
// user's file, which keeps settings such as GOPROXY.
func serverEnv(base []string, home string, env *goEnv) []string {
	replaced := map[string]string{
		"HOME":            home,
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_DATA_HOME":   filepath.Join(home, ".local", "share"),
		"GOPLSCACHE":      filepath.Join(home, "gopls"),
		"GOPATH":          env.GOPATH,
		"GOMODCACHE":      env.GOMODCACHE,
		"GOCACHE":         env.GOCACHE,
		"GOENV":           env.GOENV,
	}
	out := make([]string, 0, len(base)+len(replaced))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := replaced[name]; ok {
			continue
		}
		if strings.HasPrefix(name, "GOLANCE_") || strings.HasPrefix(name, "GOPLS") {
			continue
		}
		out = append(out, kv)
	}
	for _, name := range []string{"HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "GOPLSCACHE", "GOPATH", "GOMODCACHE", "GOCACHE", "GOENV"} {
		out = append(out, name+"="+replaced[name])
	}
	return out
}

// prepareHome creates a server's home with Go telemetry switched off, which
// keeps gopls from starting a telemetry process that would be measured.
func prepareHome(home string) error {
	for _, config := range []string{
		filepath.Join(home, ".config"),
		filepath.Join(home, "Library", "Application Support"),
	} {
		dir := filepath.Join(config, "go", "telemetry")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("goplsbench: prepare home: %w", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o600); err != nil {
			return fmt.Errorf("goplsbench: prepare home: %w", err)
		}
	}
	return nil
}

// moduleDirs returns the directories of the main modules of the corpus, which
// are several under a go.work file.
func moduleDirs(ctx context.Context, root string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("goplsbench: list modules of %s: %w", root, err)
	}
	var dirs []string
	for line := range strings.Lines(string(out)) {
		if dir := strings.TrimSpace(line); dir != "" {
			dirs = append(dirs, resolvePath(dir))
		}
	}
	return dirs, nil
}

// resolvePath returns path with symbolic links resolved, or cleaned if it
// cannot be resolved.
func resolvePath(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return filepath.Clean(path)
}
