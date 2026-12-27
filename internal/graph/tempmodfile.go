package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

// untidyGoModMessage is the fragment of go's own error text that identifies a
// go.mod missing requirements `go mod tidy` would add (issue #163). go/packages
// returns it as Load's error rather than as a per-package error.
const untidyGoModMessage = "updates to go.mod needed"

// goEnvInfo is the subset of `go env` that decides whether the temporary
// go.mod fallback is safe to try.
type goEnvInfo struct {
	GOMOD   string `json:"GOMOD"`
	GOWORK  string `json:"GOWORK"`
	GOFLAGS string `json:"GOFLAGS"`
}

// isUntidyGoModError reports whether err is go's "go.mod needs updating"
// failure.
func isUntidyGoModError(err error) bool {
	return err != nil && strings.Contains(err.Error(), untidyGoModMessage)
}

// loadGoEnv runs `go env` with the same directory and environment
// packages.Load will use, so it reports the module and workspace Load saw.
// GOFLAGS comes from here rather than the process environment because
// `go env -w` can set it in a config file the environment does not show.
func loadGoEnv(cfg *packages.Config) (goEnvInfo, error) {
	ctx := cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOMOD", "GOWORK", envGOFLAGS)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return goEnvInfo{}, fmt.Errorf("go env: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var info goEnvInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return goEnvInfo{}, fmt.Errorf("decode go env: %w", err)
	}
	return info, nil
}

// tempModFileAllowed reports whether retrying a failed load against a
// temporary go.mod copy cannot conflict with how the user configured the
// build. It refuses when:
//   - buildFlags or GOFLAGS already carry -mod or -modfile: the user chose a
//     module mode, and -modfile cannot be combined with another one;
//   - go is in workspace mode: -modfile and -mod are rejected there, and an
//     untidy go.mod is not an error in that mode to begin with;
//   - there is no go.mod to copy (outside a module, or GO111MODULE=off).
func tempModFileAllowed(buildFlags []string, env goEnvInfo) bool {
	if hasModFlag(buildFlags) || hasModFlag(strings.Fields(env.GOFLAGS)) {
		return false
	}
	if env.GOWORK != "" && env.GOWORK != goWorkOff {
		return false
	}
	return env.GOMOD != "" && env.GOMOD != os.DevNull
}

// hasModFlag reports whether args contain a -mod or -modfile flag in any of
// the spellings go accepts (-mod=x, --mod=x, -mod x).
func hasModFlag(args []string) bool {
	for _, a := range args {
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if strings.HasPrefix(a, "-") && (name == "mod" || name == "modfile") {
			return true
		}
	}
	return false
}

// loadWithTempModFile reruns packages.Load against a throwaway copy of
// goMod (and the go.sum beside it) so go can add the missing requirements to
// the copy instead of failing — the user's own files are never written, since
// go rewrites whichever file -modfile names. The temp-file flags are added to
// a copy of cfg only; the caller's cfg.BuildFlags stay as they were.
//
// The copy is removed before returning. That is safe because the result
// holds only workspace and module-cache paths: go list reports each package's
// Dir/GoFiles from the module root or cache, never from the -modfile
// location. The returned packages are in-memory metadata with no further
// file access.
func loadWithTempModFile(cfg *packages.Config, goMod string, patterns []string) ([]*packages.Package, error) {
	tmp, err := os.MkdirTemp("", "golance-modfile-")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	// go derives the checksum file from the -modfile name (go.mod -> go.sum).
	for _, f := range []struct {
		src, name string
		required  bool
	}{
		{goMod, goModFile, true},
		{strings.TrimSuffix(goMod, ".mod") + ".sum", "go.sum", false},
	} {
		b, found, err := readModuleFile(f.src, f.required)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if err := os.WriteFile(filepath.Join(tmp, f.name), b, 0o600); err != nil {
			return nil, fmt.Errorf("write temporary %s: %w", f.name, err)
		}
	}

	c := *cfg
	c.BuildFlags = append(append([]string(nil), cfg.BuildFlags...), "-modfile="+filepath.Join(tmp, goModFile), "-mod=mod")
	return packages.Load(&c, patterns...)
}

// readModuleFile reads path, reporting whether it exists. A missing file is an
// error only when required: a module without dependencies legitimately has no
// go.sum.
func readModuleFile(path string, required bool) (data []byte, found bool, err error) {
	data, err = os.ReadFile(filepath.Clean(path))
	if err != nil {
		if !required && errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, true, nil
}
