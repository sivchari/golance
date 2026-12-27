package server

import (
	"context"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
)

// fixAllMemo keeps what the fix-all analyzers found in each checked package.
//
// An editor asks for code actions on every cursor move, and a checked package
// never changes, so analyzing it once is enough. Entries last no longer than
// the package does.
type fixAllMemo struct {
	mu    sync.Mutex
	found map[weak.Pointer[check.CheckedPackage]]fixAllFound
}

type fixAllFound struct {
	analyzers string
	findings  []analysis.Diagnostic
}

// findings returns what analyzers report in cp. The result is shared and must
// not be changed.
func (m *fixAllMemo) findings(ctx context.Context, driver *analysis.Driver, pkg func() *analysis.Package, cp *check.CheckedPackage, analyzers []*analysis.Analyzer) ([]analysis.Diagnostic, error) {
	enabled := analyzerNames(analyzers)

	m.mu.Lock()
	found, ok := m.found[weak.Make(cp)]
	m.mu.Unlock()
	if ok && found.analyzers == enabled {
		return found.findings, nil
	}

	findings, err := driver.Analyze(ctx, pkg(), analyzers)
	if err != nil {
		return nil, err
	}
	m.keep(cp, enabled, findings)
	return findings, nil
}

// analyzed records what a run of the enabled analyzers found in cp, which
// spares running the fix-all ones of them over it again.
func (m *fixAllMemo) analyzed(cp *check.CheckedPackage, enabled []*analysis.Analyzer, findings []analysis.Diagnostic) {
	// Only findings with a fix are ever applied.
	fixable := slices.DeleteFunc(slices.Clone(findings), func(d analysis.Diagnostic) bool { return len(d.Fixes) == 0 })
	m.keep(cp, analyzerNames(analysis.FixAllAnalyzers(enabled)), slices.Clip(fixable))
}

func analyzerNames(analyzers []*analysis.Analyzer) string {
	names := make([]string, len(analyzers))
	for i, a := range analyzers {
		names[i] = a.Pass.Name
	}
	return strings.Join(names, ",")
}

// keep records findings as those of the enabled analyzers in cp.
func (m *fixAllMemo) keep(cp *check.CheckedPackage, enabled string, findings []analysis.Diagnostic) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for old := range m.found {
		if old.Value() == nil {
			delete(m.found, old)
		}
	}
	if m.found == nil {
		m.found = make(map[weak.Pointer[check.CheckedPackage]]fixAllFound)
	}
	m.found[weak.Make(cp)] = fixAllFound{analyzers: enabled, findings: findings}
}
