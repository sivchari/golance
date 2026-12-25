package analysis

import (
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/modernize"
	"golang.org/x/tools/go/analysis/suite/fix"
	"golang.org/x/tools/go/analysis/suite/vet"
)

// defaultAnalyzers is every analyzer golance runs unless told otherwise.
var defaultAnalyzers = strings.Fields(`
	any appends asmdecl assign atomic atomicalign atomictypes bloop bools
	buildtag cgocall composites copylocks deepequalerrors defers deprecated
	directive embed embedlit errorsas errorsastype fmtappendf forvar
	framepointer hostport httpresponse ifaceassert importcomment
	infertypeargs inline loopclosure lostcancel maprange mapsloop minmax
	newexpr nilfunc nilness nonewvars noresultvalues omitzero plusbuild printf
	rangeint reflecttypeassert reflecttypefor scannererr shift sigchanyzer
	simplifycompositelit simplifyrange simplifyslice slicesbackward slicesclip
	slicescontains slicessort slog sortslice sqlrowserr stditerators
	stdmethods stdversion stringintconv stringsbuilder stringscut
	stringscutprefix stringsseq structtag testingcontext testinggoroutine
	tests timeformat unmarshal unreachable unsafefuncs unsafeptr unusedfunc
	unusedparams unusedresult unusedwrite waitgroup waitgroupgo
`)

// optionalAnalyzers is every analyzer golance offers but leaves off.
var optionalAnalyzers = []string{"appendclipped", "fieldalignment", "shadow", "slicesdelete"}

// unimplemented is what gopls runs by default and golance does not have: its
// analyzers that golang.org/x/tools keeps internal to gopls. fillreturns and
// unusedvariable only attach fixes to type errors.
var unimplemented = []string{
	"errorsastypeshadow", "fillreturns", "ptrtoerror", "recursiveiter",
	"unusedvariable", "writestring", "yield",
}

func TestDefaultSettings_ExplicitDefaultSet(t *testing.T) {
	t.Parallel()
	var on, off []string
	for name, enabled := range DefaultSettings() {
		if enabled {
			on = append(on, name)
		} else {
			off = append(off, name)
		}
	}
	assertSameNames(t, "on by default", on, defaultAnalyzers)
	assertSameNames(t, "off by default", off, optionalAnalyzers)
}

// A suite that gains an analyzer must not change what golance runs without
// someone deciding so.
func TestRegistry_ClassifiesEveryUpstreamAnalyzer(t *testing.T) {
	t.Parallel()
	classified := slices.Concat(defaultAnalyzers, optionalAnalyzers)
	upstream := slices.Concat(vet.Suite, fix.Suite, modernize.Suite, []*goanalysis.Analyzer{
		modernize.AppendClippedAnalyzer, modernize.BLoopAnalyzer,
		modernize.FmtAppendfAnalyzer, modernize.SlicesDeleteAnalyzer,
	})
	for _, a := range upstream {
		if !slices.Contains(classified, a.Name) {
			t.Errorf("%s is in an x/tools suite but listed neither as default nor as optional", a.Name)
		}
	}
}

func TestDefaultSettings_GoplsParity(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not found on PATH; skipping golance-vs-gopls parity check")
	}
	out, err := exec.Command("gopls", "api-json").Output()
	if err != nil {
		t.Fatalf("gopls api-json: %v", err)
	}
	var api struct {
		Analyzers []struct {
			Name    string
			Default bool
		}
	}
	if err := json.Unmarshal(out, &api); err != nil {
		t.Fatalf("decode gopls api-json: %v", err)
	}
	// staticcheck's checks are named by a code and are out of scope.
	staticcheck := func(name string) bool {
		return slices.ContainsFunc([]string{"SA", "ST", "QF", "S1"}, func(p string) bool {
			return strings.HasPrefix(name, p)
		})
	}
	var gopls []string
	for _, a := range api.Analyzers {
		if a.Default && !staticcheck(a.Name) && !slices.Contains(unimplemented, a.Name) {
			gopls = append(gopls, a.Name)
		}
	}
	var golance []string
	for _, a := range Enabled(nil) {
		golance = append(golance, a.Name())
	}
	assertSameNames(t, "on by default, against gopls", golance, gopls)
}

func assertSameNames(t *testing.T, what string, got, want []string) {
	t.Helper()
	for _, name := range want {
		if !slices.Contains(got, name) {
			t.Errorf("%s: %s is missing", what, name)
		}
	}
	for _, name := range got {
		if !slices.Contains(want, name) {
			t.Errorf("%s: %s is unexpected", what, name)
		}
	}
}
