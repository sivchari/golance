package graph

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// buildConfig is the build configuration a Snapshot was loaded under, used
// to decide whether build constraints exclude a file the go command has not
// reported on.
type buildConfig struct {
	ctx build.Context
	// loadedAt is when go list started: a file modified later may no longer
	// match what it reported.
	loadedAt time.Time
}

// newBuildConfig derives the configuration from the flags and environment
// Load passes to the go command.
func newBuildConfig(buildFlags, env []string, loadedAt time.Time) *buildConfig {
	ctx := build.Default
	if v := envLookup(env, "GOOS"); v != "" {
		ctx.GOOS = v
	}
	if v := envLookup(env, "GOARCH"); v != "" {
		ctx.GOARCH = v
	}
	switch envLookup(env, "CGO_ENABLED") {
	case "0":
		ctx.CgoEnabled = false
	case "1":
		ctx.CgoEnabled = true
	default:
		// The go command's rule: a cross build has no cgo unless asked for.
		if ctx.GOOS != runtime.GOOS || ctx.GOARCH != runtime.GOARCH {
			ctx.CgoEnabled = false
		}
	}
	flags := append(strings.Fields(envLookup(env, "GOFLAGS")), buildFlags...)
	ctx.BuildTags = tagsFromFlags(flags)
	return &buildConfig{ctx: ctx, loadedAt: loadedAt}
}

// tagsFromFlags returns the tags of the last -tags flag in flags, the one the
// go command honors.
func tagsFromFlags(flags []string) []string {
	var value string
	for i := 0; i < len(flags); i++ {
		f := strings.TrimPrefix(flags[i], "-")
		f = "-" + strings.TrimPrefix(f, "-")
		if v, ok := strings.CutPrefix(f, "-tags="); ok {
			value = v
			continue
		}
		if f == "-tags" && i+1 < len(flags) {
			value = flags[i+1]
			i++
		}
	}
	return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' })
}

