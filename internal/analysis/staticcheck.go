package analysis

import (
	"slices"
	"strings"

	"honnef.co/go/tools/analysis/lint"
	"honnef.co/go/tools/quickfix"
	"honnef.co/go/tools/simple"
	"honnef.co/go/tools/staticcheck"
	"honnef.co/go/tools/stylecheck"
)

// staticcheckDefaultNames is the staticcheck checks that run when the
// "staticcheck" setting is unset: the ones gopls picks, none of which needs
// staticcheck's intermediate representation or facts.
var staticcheckDefaultNames = strings.Fields(`
	QF1002 QF1003 QF1004 QF1009 QF1010 QF1012 S1000 S1001 S1003 S1004 S1007
	S1009 S1010 S1012 S1017 S1018 S1019 S1020 S1023 S1024 S1028 S1030 S1031
	S1032 S1033 S1034 S1035 S1036 S1037 S1038 S1039 S1040 SA1001 SA1004
	SA1005 SA1008 SA1012 SA1013 SA1016 SA2001 SA3000 SA3001 SA4000 SA4001
	SA4003 SA4004 SA4011 SA4013 SA4014 SA4016 SA4019 SA4020 SA4022 SA4024
	SA4025 SA4026 SA4027 SA4028 SA4029 SA4030 SA4032 SA5001 SA5003 SA5004
	SA5008 SA6005 SA6006 SA9002 SA9004 SA9006 SA9009 SA9010
`)

// staticcheckRedundantNames is the checks another analyzer already covers
// (printf, deprecated, waitgroup, appends), which gopls leaves out whatever
// the settings say.
var staticcheckRedundantNames = []string{"SA1006", "SA1019", "SA2000", "SA4021", "SA5009"}

func staticcheckAnalyzers() []*Analyzer {
	var out []*Analyzer
	for _, a := range slices.Concat(simple.Analyzers, stylecheck.Analyzers, quickfix.Analyzers, staticcheck.Analyzers) {
		name := a.Analyzer.Name
		if slices.Contains(staticcheckRedundantNames, name) {
			continue
		}
		out = append(out, &Analyzer{
			Pass:        a.Analyzer,
			Severity:    staticcheckSeverity(a.Doc.Severity),
			Staticcheck: true,
			NonDefault:  !slices.Contains(staticcheckDefaultNames, name),
		})
	}
	return out
}

// staticcheckSeverity maps a check's documented severity the way gopls does.
func staticcheckSeverity(s lint.Severity) Severity {
	switch s {
	case lint.SeverityError:
		return SeverityError
	case lint.SeverityInfo:
		return SeverityInformation
	case lint.SeverityHint:
		return SeverityHint
	default:
		return SeverityWarning
	}
}
