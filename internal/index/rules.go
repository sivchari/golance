package index

import (
	"fmt"
	"hash/fnv"
	"maps"
	"slices"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
)

// ruleDep names the entry of a unit's key for the import rules. No import path
// starts with "!".
const ruleDep = "!rules"

// ruleEntry folds into a unit's key what the import rules say of pkg's imports.
// The unit's report shows it, and neither the unit's content nor its
// dependencies' export data need show a change of it, such as of the name of an
// imported package the graph loads anew. A unit that breaks no rule has no
// entry, so that its key is what it was.
func ruleEntry(snap *graph.Snapshot, pkg *graph.Package) (depExportEntry, bool) {
	problems := check.RuleProblems(snap, pkg.ImportPath, slices.Concat(pkg.Imports, pkg.TestImports))
	if len(problems) == 0 {
		return depExportEntry{}, false
	}
	h := fnv.New64a()
	for _, path := range slices.Sorted(maps.Keys(problems)) {
		p := problems[path]
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00", path, p.Reason, p.Detail)
	}
	return depExportEntry{path: ruleDep, exportHash: h.Sum64()}, true
}
