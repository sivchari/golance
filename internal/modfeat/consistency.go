package modfeat

import (
	"bytes"
	"strings"

	"golang.org/x/mod/modfile"
)

// SumDiagnostics reports, on the module line, a go.sum lacking the go.mod
// checksum of a requirement, which the go command refuses to build with.
func SumDiagnostics(f *modfile.File, sum []byte) []Diagnostic {
	listed := make(map[string]bool)
	for line := range strings.Lines(string(sum)) {
		if fields := strings.Fields(line); len(fields) == 3 {
			listed[fields[0]+" "+fields[1]] = true
		}
	}
	for _, req := range f.Require {
		mod := req.Mod
		if rep := replacement(f, mod.Path, mod.Version); rep != nil {
			mod = rep.New
		}
		if mod.Version == "" || listed[mod.Path+" "+mod.Version+"/go.mod"] {
			continue
		}
		return moduleDiagnostic(f, "go.sum is out of sync with go.mod. Please update it by applying the quick fix.",
			ActionTidy, "Run go mod tidy")
	}
	return nil
}

// VendorDiagnostics reports a vendor/modules.txt that no longer lists the
// go.mod's requirements.
func VendorDiagnostics(f *modfile.File, modulesTxt []byte) []Diagnostic {
	listed := make(map[string]bool)
	for line := range bytes.Lines(modulesTxt) {
		// "# path version [=> replacement]" heads each vendored module.
		if fields := strings.Fields(string(line)); len(fields) >= 3 && fields[0] == "#" {
			listed[fields[1]+" "+fields[2]] = true
		}
	}
	for _, req := range f.Require {
		if !listed[req.Mod.Path+" "+req.Mod.Version] {
			return moduleDiagnostic(f, "inconsistent vendoring: "+req.Mod.Path+"@"+req.Mod.Version+" is not in vendor/modules.txt",
				ActionVendor, "Run go mod vendor")
		}
	}
	return nil
}

func moduleDiagnostic(f *modfile.File, message string, action Action, title string) []Diagnostic {
	var at Range
	if f.Module != nil && f.Module.Syntax != nil {
		at = lineRange(f.Module.Syntax)
	}
	return []Diagnostic{{
		Range:    at,
		Severity: SeverityError,
		Source:   SourceTidy,
		Message:  message,
		Fixes:    []Fix{{Title: title, Command: &Command{Action: action, Title: title}}},
	}}
}
