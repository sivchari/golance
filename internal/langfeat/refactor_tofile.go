package langfeat

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// extractToNewFile offers to move the selected top-level declarations into a
// new file of the package.
func (c *actionContext) extractToNewFile() {
	from, to, name, ok := c.selectedDecls()
	if !ok {
		return
	}
	c.add(KindExtractToNewFile, "Extract declarations to new file", func(context.Context) ([]FileChange, error) {
		return c.applyExtractToNewFile(from, to, name)
	})
}

// selectedDecls returns the extent of the declarations the selection covers
// and the name of the first. A selection within a declaration's keyword or
// function name stands for the whole declaration.
func (c *actionContext) selectedDecls() (from, to token.Pos, name string, ok bool) {
	if c.start < c.file.Name.End() || !c.movable() {
		return 0, 0, "", false
	}
	decls, ok := c.coveredDecls()
	if !ok {
		return 0, 0, "", false
	}
	for _, d := range decls {
		n, fine := c.declName(d)
		if !fine {
			return 0, 0, "", false
		}
		if name == "" {
			name = n
		}
	}
	if name == "" {
		return 0, 0, "", false
	}
	from, to = decls[0].Pos(), decls[len(decls)-1].End()
	if doc := declDoc(decls[0]); doc != nil {
		from = doc.Pos()
	}
	// Keep a trailing comment with its declaration.
	for _, cg := range c.file.Comments {
		if cg.Pos() >= to && c.tf.Line(cg.Pos()) == c.tf.Line(to) {
			to = cg.End()
		}
	}
	return from, to, name, true
}

// coveredDecls returns the declarations the selection stands for; ok is false
// if it covers one only in part.
func (c *actionContext) coveredDecls() (decls []ast.Decl, ok bool) {
	for _, d := range c.file.Decls {
		head := d.Pos()
		switch d := d.(type) {
		case *ast.FuncDecl:
			head = d.Name.End()
		case *ast.GenDecl:
			head = d.Pos() + token.Pos(len(d.Tok.String()))
		}
		switch {
		case c.start <= d.Pos() && c.end >= d.End() || c.start >= d.Pos() && c.end <= head:
			decls = append(decls, d)
		case c.start < d.End() && c.end > d.Pos():
			return nil, false
		}
	}
	return decls, true
}

func declDoc(d ast.Decl) *ast.CommentGroup {
	switch d := d.(type) {
	case *ast.FuncDecl:
		return d.Doc
	case *ast.GenDecl:
		return d.Doc
	}
	return nil
}

// declName returns the first name d declares; ok is false if d cannot move to
// another file without changing what the program does.
func (c *actionContext) declName(d ast.Decl) (string, bool) {
	switch d := d.(type) {
	case *ast.FuncDecl:
		// init functions run in the order their files are presented.
		return d.Name.Name, d.Recv != nil || d.Name.Name != "init"
	case *ast.GenDecl:
		if d.Tok == token.IMPORT || len(d.Specs) == 0 {
			return "", false
		}
		if d.Doc != nil && slices.ContainsFunc(d.Doc.List, func(x *ast.Comment) bool { return strings.HasPrefix(x.Text, "//go:") }) {
			return "", false
		}
		for _, spec := range d.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if ok && d.Tok == token.VAR && slices.ContainsFunc(vs.Values, func(e ast.Expr) bool { return !c.sideEffectFree(e) }) {
				return "", false
			}
		}
		switch spec := d.Specs[0].(type) {
		case *ast.TypeSpec:
			return spec.Name.Name, true
		case *ast.ValueSpec:
			return spec.Names[0].Name, true
		}
	}
	return "", false
}

// movable reports whether declarations may leave this file: its name must
// not imply a build constraint a new file would lack, and it must not be a
// cgo file or dot-import anything.
func (c *actionContext) movable() bool {
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(c.q.File), ".go"), "_test")
	parts := strings.Split(base, "_")
	if len(parts) > 1 && isPlatform(parts[len(parts)-1]) {
		return false
	}
	return !slices.ContainsFunc(c.file.Imports, func(s *ast.ImportSpec) bool {
		return s.Path.Value == `"C"` || s.Name != nil && s.Name.Name == "."
	})
}

func isPlatform(s string) bool {
	return slices.Contains(strings.Fields("aix android darwin dragonfly freebsd illumos ios js linux netbsd openbsd plan9 solaris wasip1 windows unix "+
		"386 amd64 arm arm64 loong64 mips mips64 mips64le mipsle ppc64 ppc64le riscv64 s390x wasm"), s)
}

