package modfeat

import (
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/sivchari/golance/internal/diff"
)

// Tidy is how a go.mod differs from what `go mod tidy` makes of it.
type Tidy struct {
	// Diagnostics are the go.mod's.
	Diagnostics []Diagnostic
	// missing are the requirements tidy would add.
	missing []*modfile.Require
	// all are the requirements of the tidied file.
	all []module.Version
}

// CompareTidy reports, as gopls does, the requirements of text, parsed as f,
// that tidied drops, marks differently or adds.
func CompareTidy(f, tidied *modfile.File, text []byte) Tidy {
	var t Tidy
	old := make(map[string]*modfile.Require, len(f.Require))
	for _, req := range f.Require {
		old[req.Mod.Path] = req
	}
	wanted := make(map[string]bool, len(tidied.Require))
	for _, req := range tidied.Require {
		t.all = append(t.all, req.Mod)
		wanted[req.Mod.Path] = true
		have, ok := old[req.Mod.Path]
		switch {
		case !ok:
			t.missing = append(t.missing, req)
			t.Diagnostics = append(t.Diagnostics, missingDiagnostic(f, req))
		case have.Indirect != req.Indirect:
			t.Diagnostics = append(t.Diagnostics, directnessDiagnostic(text, have))
		}
	}
	unused := slices.DeleteFunc(slices.Clone(f.Require), func(req *modfile.Require) bool { return wanted[req.Mod.Path] })
	only := len(t.Diagnostics) == 0 && len(unused) == 1
	for _, req := range unused {
		t.Diagnostics = append(t.Diagnostics, Diagnostic{
			Range:    lineRange(req.Syntax),
			Severity: SeverityWarning,
			Source:   SourceTidy,
			Message:  req.Mod.Path + " is not used in this module",
			Fixes: []Fix{{
				Title: "Remove dependency: " + req.Mod.Path,
				Command: &Command{
					Action: ActionRemove,
					Title:  "Remove dependency: " + req.Mod.Path,
					Args:   Args{ModulePath: req.Mod.Path, OnlyDiagnostic: only},
				},
			}},
		})
	}
	return t
}

// Missing reports whether tidy would add a requirement.
func (t Tidy) Missing() bool { return len(t.missing) > 0 }

// ForImport returns the diagnostic of importing path when its module is one
// tidy would add to the go.mod. The range is left to the caller.
func (t Tidy) ForImport(path string) (Diagnostic, bool) {
	var best module.Version
	for _, mod := range t.all {
		if (path == mod.Path || strings.HasPrefix(path, mod.Path+"/")) && len(mod.Path) > len(best.Path) {
			best = mod
		}
	}
	for _, req := range t.missing {
		if req.Mod == best {
			return Diagnostic{Severity: SeverityError, Source: SourceTidy, Message: missingMessage(req), Fixes: []Fix{addFix(req)}}, true
		}
	}
	return Diagnostic{}, false
}

func missingMessage(req *modfile.Require) string {
	return req.Mod.Path + " is not in your go.mod file"
}

func addFix(req *modfile.Require) Fix {
	title := "Add " + req.Mod.Path + " to your go.mod file"
	return Fix{Title: title, Command: &Command{
		Action: ActionAdd,
		Title:  title,
		Args:   Args{GoCmdArgs: []string{req.Mod.String()}, AddRequire: !req.Indirect},
	}}
}

func missingDiagnostic(f *modfile.File, req *modfile.Require) Diagnostic {
	var at Range
	if f.Module != nil && f.Module.Syntax != nil {
		at = lineRange(f.Module.Syntax)
	}
	return Diagnostic{Range: at, Severity: SeverityError, Source: SourceTidy, Message: missingMessage(req), Fixes: []Fix{addFix(req)}}
}

// directnessDiagnostic reports that req is marked "// indirect" wrongly, on
// the marker if it should be dropped and on the requirement otherwise.
func directnessDiagnostic(text []byte, req *modfile.Require) Diagnostic {
	at, direction := lineRange(req.Syntax), "indirect"
	if req.Indirect {
		direction = "direct"
		if c := req.Syntax.Comment(); c != nil && len(c.Suffix) > 0 {
			at = Range{Start: c.Suffix[0].Start.Byte, End: c.Suffix[0].Start.Byte + len(c.Suffix[0].Token)}
		}
	}
	d := Diagnostic{
		Range:    at,
		Severity: SeverityWarning,
		Source:   SourceTidy,
		Message:  req.Mod.Path + " should be " + direction,
	}
	if edits, ok := switchDirectness(text, req.Mod.Path); ok {
		d.Fixes = []Fix{{Title: "Change " + req.Mod.Path + " to " + direction, Edits: edits}}
	}
	return d
}

// switchDirectness returns the edits adding or removing path's "// indirect".
func switchDirectness(text []byte, path string) ([]Edit, bool) {
	return rewrite(text, func(f *modfile.File) bool {
		versions := make(map[string]string, len(f.Require))
		requires := make([]*modfile.Require, len(f.Require))
		for i, r := range f.Require {
			// SetRequire panics on a module required at two versions.
			if v, ok := versions[r.Mod.Path]; ok && v != r.Mod.Version {
				return false
			}
			versions[r.Mod.Path] = r.Mod.Version
			requires[i] = &modfile.Require{Mod: r.Mod, Syntax: r.Syntax, Indirect: r.Indirect != (r.Mod.Path == path)}
		}
		f.SetRequire(requires)
		return true
	})
}

// DropRequire returns the edits removing the requirement of path from text.
func DropRequire(text []byte, path string) ([]Edit, bool) {
	return rewrite(text, func(f *modfile.File) bool {
		if f.DropRequire(path) != nil {
			return false
		}
		f.Cleanup()
		return true
	})
}

// rewrite returns the edits change makes to text, a go.mod, ok=false if it
// cannot be parsed, changed or formatted.
func rewrite(text []byte, change func(*modfile.File) bool) ([]Edit, bool) {
	f, err := modfile.Parse(goModName, text, nil)
	if err != nil || !change(f) {
		return nil, false
	}
	out, err := f.Format()
	if err != nil {
		return nil, false
	}
	return Diff(text, out), true
}

const goModName = "go.mod"

// Diff returns the edits turning before into after.
func Diff(before, after []byte) []Edit {
	changes := diff.Lines(before, after)
	edits := make([]Edit, len(changes))
	for i, c := range changes {
		edits[i] = Edit{Range: Range{Start: c.Start, End: c.End}, New: c.New}
	}
	return edits
}

// Upgrades reports the requirements of f that have a newer version in latest,
// which maps module paths to it.
func Upgrades(f *modfile.File, latest map[string]string) []Diagnostic {
	var diags []Diagnostic
	for _, req := range f.Require {
		version, ok := latest[req.Mod.Path]
		if !ok || version == req.Mod.Version {
			continue
		}
		title := "Upgrade to " + version
		diags = append(diags, Diagnostic{
			Range:    lineRange(req.Syntax),
			Severity: SeverityInformation,
			Source:   SourceUpgrade,
			Message:  req.Mod.Path + " can be upgraded",
			Fixes: []Fix{{Title: title, Command: &Command{
				Action: ActionUpgrade,
				Title:  title,
				Args:   Args{GoCmdArgs: []string{"-d", "--", req.Mod.Path + "@" + version}},
			}}},
		})
	}
	return diags
}