// match reports whether ctx's constraints admit path, judged by its name and
// by the content read returns. A file that cannot be read is admitted, so the
// read error surfaces where the file is actually used.
func match(ctx *build.Context, path string, read func(string) ([]byte, error)) bool {
	c := *ctx
	c.OpenFile = func(name string) (io.ReadCloser, error) {
		data, err := read(name)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	ok, err := c.MatchFile(filepath.Dir(path), filepath.Base(path))
	return err != nil || ok
}

// Excluded reports whether build constraints keep the file at path, which
// lies in p's directory, out of the package.
//
// The go command's own decision (GoFiles, TestGoFiles, IgnoredFiles) wins for
// a file it saw. Otherwise, for a file created or modified since, or when
// edited says read may differ from what is on disk, path's constraints are
// evaluated against the snapshot's GOOS, GOARCH and tags.
func (p *Package) Excluded(path string, read func(string) ([]byte, error), edited bool) bool {
	var modTime time.Time
	if !edited && p.build != nil {
		if info, err := os.Stat(path); err == nil {
			modTime = info.ModTime()
		}
	}
	return p.ExcludedAt(path, modTime, read)
}

// ExcludedAt is Excluded for a caller that has already looked path up:
// modTime is path's on disk, or zero if read may differ from what is there.
func (p *Package) ExcludedAt(path string, modTime time.Time, read func(string) ([]byte, error)) bool {
	cfg := p.build
	if cfg == nil {
		return !match(&build.Default, path, read)
	}
	if !modTime.IsZero() && !modTime.After(cfg.loadedAt) {
		switch {
		case slices.Contains(p.IgnoredFiles, path):
			return true
		case slices.Contains(p.GoFiles, path), slices.Contains(p.TestGoFiles, path):
			return false
		}
	}
	return !match(&cfg.ctx, path, read)
}

const archARM64 = "arm64"

// ports lists what go tool dist list does. The standard library does not
// type-check for another pair of operating system and architecture.
var ports = strings.Fields(`
	aix/ppc64
	android/386 android/amd64 android/arm android/arm64
	darwin/amd64 darwin/arm64
	dragonfly/amd64
	freebsd/386 freebsd/amd64 freebsd/arm freebsd/arm64
	illumos/amd64
	ios/amd64 ios/arm64
	js/wasm
	linux/386 linux/amd64 linux/arm linux/arm64 linux/loong64 linux/mips linux/mips64
	linux/mips64le linux/mipsle linux/ppc64 linux/ppc64le linux/riscv64 linux/s390x
	netbsd/386 netbsd/amd64 netbsd/arm netbsd/arm64
	openbsd/386 openbsd/amd64 openbsd/arm openbsd/arm64 openbsd/ppc64 openbsd/riscv64
	plan9/386 plan9/amd64 plan9/arm
	solaris/amd64
	wasip1/wasm
	windows/386 windows/amd64 windows/arm64
`)

// SatisfyingContext returns a build context under which the excluded file at
// path would be part of p, so a file written for another platform, tag or cgo
// setting can still be checked against the files built alongside it. It prefers
// changing as little as possible from p's own configuration. ok is false if no
// combination tried admits the file (e.g. "//go:build ignore" combined with
// an unsatisfiable expression).
func (p *Package) SatisfyingContext(path string, read func(string) ([]byte, error)) (ctx *build.Context, ok bool) {
	base := build.Default
	if p.build != nil {
		base = p.build.ctx
	}
	tags := constraintTags(path, read)
	// Candidate values beyond the current ones: the platforms a file name
	// suffix or constraint line in path mentions, then common ones.
	goos := candidates(base.GOOS, path, tags, []string{"linux", "windows", "darwin", "freebsd", "openbsd", "netbsd", "aix", "solaris", "plan9", "js", "wasip1", "android", "ios", "illumos", "dragonfly"})
	goarch := candidates(base.GOARCH, path, tags, []string{"amd64", archARM64, "386", "arm", "riscv64", "ppc64le", "ppc64", "s390x", "mips64le", "mips64", "mipsle", "mips", "loong64", "wasm"})
	var custom []string
	for _, t := range tags {
		// cgo is a setting of the context: as a tag it would hold with cgo off.
		if t != "cgo" && !slices.Contains(goos, t) && !slices.Contains(goarch, t) {
			custom = append(custom, t)
		}
	}
	tagSets := [][]string{base.BuildTags, append(append([]string(nil), base.BuildTags...), custom...)}
	for _, set := range tagSets {
		for _, arch := range goarch {
			for _, target := range goos {
				// The workspace's own pair stands, listed or not.
				own := target == base.GOOS && arch == base.GOARCH
				if !own && !slices.Contains(ports, target+"/"+arch) {
					continue
				}
				c := base
				c.GOOS, c.GOARCH, c.BuildTags = target, arch, set
				// The go command builds for another platform without cgo.
				cgo := own && base.CgoEnabled
				for _, c.CgoEnabled = range []bool{cgo, !cgo} {
					if match(&c, path, read) {
						return &c, true
					}
				}
			}
		}
	}
	return nil, false
}

// BuiltWith returns a predicate admitting the files built together with the
// file at path, which ctx admits. No build holds two main functions: a file
// with one is built without the others that have one, as go run builds a
// generator.
func BuiltWith(ctx *build.Context, path string, read func(string) ([]byte, error)) func(other string) bool {
	main := declaresMain(path, read)
	return func(other string) bool {
		return match(ctx, other, read) && (other == path || !main || !declaresMain(other, read))
	}
}

// declaresMain reports whether the file at path declares a main function.
func declaresMain(path string, read func(string) ([]byte, error)) bool {
	data, err := read(path)
	if err != nil {
		return false
	}
	// A file that does not parse throughout still has the declarations read.
	file, _ := parser.ParseFile(token.NewFileSet(), path, data, parser.SkipObjectResolution)
	return file != nil && slices.ContainsFunc(file.Decls, func(d ast.Decl) bool {
		fn, ok := d.(*ast.FuncDecl)
		return ok && fn.Recv == nil && fn.Name.Name == "main"
	})
}

// Matches reports whether ctx admits path, as Excluded evaluates a file the go
// command has not reported on.
func Matches(ctx *build.Context, path string, read func(string) ([]byte, error)) bool {
	return match(ctx, path, read)
}

// candidates orders known values for one build dimension: current first, then
// those path's name or constraint tags mention, then the rest.
func candidates(current, path string, tags, known []string) []string {
	name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".go"), "_test")
	suffixes := strings.Split(name, "_")
	out := []string{current}
	for _, v := range known {
		if v != current && (slices.Contains(tags, v) || slices.Contains(suffixes[1:], v)) {
			out = append(out, v)
		}
	}
	for _, v := range known {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// constraintTags returns every tag named by the build constraint lines above
// path's package clause.
func constraintTags(path string, read func(string) ([]byte, error)) []string {
	data, err := read(path)
	if err != nil {
		return nil
	}
	var tags []string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !constraint.IsGoBuild(line) && !constraint.IsPlusBuild(line) {
			continue
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			continue
		}
		expr.Eval(func(tag string) bool {
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
			return false
		})
	}
	return tags
}
