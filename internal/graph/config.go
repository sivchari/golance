package graph

import (
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// DirectoryFilters is gopls's "directoryFilters" setting: entries of the form
// "+dir" or "-dir", relative to the workspace root, where "**" matches any
// number of directories. The last matching entry wins.
type DirectoryFilters []string

// DefaultDirectoryFilter is gopls's default "directoryFilters" entry, applied
// when no filters are set.
const DefaultDirectoryFilter = "-**/node_modules"

// matcher compiles f into a predicate reporting whether the root-relative,
// slash-separated directory rel is excluded. Entries without a leading "+" or
// "-" are ignored.
func (f DirectoryFilters) matcher() func(rel string) bool {
	type filter struct {
		re      *regexp.Regexp
		exclude bool
	}
	filters := make([]filter, 0, len(f))
	for _, entry := range f {
		if entry == "" || (entry[0] != '+' && entry[0] != '-') {
			continue
		}
		filters = append(filters, filter{re: filterRegexp(entry[1:]), exclude: entry[0] == '-'})
	}
	return func(rel string) bool {
		dir := rel + "/"
		excluded := false
		for _, flt := range filters {
			if flt.re.MatchString(dir) {
				excluded = flt.exclude
			}
		}
		return excluded
	}
}

// filterRegexp translates one directory filter, without its operator, into a
// regexp matched against a "/"-terminated relative directory. "**" matches
// zero or more whole directories, as gopls documents it.
func filterRegexp(dir string) *regexp.Regexp {
	dir = strings.TrimSuffix(filepath.ToSlash(dir), "/")
	if dir == "" {
		return regexp.MustCompile(".*")
	}
	var b strings.Builder
	b.WriteString("^")
	for seg := range strings.SplitSeq(dir, "/") {
		if seg == "**" {
			b.WriteString("(?:[^/]+/)*")
		} else {
			b.WriteString(regexp.QuoteMeta(seg))
			b.WriteString("/")
		}
	}
	return regexp.MustCompile(b.String())
}

// appliedFilters is the filters Load applies: o's own, or gopls's default,
// which keeps npm packages shipping Go sources out of the workspace. The
// default is not part of ConfigKey.
func (o *Options) appliedFilters() DirectoryFilters {
	if o.DirectoryFilters == nil {
		return DirectoryFilters{DefaultDirectoryFilter}
	}
	return *o.DirectoryFilters
}

// directoryFilters returns o's filters, or nil when none are set.
func (o *Options) directoryFilters() DirectoryFilters {
	if o.DirectoryFilters == nil {
		return nil
	}
	return *o.DirectoryFilters
}

// envOverrides returns o.Env as sorted "KEY=VALUE" entries.
func (o *Options) envOverrides() []string {
	out := make([]string, 0, len(o.Env))
	for k, v := range o.Env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// environ returns the environment go commands run with under o: the
// process's own, overridden by o.Env and, when Offline, by GOPROXY=off.
func (o *Options) environ() []string {
	overrides := o.envOverrides()
	if o.Offline {
		overrides = append(overrides, "GOPROXY=off")
	}
	return MergeEnv(os.Environ(), overrides)
}

// MergeEnv returns base, an os.Environ-style slice, with each entry of
// overrides replacing every same-named entry of base.
func MergeEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return base
	}
	names := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		name, _, _ := strings.Cut(kv, "=")
		names[name] = true
	}
	out := slices.DeleteFunc(slices.Clone(base), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return names[name]
	})
	return append(out, overrides...)
}

// ConfigKey identifies the user-controlled configuration in o (BuildFlags,
// Env, DirectoryFilters). It is "" when none is set, so that the default
// configuration keeps its existing cache names.
func (o *Options) ConfigKey() string {
	filters := o.directoryFilters()
	if len(o.BuildFlags) == 0 && len(o.Env) == 0 && len(filters) == 0 {
		return ""
	}
	h := fnv.New64a()
	for _, group := range [][]string{o.BuildFlags, o.envOverrides(), filters} {
		for _, s := range group {
			_, _ = h.Write([]byte(s))
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte{1})
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// fingerprint is the value recorded as a Snapshot's BuildFlagsFingerprint for
// a Load under o with environment env.
func (o *Options) fingerprint(env []string) string {
	fp := buildFlagsFingerprint(o.BuildFlags, env)
	// Env and DirectoryFilters can change what Load computes through
	// variables buildFlagsFingerprint does not read.
	if len(o.Env) == 0 && len(o.directoryFilters()) == 0 {
		return fp
	}
	return fp + "-" + o.ConfigKey()
}

// excludeDirectories removes from pkgs every package in a directory under
// root that filters excludes, unless an included workspace package imports it
// (directly or transitively), in which case it stays a workspace package.
func excludeDirectories(pkgs map[string]*Package, root string, filters DirectoryFilters) {
	if len(filters) == 0 {
		return
	}
	excluded := filters.matcher()
	isExcluded := func(p *Package) bool {
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return false
		}
		return excluded(filepath.ToSlash(rel))
	}

	var included []string
	for path, p := range pkgs {
		if (p.Root || p.ForTest != "") && !isExcluded(p) {
			included = append(included, path)
		}
	}
	keep := importClosure(pkgs, included)
	for path, p := range pkgs {
		if !keep[path] && (p.Root || p.ForTest != "") {
			delete(pkgs, path)
		}
	}
}

// importClosure returns from, which must all be in pkgs, and every package in
// pkgs they import directly or transitively, test imports included.
func importClosure(pkgs map[string]*Package, from []string) map[string]bool {
	seen := make(map[string]bool, len(pkgs))
	var queue []string
	visit := func(paths []string) {
		for _, path := range paths {
			if _, ok := pkgs[path]; ok && !seen[path] {
				seen[path] = true
				queue = append(queue, path)
			}
		}
	}
	visit(from)
	for len(queue) > 0 {
		p := pkgs[queue[0]]
		queue = queue[1:]
		visit(p.Imports)
		visit(p.TestImports)
	}
	return seen
}
