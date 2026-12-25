package modfeat

import (
	"errors"
	"fmt"

	"golang.org/x/mod/modfile"
)

// ParseMod parses a go.mod. The file is nil if it has syntax errors, which the
// diagnostics then report.
func ParseMod(path string, text []byte) (*modfile.File, []Diagnostic) {
	f, err := modfile.Parse(path, text, nil)
	if err != nil {
		return nil, syntaxDiagnostics(text, err)
	}
	return f, nil
}

// ParseWork is ParseMod for a go.work.
func ParseWork(path string, text []byte) (*modfile.WorkFile, []Diagnostic) {
	f, err := modfile.ParseWork(path, text, nil)
	if err != nil {
		return nil, syntaxDiagnostics(text, err)
	}
	return f, nil
}

func syntaxDiagnostics(text []byte, err error) []Diagnostic {
	var list modfile.ErrorList
	if !errors.As(err, &list) {
		return []Diagnostic{{Severity: SeverityError, Source: SourceSyntax, Message: err.Error()}}
	}
	diags := make([]Diagnostic, 0, len(list))
	for _, e := range list {
		at := min(max(e.Pos.Byte, 0), len(text))
		diags = append(diags, Diagnostic{
			Range:    Range{Start: at, End: at},
			Severity: SeverityError,
			Source:   SourceSyntax,
			Message:  e.Err.Error(),
		})
	}
	return diags
}

// FormatMod returns text, a go.mod, formatted.
func FormatMod(path string, text []byte) ([]byte, error) {
	f, err := modfile.Parse(path, text, nil)
	if err != nil {
		return nil, fmt.Errorf("modfeat: format: %w", err)
	}
	out, err := f.Format()
	if err != nil {
		return nil, fmt.Errorf("modfeat: format %s: %w", path, err)
	}
	return out, nil
}

// FormatWork returns text, a go.work, formatted.
func FormatWork(path string, text []byte) ([]byte, error) {
	f, err := modfile.ParseWork(path, text, nil)
	if err != nil {
		return nil, fmt.Errorf("modfeat: format: %w", err)
	}
	return modfile.Format(f.Syntax), nil
}
