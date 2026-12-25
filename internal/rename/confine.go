package rename

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

// confined reports whether renaming a member from a.old to a.next can concern
// only the packages declaring it: both names are unexported, so no other
// package can refer to it, and nothing lets one rely on it unnamed. That takes
// an interface requiring a method of either name, or a second struct type with
// the same field names, which is convertible to the first only while they
// stay the same.
func (a *Analysis) confined(packages []string) bool {
	if token.IsExported(a.old) || token.IsExported(a.next) {
		return false
	}
	for _, path := range packages {
		p := a.ws.packages[path]
		if p == nil {
			return false
		}
		structs := make(map[string]bool)
		for _, f := range p.files {
			parsed := a.ws.parses.parse(f)
			if parsed.err != nil || reliedOn(parsed.file, a.old, a.next, structs) {
				return false
			}
		}
	}
	return true
}

// reliedOn reports whether file has an interface requiring a method named old
// or next, or a struct type whose field names include old and are those of one
// in structs, to which it adds the rest.
func reliedOn(file *ast.File, old, next string, structs map[string]bool) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.InterfaceType:
			for _, m := range t.Methods.List {
				for _, name := range m.Names {
					found = found || name.Name == old || name.Name == next
				}
			}
		case *ast.StructType:
			names := fieldNames(t)
			if !slices.Contains(names, old) {
				break
			}
			key := strings.Join(names, " ")
			found = found || structs[key]
			structs[key] = true
		}
		return !found
	})
	return found
}

// fieldNames returns the names of t's fields, in order.
func fieldNames(t *ast.StructType) []string {
	var out []string
	for _, field := range t.Fields.List {
		for _, name := range field.Names {
			out = append(out, name.Name)
		}
		if len(field.Names) == 0 {
			out = append(out, embeddedName(field.Type))
		}
	}
	return out
}

// embeddedName returns the name of the field embedding a type written as e.
func embeddedName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return embeddedName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.IndexExpr:
		return embeddedName(t.X)
	case *ast.IndexListExpr:
		return embeddedName(t.X)
	}
	return ""
}
