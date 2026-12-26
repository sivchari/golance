// Package analysis runs go/analysis analyzers over packages golance has
// already type-checked and turns their findings into protocol-independent
// diagnostics with suggested fixes.
package analysis

import (
	"errors"
	"slices"
	"strings"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/atomicalign"
	"golang.org/x/tools/go/analysis/passes/deepequalerrors"
	"golang.org/x/tools/go/analysis/passes/fieldalignment"
	"golang.org/x/tools/go/analysis/passes/inline"
	"golang.org/x/tools/go/analysis/passes/modernize"
	"golang.org/x/tools/go/analysis/passes/nilness"
	"golang.org/x/tools/go/analysis/passes/shadow"
	"golang.org/x/tools/go/analysis/passes/sortslice"
	"golang.org/x/tools/go/analysis/passes/unusedwrite"
	"golang.org/x/tools/go/analysis/suite/fix"
	"golang.org/x/tools/go/analysis/suite/vet"
)

// Severity is how prominently a diagnostic is meant to be shown.
type Severity int

// Severity levels an analyzer can have.
const (
	SeverityWarning Severity = iota + 1
	SeverityInformation
	SeverityHint
	SeverityError
)

// Tag marks a diagnostic for special rendering.
type Tag int

// Tags a diagnostic can carry.
const (
	TagUnnecessary Tag = iota + 1
	TagDeprecated
)

// Analyzer is a go/analysis analyzer together with how golance presents it.
type Analyzer struct {
	Pass     *goanalysis.Analyzer
	Severity Severity
	Tags     []Tag
	// NonDefault excludes the analyzer unless the settings ask for it.
	NonDefault bool
	// Staticcheck marks a check the "staticcheck" setting turns on or off.
	Staticcheck bool
}

// Name returns the name the "analyses" setting refers to the analyzer by.
func (a *Analyzer) Name() string { return a.Pass.Name }

const goplsAnalysisDocs = "https://pkg.go.dev/golang.org/x/tools/gopls/internal/analysis/"

// The names of golance's own analyzers, which the "analyses" setting and
// clients' diagnostic sources spell the way gopls does.
const (
	nameDeprecated           = "deprecated"
	nameEmbed                = "embed"
	nameErrorsAsTypeShadow   = "errorsastypeshadow"
	namePtrToError           = "ptrtoerror"
	nameRecursiveIter        = "recursiveiter"
	nameWriteString          = "writestring"
	nameYield                = "yield"
	nameInferTypeArgs        = "infertypeargs"
	nameMapRange             = "maprange"
	nameNoNewVars            = "nonewvars"
	nameNoResultValues       = "noresultvalues"
	nameSimplifyCompositeLit = "simplifycompositelit"
	nameSimplifyRange        = "simplifyrange"
	nameSimplifySlice        = "simplifyslice"
	nameUnusedFunc           = "unusedfunc"
	nameUnusedParams         = "unusedparams"
)

// errNoInspector reports a pass run without the result it requires.
var errNoInspector = errors.New("analysis: no inspector")

// registry lists every analyzer golance knows, sorted by name. The severities
// and the default set follow gopls, so switching servers changes nothing a
// user sees.
var registry = buildRegistry()

// defaultNames is the set of analyzers that run unless the settings say
// otherwise. It is spelled out so that an analyzer a suite gains stays off
// until it has been compared with gopls.
var defaultNames = strings.Fields(`
	any appends asmdecl assign atomic atomicalign atomictypes bloop bools
	buildtag cgocall composites copylocks deepequalerrors defers deprecated
	directive embed embedlit errorsas errorsastype errorsastypeshadow
	fmtappendf forvar
	framepointer hostport httpresponse ifaceassert importcomment
	infertypeargs inline loopclosure lostcancel maprange mapsloop minmax
	newexpr nilfunc nilness nonewvars noresultvalues omitzero plusbuild printf
	ptrtoerror rangeint recursiveiter reflecttypeassert reflecttypefor scannererr shift sigchanyzer
	simplifycompositelit simplifyrange simplifyslice slicesbackward slicesclip
	slicescontains slicessort slog sortslice sqlrowserr stditerators
	stdmethods stdversion stringintconv stringsbuilder stringscut
	stringscutprefix stringsseq structtag testingcontext testinggoroutine
	tests timeformat unmarshal unreachable unsafefuncs unsafeptr unusedfunc
	unusedparams unusedresult unusedwrite waitgroup waitgroupgo writestring
	yield
`)

