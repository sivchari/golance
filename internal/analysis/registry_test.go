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

// defaultStaticcheck is the staticcheck checks golance runs unless the
// settings say otherwise.
var defaultStaticcheck = strings.Fields(`
	QF1002 QF1003 QF1004 QF1009 QF1010 QF1012 S1000 S1001 S1003 S1004 S1007
	S1009 S1010 S1012 S1017 S1018 S1019 S1020 S1023 S1024 S1028 S1030 S1031
	S1032 S1033 S1034 S1035 S1036 S1037 S1038 S1039 S1040 SA1001 SA1004
	SA1005 SA1008 SA1012 SA1013 SA1016 SA2001 SA3000 SA3001 SA4000 SA4001
	SA4003 SA4004 SA4011 SA4013 SA4014 SA4016 SA4019 SA4020 SA4022 SA4024
	SA4025 SA4026 SA4027 SA4028 SA4029 SA4030 SA4032 SA5001 SA5003 SA5004
	SA5008 SA6005 SA6006 SA9002 SA9004 SA9006 SA9009 SA9010
`)

// optionalStaticcheck is the staticcheck checks golance offers but leaves off.
var optionalStaticcheck = strings.Fields(`
	QF1001 QF1005 QF1006 QF1007 QF1008 QF1011 S1002 S1005 S1006 S1008 S1011
	S1016 S1021 S1025 S1029 SA1000 SA1002 SA1003 SA1007 SA1010 SA1011 SA1014
	SA1015 SA1017 SA1018 SA1020 SA1021 SA1023 SA1024 SA1025 SA1026 SA1027
	SA1028 SA1029 SA1030 SA1031 SA1032 SA2002 SA2003 SA4005 SA4006 SA4008
	SA4009 SA4010 SA4012 SA4015 SA4017 SA4018 SA4023 SA4031 SA5000 SA5002
	SA5005 SA5007 SA5010 SA5012 SA6000 SA6001 SA6002 SA6003 SA9001 SA9003
	SA9005 SA9007 SA9008 ST1000 ST1001 ST1003 ST1005 ST1006 ST1008 ST1011
	ST1012 ST1013 ST1015 ST1016 ST1017 ST1018 ST1019 ST1020 ST1021 ST1022
	ST1023
`)

// optionalAnalyzers is every analyzer golance offers but leaves off.
var optionalAnalyzers = []string{"appendclipped", "fieldalignment", "shadow", "slicesdelete"}

// unimplemented is what gopls runs by default and golance does not have: its
// analyzers that golang.org/x/tools keeps internal to gopls. fillreturns and
// unusedvariable only attach fixes to type errors.
var unimplemented = []string{"fillreturns", "unusedvariable"}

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
	assertSameNames(t, "on by default", on, slices.Concat(defaultAnalyzers, defaultStaticcheck))
	assertSameNames(t, "off by default", off, slices.Concat(optionalAnalyzers, optionalStaticcheck))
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
	// staticcheck's checks are named by a code.
	staticcheck := func(name string) bool {
		return slices.ContainsFunc([]string{"SA", "ST", "QF", "S1"}, func(p string) bool {
			return strings.HasPrefix(name, p)
		})
	}
	var gopls, goplsStaticcheck []string
	for _, a := range api.Analyzers {
		if a.Default && !slices.Contains(unimplemented, a.Name) {
			gopls = append(gopls, a.Name)
		}
		if staticcheck(a.Name) {
			goplsStaticcheck = append(goplsStaticcheck, a.Name)
		}
	}
	// An analyzer this gopls does not have has no default to compare with;
	// TestDefaultSettings_ExplicitDefaultSet still holds golance's own.
	known := make(map[string]bool, len(api.Analyzers))
	for _, a := range api.Analyzers {
		known[a.Name] = true
	}
	var golance, golanceStaticcheck []string
	for _, a := range Enabled(nil) {
		if !known[a.Name()] {
			t.Logf("not compared, this gopls has no such analyzer: %s", a.Name())
			continue
		}
		golance = append(golance, a.Name())
	}
	for _, a := range Analyzers() {
		if a.Staticcheck {
			golanceStaticcheck = append(golanceStaticcheck, a.Name())
		}
	}
	assertSameNames(t, "on by default, against gopls", golance, gopls)
	assertSameNames(t, "staticcheck checks, against gopls", golanceStaticcheck, goplsStaticcheck)
}

func TestEnabledWithStaticcheck(t *testing.T) {
	t.Parallel()
	all := slices.Concat(defaultStaticcheck, optionalStaticcheck)
	on, off := true, false
	tests := []struct {
		name        string
		analyses    map[string]bool
		staticcheck *bool
		want        []string
	}{
		{name: "unset", want: defaultStaticcheck},
		{name: "true", staticcheck: &on, want: all},
		{name: "false", staticcheck: &off, want: nil},
		{
			name:        "analyses wins over false",
			analyses:    map[string]bool{"SA4006": true},
			staticcheck: &off,
			want:        []string{"SA4006"},
		},
		{
			name:        "analyses wins over true",
			analyses:    map[string]bool{"SA4000": false},
			staticcheck: &on,
			want:        slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == "SA4000" }),
		},
		{
			name:     "analyses over unset",
			analyses: map[string]bool{"ST1000": true, "S1000": false},
			want: append(slices.DeleteFunc(slices.Clone(defaultStaticcheck), func(n string) bool {
				return n == "S1000"
			}), "ST1000"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			for _, a := range EnabledWithStaticcheck(tc.analyses, tc.staticcheck) {
				if a.Staticcheck {
					got = append(got, a.Name())
				}
			}
			assertSameNames(t, "enabled staticcheck checks", got, tc.want)
		})
	}
}

// The staticcheck setting does not touch the other analyzers.
func TestEnabledWithStaticcheck_LeavesOtherAnalyzers(t *testing.T) {
	t.Parallel()
	off := false
	var got []string
	for _, a := range EnabledWithStaticcheck(nil, &off) {
		got = append(got, a.Name())
	}
	assertSameNames(t, "enabled with staticcheck off", got, defaultAnalyzers)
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
