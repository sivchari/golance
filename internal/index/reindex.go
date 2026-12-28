package index

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// FileReader reads a file's content, e.g. from disk or an editor overlay.
type FileReader func(path string) ([]byte, error)

// ReindexPackages brings db up to date after the packages in changed were
// edited: it resolves each of them, read through reader so that unsaved editor
// state is honored, and its reverse-dependency closure (see [Affected]). Every
// package is processed once, so that what is recorded for it never mixes the
// old state of one change with the new state of another. None of this decides
// whether to propagate a change: each package resolves its own blob key from its
// content and its direct dependencies' export hashes (see the package doc), so
// one whose inputs did not change is skipped, and a body-only edit stops there.
//
// What depends on a changed package that could not be processed keeps what is
// recorded for it.
//
// Calls on one db must not overlap: one would record packages against what the
// other had yet to write, and replace what it wrote with what was read before.
func ReindexPackages(ctx context.Context, snap *graph.Snapshot, db *store.DB, cas *store.CAS, changed []string, reader FileReader, opts *Options) (Stats, error) {
	run := newIndexRun(ctx, snap, db, cas, opts)

	var stats Stats
	edited := make(map[string]bool, len(changed))
	for _, path := range changed {
		edited[path] = true
	}
	// lost holds the changed packages that failed and what depends on them.
	lost := make(map[string]bool)
	var firstErr error
	for _, path := range Affected(snap, changed) {
		if err := ctx.Err(); err != nil {
			firstErr = errors.Join(firstErr, err)
			break
		}
		if pkg, ok := snap.Package(path); ok && dependsOn(pkg, lost) {
			lost[path] = true
			continue
		}
		// Only explicitly edited packages can have an overlay.
		read, trustStat := FileReader(readFileDisk), true
		if edited[path] {
			read, trustStat = reader, false
		}
		fatal, err := run.reindexOne(ctx, path, read, trustStat, &stats)
		if run.opts.Checked != nil {
			run.opts.Checked(path, err)
		}
		if err != nil {
			firstErr = errors.Join(firstErr, err)
			if edited[path] {
				lost[path] = true
			}
			if fatal {
				break
			}
		}
	}
	stats.Elapsed = time.Since(run.started)
	stats.CacheGenerations = run.gens.count()
	return stats, firstErr
}

// dependsOn reports whether pkg imports one of paths, from its production or
// its in-package test files.
func dependsOn(pkg *graph.Package, paths map[string]bool) bool {
	has := func(imp string) bool { return paths[imp] }
	return len(paths) > 0 && (slices.ContainsFunc(pkg.Imports, has) || slices.ContainsFunc(pkg.TestImports, has))
}

// Affected returns the packages a change to changed can affect, changed
// included, in the order [ReindexPackages] processes them: each after those of
// them it imports, which the dependency-key lookups require, and otherwise the
// nearest importers of a changed package first. A path snap does not have is
// left out.
func Affected(snap *graph.Snapshot, changed []string) []string {
	return inDependencyOrder(snap, distances(snap, changed))
}

// distances returns, for every package of changed and every one importing one,
// how many imports lie between it and the nearest of changed.
func distances(snap *graph.Snapshot, changed []string) map[string]int {
	distance := make(map[string]int)
	var queue []string
	for _, path := range changed {
		if _, ok := snap.Package(path); ok {
			if _, seen := distance[path]; !seen {
				distance[path] = 0
				queue = append(queue, path)
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, importer := range snap.Importers(queue[i]) {
			if _, seen := distance[importer]; !seen {
				distance[importer] = distance[queue[i]] + 1
				queue = append(queue, importer)
			}
		}
	}

	return distance
}

// inDependencyOrder returns the packages of distance, each after those of them
// it imports, and otherwise the nearest first.
func inDependencyOrder(snap *graph.Snapshot, distance map[string]int) []string {
	// waiting counts the imports each package still waits for. An import
	// snap.Order does not place earlier, of a test-only cycle, is none.
	waiting := make(map[string]int, len(distance))
	for path := range distance {
		for _, importer := range snap.Importers(path) {
			if snap.Before(path, importer) {
				waiting[importer]++
			}
		}
	}
	nearer := func(a, b string) int {
		if c := cmp.Compare(distance[a], distance[b]); c != 0 {
			return c
		}
		if snap.Before(a, b) {
			return -1
		}
		return 1
	}
	var ready []string
	for path := range distance {
		if waiting[path] == 0 {
			ready = append(ready, path)
		}
	}
	slices.SortFunc(ready, nearer)

	ordered := make([]string, 0, len(distance))
	for len(ready) > 0 {
		path := ready[0]
		ready = ready[1:]
		ordered = append(ordered, path)
		for _, importer := range snap.Importers(path) {
			if !snap.Before(path, importer) {
				continue
			}
			waiting[importer]--
			if waiting[importer] == 0 {
				at, _ := slices.BinarySearchFunc(ready, importer, nearer)
				ready = slices.Insert(ready, at, importer)
			}
		}
	}
	return ordered
}

// reindexOne persists one package. A failed package check is local, but
// a failed database write prevents the rest of the run from making progress.
// Refreshing disk stats is best-effort.
func (r *indexRun) reindexOne(ctx context.Context, path string, reader FileReader, trustStat bool, stats *Stats) (fatal bool, err error) {
	outcome, skipped, typeChecked, err := r.processUnitRecovered(ctx, path, reader, trustStat)
	if err != nil {
		stats.Errors++
		// What was recorded may no longer hold. A write that fails here fails
		// again where the next package is persisted.
		if ctx.Err() == nil {
			_ = r.db.DeleteReport(store.Hash(path))
		}
		return false, fmt.Errorf("index: reindex: %s: %w", path, err)
	}
	if skipped {
		stats.Skipped++
	} else {
		stats.Processed++
		stats.Changed = append(stats.Changed, path)
		if typeChecked {
			stats.TypeChecked++
		}
	}
	if outcome == nil {
		return false, nil
	}
	if outcome.entry != nil {
		if err := r.db.PutUnit(outcome.entry); err != nil {
			stats.Errors++
			return true, fmt.Errorf("index: reindex: persist %s: %w", path, err)
		}
	}
	if outcome.ptrRefresh != nil {
		_ = r.db.PutUnitPointersBatch(map[uint64]store.UnitPointer{outcome.pkgHash: *outcome.ptrRefresh})
	}
	return false, nil
}
