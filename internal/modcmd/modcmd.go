// Package modcmd runs the go commands behind the editor's module features,
// against copies of a module's go.mod and go.sum so that the user's files are
// never written.
package modcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sivchari/golance/internal/graph"
)

const (
	goMod = "go.mod"
	goSum = "go.sum"

	goworkOff = "GOWORK=off"
	// modSub is the "go mod" subcommand.
	modSub = "mod"
)

// waitDelay bounds how long a canceled go command's subprocesses may hold its
// output open.
const waitDelay = 5 * time.Second

// ErrNoModule is returned for a directory without a go.mod.
var ErrNoModule = errors.New("modcmd: no go.mod")

// Runner runs go commands on the module in one directory.
type Runner struct {
	dir        string
	env        []string
	buildFlags []string
	unsaved    map[string][]byte
}

// Option configures a Runner.
type Option func(*config)

type config struct {
	env        map[string]string
	buildFlags []string
	network    bool
	unsaved    map[string][]byte
}

// WithEnv overrides variables of the process's environment.
func WithEnv(env map[string]string) Option { return func(c *config) { c.env = env } }

// WithBuildFlags gives the build flags of the go commands that load packages.
// The go mod commands accept none.
func WithBuildFlags(flags []string) Option { return func(c *config) { c.buildFlags = flags } }

// WithNetwork lets commands download modules. Without it they see the module
// cache only.
func WithNetwork() Option { return func(c *config) { c.network = true } }

// WithUnsaved gives the content of files the editor has not saved, by path,
// which commands see instead of the disk's.
func WithUnsaved(files map[string][]byte) Option { return func(c *config) { c.unsaved = files } }

// New returns a Runner for the module in dir.
func New(dir string, opts ...Option) (*Runner, error) {
	var c config
	for _, opt := range opts {
		opt(&c)
	}
	if _, ok := c.unsaved[filepath.Join(dir, goMod)]; !ok {
		if _, err := os.Stat(filepath.Join(dir, goMod)); err != nil {
			return nil, fmt.Errorf("%w in %s: %w", ErrNoModule, dir, err)
		}
	}
	return &Runner{dir: dir, env: environ(c.env, c.network), buildFlags: moduleFlags(c.buildFlags), unsaved: c.unsaved}, nil
}

// environ returns the environment of a go command on one module.
func environ(env map[string]string, network bool) []string {
	overrides := make([]string, 0, len(env))
	for k, v := range env {
		overrides = append(overrides, k+"="+v)
	}
	out := graph.MergeEnv(os.Environ(), overrides)

	// A go.work forbids -modfile, and these flags would override the ones the
	// commands pass.
	goflags := strings.Join(moduleFlags(strings.Fields(lookup(out, "GOFLAGS"))), " ")
	forced := []string{goworkOff, "GOFLAGS=" + goflags}
	if !network {
		// GONOPROXY modules are otherwise fetched directly despite GOPROXY.
		forced = append(forced, "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GOVCS=*:off")
	}
	return graph.MergeEnv(out, forced)
}

func lookup(env []string, name string) string {
	for _, kv := range slices.Backward(env) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v
		}
	}
	return ""
}

// moduleFlags returns flags without -mod, -modfile and -overlay.
func moduleFlags(flags []string) []string {
	return slices.DeleteFunc(slices.Clone(flags), func(flag string) bool {
		name, _, _ := strings.Cut(strings.TrimLeft(flag, "-"), "=")
		return name == modSub || name == "modfile" || name == "overlay"
	})
}

// Command is one go command: its subcommand words and the arguments after the
// flags the Runner adds.
type Command struct {
	Sub  []string
	Args []string
}

// Files are a module's go.mod and go.sum. Sum is nil if there is none.
type Files struct {
	Mod, Sum []byte
}

// Modify runs commands in turn on a copy of the module's go.mod and go.sum and
// returns what they become.
func (r *Runner) Modify(ctx context.Context, commands ...Command) (Files, error) {
	var files Files
	err := r.withCopy(func(tmp string, flags []string) error {
		for _, c := range commands {
			var build []string
			if c.Sub[0] != modSub {
				build = r.buildFlags
			}
			if _, err := r.run(ctx, slices.Concat(c.Sub, build, flags, c.Args)...); err != nil {
				return err
			}
		}
		var err error
		if files.Mod, err = os.ReadFile(filepath.Clean(filepath.Join(tmp, goMod))); err != nil {
			return fmt.Errorf("modcmd: %w", err)
		}
		if files.Sum, err = os.ReadFile(filepath.Clean(filepath.Join(tmp, goSum))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("modcmd: %w", err)
		}
		return nil
	})
	return files, err
}

