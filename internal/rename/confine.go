package rename

import (
	"go/ast"
	"go/token"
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
		p := a.ws.pkg(path)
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
	if requires(file, old, next) {
		return true
	}
	for _, names := range structsNaming(file, old) {
		key := strings.Join(names, " ")
		if structs[key] {
			return true
		}
		structs[key] = true
	}
	return false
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
	switch t := unwrapped(e).(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	}
	return ""
}

// unwrapped returns what names the type written as e: e without pointers,
// parentheses and type arguments.
func unwrapped(e ast.Expr) ast.Expr {
	for {
		switch t := e.(type) {
		case *ast.StarExpr:
			e = t.X
		case *ast.ParenExpr:
			e = t.X
		case *ast.IndexExpr:
			e = t.X
		case *ast.IndexListExpr:
			e = t.X
		default:
			return e
		}
	}
}
