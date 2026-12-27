package rename

import (
	"context"
	"fmt"
	"go/build"
	"go/types"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/graph"
)

// addVariants adds, for every configuration an excluded unit is built under,
// a unit of each package using what a package it imports declares otherwise
// under it. Such a package may have no file of its own for the configuration,
// and only its identifiers tell that those declarations are one.
func (p *program) addVariants(sel *selection) {
	configs := make(map[string]*build.Context)
	covered := make(map[[2]string]bool) // unit path and configuration
	for _, u := range p.units {
		if u.config != nil {
			key := configKey(u.config)
			configs[key] = u.config
			covered[[2]string{u.path, key}] = true
		}
	}
	for _, key := range sortedKeys(configs) {
		config := configs[key]
		admitted := func(f *sourceFile) bool {
			return graph.Matches(config, f.path, func(string) ([]byte, error) { return f.data, nil })
		}
		declaring := p.declaringOtherwise(admitted, sel.names)
		if len(declaring) == 0 {
			continue
		}
		dependents := p.ws.closure(declaring...)
		for _, path := range sortedKeys(p.paths) {
			if !dependents[path] {
				continue
			}
			dp := p.ws.pkg(path)
			for _, suffix := range []string{"", "_test"} {
				files := dp.matching(func(f *sourceFile) bool { return f.clause == dp.name+suffix && admitted(f) })
				if covered[[2]string{path + suffix, key}] || !sel.examines(files) || !spelledIn(files, sel.names) {
					continue
				}
				p.units = append(p.units, &unit{
					pkg: dp, kind: unitExcluded, path: path + suffix, files: files,
					bodies: true, config: config, target: config, variant: true,
				})
			}
		}
	}
}

// declaringOtherwise returns the packages to check of which an excluded file
// that admitted accepts spells one of names.
func (p *program) declaringOtherwise(admitted func(*sourceFile) bool, names []string) []string {
	var out []string
	for _, path := range sortedKeys(p.paths) {
		files := p.ws.pkg(path).matching(func(f *sourceFile) bool { return f.excluded && !f.isTest() && admitted(f) })
		if spelledIn(files, names) {
			out = append(out, path)
		}
	}
	return out
}

// configKey identifies what of config decides which files are built.
func configKey(config *build.Context) string {
	return fmt.Sprintf("%s\x00%s\x00%t\x00%s", config.GOOS, config.GOARCH, config.CgoEnabled, strings.Join(config.BuildTags, ","))
}

// retarget has i resolve the imports of u as u's configuration builds them:
// those not checked from source through the source's Platform, and every one
// that is by checking it again from the files it has there.
func (i *unitImporter) retarget(ctx context.Context, u *unit) error {
	others := make(map[string]bool)
	seen := make(map[string]bool)
	for queue := slices.Clone(u.files); len(queue) > 0; queue = queue[1:] {
		for _, path := range queue[0].imports {
			switch {
			case seen[path] || pseudoImport(path):
			case i.p.paths[path]:
				queue = append(queue, i.p.targetFiles(path, u)...)
			default:
				others[path] = true
			}
			seen[path] = true
		}
	}
	platform, err := i.p.src.Platform(ctx, u.target, sortedKeys(others))
	if err != nil {
		return err
	}
	i.platform, i.unit = platform, u
	i.under, i.rebase = "", i.p.paths
	i.resolved, i.copies = make(map[string]*types.Package), make(map[string]*types.Package)
	return nil
}

// targetFiles returns the files the package at path, one checked from source,
// is built from for u. An external test sees the package under test with its
// in-package test files.
func (p *program) targetFiles(path string, u *unit) []*sourceFile {
	dp := p.ws.pkg(path)
	tests := path == u.pkg.path && u.path != path
	return dp.matching(func(f *sourceFile) bool {
		// A directory with no file for this platform has no package name.
		if dp.name != "" && f.clause != dp.name || f.isTest() && !tests || !u.target.CgoEnabled && slices.Contains(f.imports, "C") {
			return false
		}
		return graph.Matches(u.target, f.path, func(string) ([]byte, error) { return f.data, nil })
	})
}
