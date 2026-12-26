package analysis

import (
	"go/token"
	"strconv"
	"sync"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inline"
)

// inlineAnalyzer is x/tools' inline analyzer reporting what gopls reports:
// every call of an inlinable function, with a fix where inlining gives a tidy
// result.
var inlineAnalyzer = newInlineAnalyzer()

// inlineMu guards the inline analyzer's lazy_edits flag, which is global.
var inlineMu sync.Mutex

const categoryInlineCall = "inline_call"

func newInlineAnalyzer() *goanalysis.Analyzer {
	wrapped := *inline.Analyzer
	wrapped.Run = runInline
	return &wrapped
}

// runInline runs the analyzer twice. Only with lazy_edits does it report a
// call it cannot inline tidily, and only without does it compute the edits;
// in that mode it reports why it cannot, which gopls never publishes.
func runInline(pass *goanalysis.Pass) (any, error) {
	inlineMu.Lock()
	defer inlineMu.Unlock()

	found, result, err := collectInline(pass, true)
	if err != nil {
		return nil, err
	}
	var eager []goanalysis.Diagnostic
	for i := range found {
		if found[i].Category == categoryInlineCall {
			if eager, _, err = collectInline(pass, false); err != nil {
				return nil, err
			}
			break
		}
	}

	fixes := make(map[token.Pos][]goanalysis.SuggestedFix, len(eager))
	for i := range eager {
		if eager[i].Category == categoryInlineCall {
			fixes[eager[i].Pos] = eager[i].SuggestedFixes
		}
	}
	for _, diag := range found {
		if diag.Category == categoryInlineCall {
			diag.SuggestedFixes = fixes[diag.Pos]
		}
		pass.Report(diag)
	}
	return result, nil
}

// collectInline returns what the inline analyzer reports with lazy_edits set
// to lazy. The caller holds inlineMu.
func collectInline(pass *goanalysis.Pass, lazy bool) ([]goanalysis.Diagnostic, any, error) {
	if err := inline.Analyzer.Flags.Set("lazy_edits", strconv.FormatBool(lazy)); err != nil {
		return nil, nil, err
	}
	var found []goanalysis.Diagnostic
	collecting := *pass
	collecting.Report = func(diag goanalysis.Diagnostic) { found = append(found, diag) }
	result, err := inline.Analyzer.Run(&collecting)
	return found, result, err
}