func buildRegistry() []*Analyzer {
	var out []*Analyzer
	add := func(severity Severity, passes ...*goanalysis.Analyzer) {
		for _, p := range passes {
			if !slices.ContainsFunc(out, func(a *Analyzer) bool { return a.Name() == p.Name }) {
				out = append(out, &Analyzer{Pass: p, Severity: severity, NonDefault: !slices.Contains(defaultNames, p.Name)})
			}
		}
	}

	// The fixers come first: some of them also belong to vet, and keep the
	// lower severity.
	add(SeverityHint, fix.Suite...)
	add(SeverityWarning, vet.Suite...)
	add(SeverityWarning,
		atomicalign.Analyzer,
		deepequalerrors.Analyzer,
		embedAnalyzer,
		errorsastypeshadowAnalyzer,
		modernize.BLoopAnalyzer,
		modernize.FmtAppendfAnalyzer,
		nilness.Analyzer,
		nonewvarsAnalyzer,
		noresultvaluesAnalyzer,
		ptrtoerrorAnalyzer,
		recursiveiterAnalyzer,
		sortslice.Analyzer,
		writestringAnalyzer,
		yieldAnalyzer,
	)
	add(SeverityInformation,
		infertypeargsAnalyzer,
		simplifycompositelitAnalyzer,
		simplifyrangeAnalyzer,
		simplifysliceAnalyzer,
		unusedfuncAnalyzer,
		unusedparamsAnalyzer,
		unusedwrite.Analyzer,
	)
	add(SeverityHint,
		deprecatedAnalyzer,
		maprangeAnalyzer,
		modernize.AppendClippedAnalyzer,
		modernize.SlicesDeleteAnalyzer,
		shadow.Analyzer,
		fieldalignment.Analyzer,
	)
	for _, a := range out {
		switch a.Pass {
		case deprecatedAnalyzer:
			a.Tags = []Tag{TagDeprecated}
		case inline.Analyzer:
			a.Pass = inlineAnalyzer
		}
	}

	out = append(out, staticcheckAnalyzers()...)

	slices.SortFunc(out, func(a, b *Analyzer) int { return strings.Compare(a.Name(), b.Name()) })
	return out
}

// Analyzers returns every known analyzer, sorted by name.
func Analyzers() []*Analyzer { return slices.Clone(registry) }

// DefaultSettings returns the "analyses" setting's default: whether each
// known analyzer runs.
func DefaultSettings() map[string]bool {
	out := make(map[string]bool, len(registry))
	for _, a := range registry {
		out[a.Name()] = !a.NonDefault
	}
	return out
}

// Enabled returns the analyzers to run under settings, the "analyses" map
// from analyzer name to on or off, with the "staticcheck" setting unset.
// Names absent from settings keep their default, and unknown names are
// ignored.
func Enabled(settings map[string]bool) []*Analyzer {
	return EnabledWithStaticcheck(settings, nil)
}

// EnabledWithStaticcheck is Enabled with the "staticcheck" setting: true
// turns every staticcheck check on, false turns them all off and nil leaves
// the default subset. A check named in settings follows its entry there.
func EnabledWithStaticcheck(settings map[string]bool, staticcheck *bool) []*Analyzer {
	out := make([]*Analyzer, 0, len(registry))
	for _, a := range registry {
		on, set := settings[a.Name()]
		if !set {
			on = !a.NonDefault
			if a.Staticcheck && staticcheck != nil {
				on = *staticcheck
			}
		}
		if on {
			out = append(out, a)
		}
	}
	return out
}
