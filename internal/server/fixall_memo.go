package server

import (
	"context"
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
	names := make([]string, len(analyzers))
	for i, a := range analyzers {
		names[i] = a.Pass.Name
	}
	enabled := strings.Join(names, ",")
	key := weak.Make(cp)

	m.mu.Lock()
	found, ok := m.found[key]
	m.mu.Unlock()
	if ok && found.analyzers == enabled {
		return found.findings, nil
	}

	findings, err := driver.Analyze(ctx, pkg(), analyzers)
	if err != nil {
		return nil, err
	}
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
	m.found[key] = fixAllFound{analyzers: enabled, findings: findings}
	return findings, nil
}
