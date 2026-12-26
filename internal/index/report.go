package index

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"path/filepath"
	"slices"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// Report is what the check of one package found wrong.
type Report struct {
	PkgPath     string       `json:"pkg"`
	Diagnostics []check.Diag `json:"diagnostics,omitempty"`
	// Unresolved reports an import that did not resolve, so that neither this
	// package's type errors nor its importers' can be trusted.
	Unresolved bool `json:"unresolved,omitempty"`
	// Cgo reports an import of "C", which is checked without preprocessing.
	Cgo bool `json:"cgo,omitempty"`
	// Fresh reports a check made against the dependencies as they are now,
	// for which the order of the index's build says nothing.
	Fresh bool `json:"-"`
}

// NewReport returns the report of cp, a check of pkgPath made now, which found
// diags.
func NewReport(pkgPath string, cp *check.CheckedPackage, diags []check.Diag) Report {
	return Report{
		PkgPath:     pkgPath,
		Diagnostics: diags,
		Unresolved:  cp.Partial() || cp.UnresolvedImport(),
		Cgo:         slices.ContainsFunc(cp.Files(), importsC),
		Fresh:       true,
	}
}

// Reports returns what db records as wrong with the workspace's packages. root
// and relative are those the database was written with.
func Reports(db *store.DB, root string, relative bool) ([]Report, error) {
	encoded, err := db.Reports()
	if err != nil {
		return nil, err
	}
	out := make([]Report, len(encoded))
	for i, b := range encoded {
		if out[i], err = DecodeReport(b, root, relative); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// DecodeReport returns the report encoded holds, as recorded in a database
// written with root and relative (see [Reports]).
func DecodeReport(encoded []byte, root string, relative bool) (Report, error) {
	var r Report
	if err := json.Unmarshal(encoded, &r); err != nil {
		return Report{}, fmt.Errorf("index: decode report: %w", err)
	}
	// One recorded before these were left out still has them, and no upgrade
	// rebuilds it.
	r.Diagnostics = slices.DeleteFunc(r.Diagnostics, func(d check.Diag) bool {
		return d.Source == check.SourceCompiler && typecheck.OfUntyped(d.Message)
	})
	if relative {
		mapFiles(r.Diagnostics, func(path string) string {
			if filepath.IsAbs(path) {
				return path
			}
			return filepath.Join(root, path)
		})
	}
	return r, nil
}

// encodeReport returns r as a unit records it, or nil if it has nothing to say.
func encodeReport(r *Report) ([]byte, error) {
	if len(r.Diagnostics) == 0 && !r.Unresolved {
		return nil, nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("index: encode report of %s: %w", r.PkgPath, err)
	}
	return b, nil
}

// renameReport returns report, recorded in a blob another path built, as
// pkgPath's.
func renameReport(report []byte, pkgPath string) ([]byte, error) {
	if report == nil {
		return nil, nil
	}
	var r Report
	if err := json.Unmarshal(report, &r); err != nil {
		return nil, fmt.Errorf("index: decode report of %s: %w", pkgPath, err)
	}
	r.PkgPath = pkgPath
	return encodeReport(&r)
}

// newReport converts what a check of pkgPath left, as the engine converts it
// for an open file, with the files relative to root when the database stores
// them so.
func newReport(pkgPath string, src *check.Source, root string, relative bool) Report {
	src.ParseErrs.Sort()
	diags := check.Diagnostics(check.SourcePackage(src), textReader(src.Texts))
	if relative {
		mapFiles(diags, func(path string) string { return relPath(root, path) })
	}
	return Report{
		PkgPath:     pkgPath,
		Diagnostics: diags,
		Cgo:         slices.ContainsFunc(src.Files, importsC),
	}
}

// mapFiles replaces every file path diags hold.
func mapFiles(diags []check.Diag, to func(string) string) {
	for i := range diags {
		diags[i].File = to(diags[i].File)
		for j := range diags[i].Related {
			diags[i].Related[j].File = to(diags[i].Related[j].File)
		}
	}
}

func importsC(f *ast.File) bool {
	return slices.ContainsFunc(f.Imports, func(spec *ast.ImportSpec) bool {
		return spec.Path.Value == `"C"`
	})
}

// textReader reads the content a check was made from.
type textReader map[string][]byte

// ReadFile implements overlay.FileReader.
func (r textReader) ReadFile(path string) ([]byte, error) {
	if text, ok := r[path]; ok {
		return text, nil
	}
	return readFileDisk(path)
}