// Why returns the output of `go mod why -m` for modules.
func (r *Runner) Why(ctx context.Context, modules []string) (string, error) {
	var out []byte
	err := r.withCopy(func(_ string, flags []string) error {
		var err error
		out, err = r.run(ctx, slices.Concat([]string{modSub, "why", "-m"}, flags, []string{"--"}, modules)...)
		// Some toolchains exit 1 after reporting that a module is unneeded.
		if err != nil && ctx.Err() == nil && bytes.HasPrefix(out, []byte("# ")) {
			return nil
		}
		return err
	})
	return string(out), err
}

// Latest returns the newer version of each of modules that has one. It needs
// a Runner with network access to be current.
func (r *Runner) Latest(ctx context.Context, modules []string) (map[string]string, error) {
	latest := make(map[string]string)
	err := r.withCopy(func(_ string, flags []string) error {
		out, err := r.run(ctx, slices.Concat([]string{"list"}, r.buildFlags, []string{"-mod=readonly", "-m", "-u", "-json"}, flags, []string{"--"}, modules)...)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var m struct {
				Path   string
				Update *struct{ Version string }
			}
			if err := dec.Decode(&m); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return fmt.Errorf("modcmd: decode go list: %w", err)
			}
			if m.Update != nil {
				latest[m.Path] = m.Update.Version
			}
		}
	})
	return latest, err
}

// ModuleOf returns the module, as path@version, providing the package pkg.
func (r *Runner) ModuleOf(ctx context.Context, pkg string) (string, error) {
	var out []byte
	err := r.withCopy(func(_ string, flags []string) error {
		var err error
		args := []string{"-mod=mod", "-f", "{{.Module.Path}}@{{.Module.Version}}"}
		out, err = r.run(ctx, slices.Concat([]string{"list"}, r.buildFlags, args, flags, []string{"--", pkg})...)
		return err
	})
	return strings.TrimSpace(string(out)), err
}

// Vendor runs `go mod vendor`, which writes the module's vendor directory from
// the saved go.mod.
func (r *Runner) Vendor(ctx context.Context) error {
	_, err := r.run(ctx, modSub, "vendor")
	return err
}

// withCopy calls f with a directory holding copies of go.mod and go.sum and
// the flags that make a go command use them and the unsaved files.
func (r *Runner) withCopy(f func(tmp string, flags []string) error) (err error) {
	tmp, err := os.MkdirTemp("", "golance-mod-")
	if err != nil {
		return fmt.Errorf("modcmd: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmp); rmErr != nil && err == nil {
			err = fmt.Errorf("modcmd: %w", rmErr)
		}
	}()
	for _, name := range []string{goMod, goSum} {
		content, err := r.read(filepath.Join(r.dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("modcmd: %w", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, name), content, 0o600); err != nil {
			return fmt.Errorf("modcmd: %w", err)
		}
	}
	overlay, err := r.writeOverlay(tmp)
	if err != nil {
		return err
	}
	flags := []string{"-modfile=" + filepath.Join(tmp, goMod)}
	if overlay != "" {
		flags = append(flags, "-overlay="+overlay)
	}
	return f(tmp, flags)
}

func (r *Runner) read(path string) ([]byte, error) {
	if content, ok := r.unsaved[path]; ok {
		return content, nil
	}
	return os.ReadFile(filepath.Clean(path))
}

// writeOverlay writes the go command's overlay file for the unsaved Go files
// into tmp, returning its path or "" if there are none.
func (r *Runner) writeOverlay(tmp string) (string, error) {
	replace := make(map[string]string)
	for path, content := range r.unsaved {
		if filepath.Ext(path) != ".go" {
			continue
		}
		name := filepath.Join(tmp, fmt.Sprintf("%d.go", len(replace)))
		if err := os.WriteFile(name, content, 0o600); err != nil {
			return "", fmt.Errorf("modcmd: %w", err)
		}
		replace[path] = name
	}
	if len(replace) == 0 {
		return "", nil
	}
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", fmt.Errorf("modcmd: %w", err)
	}
	path := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("modcmd: %w", err)
	}
	return path, nil
}

// run runs go with args in the module's directory and returns its standard
// output, also when it fails.
func (r *Runner) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = r.dir
	// PWD keeps the go command from resolving symlinks in the directory, which
	// its overlay paths have not.
	cmd.Env = append(slices.Clip(r.env), "PWD="+r.dir)
	cmd.WaitDelay = waitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return stdout.Bytes(), fmt.Errorf("modcmd: go %s: %w", args[0], ctx.Err())
		}
		return stdout.Bytes(), fmt.Errorf("modcmd: go %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
