package check

import (
	"maps"
	"slices"

	"github.com/sivchari/golance/internal/typecheck"
)

// goVersion returns the version packages in dir are type-checked with, "" if
// Options.GoVersion is unset or knows none.
func (e *Engine) goVersion(dir string) string {
	if e.opts.GoVersion == nil {
		return ""
	}
	return typecheck.LangVersion(e.opts.GoVersion(dir))
}

// OutdatedGoVersions returns the directories of the packages whose module now
// declares another Go version than they were last checked with, sorted, for
// the caller to have them checked again: no file of theirs changed, so nothing
// else does.
func (e *Engine) OutdatedGoVersions() []string {
	e.mu.Lock()
	checked := maps.Clone(e.goVersions)
	e.mu.Unlock()
	// Reading go.mod files happens outside e.mu.
	var dirs []string
	for key, v := range checked {
		if e.goVersion(key.dir) != v {
			dirs = append(dirs, key.dir)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}
