package server

import "slices"

// reanalyze runs the analyzers again over the packages of dirs that have open
// files, without checking them again.
//
// What analyzers report can follow from a dependency's doc comments and
// function bodies, which leave its importers' types, and so their checks, as
// they were.
func (a *analyzerScheduler) reanalyze(dirs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for pkgPath, u := range a.units {
		if slices.Contains(dirs, u.dir) {
			u.epoch++
			a.scheduleLocked(pkgPath, u)
		}
	}
}
