package langfeat

import (
	"bytes"
	"go/parser"
	"go/token"
	"slices"
	"strings"

	"golang.org/x/tools/imports"

	"github.com/sivchari/golance/internal/check"
)

// ImportsNeedOrganizing reports whether organizing imports could change the
// import declarations of file, whose content cp was checked against. It is
// far cheaper than organizing them, which parses and prints the whole file:
// an import can only be missing or unused if the type checker says so, and
// otherwise only the declarations themselves can be out of order.
func ImportsNeedOrganizing(cp *check.CheckedPackage, file, local string) bool {
	text, ok := cp.FileText(file)
	if !ok {
		return true
	}
	broken := slices.ContainsFunc(check.Diagnostics(cp, checkedContent{cp}), func(d check.Diag) bool {
		return d.File == file && (strings.Contains(d.Message, "and not used") || strings.Contains(d.Message, "undefined: "))
	})
	if broken {
		return true
	}

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, text, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return true
	}
	if len(parsed.Imports) == 0 {
		return false
	}
	end := fset.Position(parsed.Decls[len(parsed.Decls)-1].End()).Offset
	header := append(slices.Clip(text[:end]), '\n')
	formatted, err := goimports(file, header, local, &imports.Options{FormatOnly: true, Comments: true, TabIndent: true, TabWidth: 8})
	return err != nil || !bytes.Equal(header, formatted)
}
