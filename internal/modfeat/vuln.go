package modfeat

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

// SourceVulncheck is the source of vulnerability diagnostics.
const SourceVulncheck = "govulncheck"

// Vulnerability is one govulncheck found in a required module.
type Vulnerability struct {
	Module, ID, Fixed string
	// Called reports that the code calls a vulnerable symbol.
	Called bool
}

// ParseVulncheck reads the output of `govulncheck -format json`.
func ParseVulncheck(r io.Reader) ([]Vulnerability, error) {
	type message struct {
		Finding *struct {
			OSV          string `json:"osv"`
			FixedVersion string `json:"fixed_version"`
			Trace        []struct {
				Module   string `json:"module"`
				Function string `json:"function"`
			} `json:"trace"`
		} `json:"finding"`
	}
	found := make(map[string]Vulnerability)
	dec := json.NewDecoder(r)
	for {
		var m message
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("modfeat: decode govulncheck output: %w", err)
		}
		if m.Finding == nil || len(m.Finding.Trace) == 0 {
			continue
		}
		// A finding is repeated at module, package and symbol level.
		at := m.Finding.Trace[0]
		key := at.Module + " " + m.Finding.OSV
		v := found[key]
		found[key] = Vulnerability{Module: at.Module, ID: m.Finding.OSV, Fixed: m.Finding.FixedVersion, Called: v.Called || at.Function != ""}
	}
	out := make([]Vulnerability, 0, len(found))
	for _, key := range slices.Sorted(maps.Keys(found)) {
		out = append(out, found[key])
	}
	return out, nil
}

// VulnDiagnostics reports on each requirement of f the vulnerabilities its
// version still has.
func VulnDiagnostics(f *modfile.File, found []Vulnerability) []Diagnostic {
	var diags []Diagnostic
	for _, req := range f.Require {
		for _, v := range found {
			if v.Module != req.Mod.Path || (v.Fixed != "" && semver.Compare(v.Fixed, req.Mod.Version) <= 0) {
				continue
			}
			d := Diagnostic{Range: lineRange(req.Syntax), Source: SourceVulncheck, Severity: SeverityInformation}
			use := "not called by the code"
			if v.Called {
				d.Severity, use = SeverityWarning, "called by the code"
			}
			d.Message = strings.Join([]string{req.Mod.Path, "has a vulnerability", use + ":", v.ID}, " ")
			if v.Fixed != "" {
				title := "Upgrade to " + v.Fixed
				d.Fixes = []Fix{{Title: title, Command: &Command{
					Action: ActionUpgrade,
					Title:  title,
					Args:   Args{GoCmdArgs: []string{"-d", "--", req.Mod.Path + "@" + v.Fixed}},
				}}}
			}
			diags = append(diags, d)
		}
	}
	return diags
}