// newFilePath picks a file name, not yet taken, after the first moved
// declaration.
func (c *actionContext) newFilePath(symbol string) (string, error) {
	base := strings.ReplaceAll(strings.ToLower(symbol), "_", "")
	suffix := ".go"
	if strings.HasSuffix(c.q.File, "_test.go") {
		suffix = "_test.go"
	}
	dir := filepath.Dir(c.q.File)
	for i := range 6 {
		name := base + suffix
		if i > 0 {
			name = fmt.Sprintf("%s.%d%s", base, i, suffix)
		}
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			if _, open := c.cp.FileText(path); !open {
				return path, nil
			}
		}
	}
	return "", unsafef("no free file name for %s", symbol)
}

func (c *actionContext) applyExtractToNewFile(from, to token.Pos, name string) ([]FileChange, error) {
	path, err := c.newFilePath(name)
	if err != nil {
		return nil, err
	}
	adds, edits := c.movedImports(from, to)
	content, err := c.newFileContent(adds, c.slice(from, to))
	if err != nil {
		return nil, err
	}
	old, err := rewriteSource(c.q.File, c.text, append(edits, c.removalEdit(from, to)))
	if err != nil {
		return nil, err
	}
	return []FileChange{
		{File: path, Create: true, Edits: []Edit{{NewText: content}}},
		{File: c.q.File, Edits: old},
	}, nil
}

// movedImports returns the imports the declarations in [from, to) need, and
// the edits removing those only they need.
func (c *actionContext) movedImports(from, to token.Pos) (adds []string, removals []Edit) {
	usedIn, usedOut := map[*types.PkgName]bool{}, map[*types.PkgName]bool{}
	for id, obj := range c.info.Uses {
		pn, ok := obj.(*types.PkgName)
		if !ok || id.Pos() < c.file.FileStart || id.Pos() >= c.file.FileEnd {
			continue
		}
		if from <= id.Pos() && id.Pos() < to {
			usedIn[pn] = true
		} else {
			usedOut[pn] = true
		}
	}
	for _, spec := range c.file.Imports {
		pn := c.info.PkgNameOf(spec)
		if pn == nil || !usedIn[pn] {
			continue
		}
		adds = append(adds, c.src(spec))
		if !usedOut[pn] {
			removals = append(removals, c.removeImport(spec))
		}
	}
	return adds, removals
}

// newFileContent builds the new file, carrying over the comments heading this
// one, such as its copyright and build constraint.
func (c *actionContext) newFileContent(imports []string, decls string) (string, error) {
	var b strings.Builder
	for _, cg := range c.file.Comments {
		if cg.End() >= c.file.Package || cg == c.file.Doc {
			break
		}
		b.WriteString(c.src(cg) + "\n\n")
	}
	b.WriteString("package " + c.file.Name.Name + "\n\n")
	if len(imports) > 0 {
		b.WriteString("import (\n\t" + strings.Join(imports, "\n\t") + "\n)\n\n")
	}
	b.WriteString(decls + "\n")
	content, err := format.Source([]byte(b.String()))
	if err != nil {
		return "", unsafef("the new file would not parse")
	}
	return string(content), nil
}

// removalEdit deletes [from, to) along with the blank lines separating it
// from what follows.
func (c *actionContext) removalEdit(from, to token.Pos) Edit {
	start, end := c.off(from), c.off(to)
	for end < len(c.text) && isSpace(c.text[end]) {
		end++
	}
	if end < len(c.text) {
		return Edit{Range: Range{StartOffset: start, EndOffset: end}}
	}
	for start > 0 && isSpace(c.text[start-1]) {
		start--
	}
	return Edit{Range: Range{StartOffset: start, EndOffset: end}, NewText: "\n"}
}

// removeImport returns the edit deleting spec, along with its declaration if
// it was the only one.
func (c *actionContext) removeImport(spec *ast.ImportSpec) Edit {
	return removeImportEdit(c.file, c.tf, c.text, spec)
}

func removeImportEdit(file *ast.File, tf *token.File, text []byte, spec *ast.ImportSpec) Edit {
	decl, _ := importSpecAt(file, spec.Pos())
	start, end := importRemovalRange(tf, text, decl, spec)
	return Edit{Range: Range{StartOffset: start, EndOffset: end}}
}
