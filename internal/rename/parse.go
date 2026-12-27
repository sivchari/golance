package rename

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"sync"
)

// parseMemo parses each file of a rename once, into one FileSet. It is safe
// for concurrent use.
type parseMemo struct {
	fset  *token.FileSet
	mu    sync.Mutex
	files map[*sourceFile]func() parsedFile
}

// parsedFile is one file's syntax, partial if err is set.
type parsedFile struct {
	file *ast.File
	err  error
}

func newParseMemo() *parseMemo {
	return &parseMemo{fset: token.NewFileSet(), files: make(map[*sourceFile]func() parsedFile)}
}

// parse returns the syntax of f, which callers must not modify.
func (m *parseMemo) parse(f *sourceFile) parsedFile {
	m.mu.Lock()
	parse := m.files[f]
	if parse == nil {
		parse = sync.OnceValue(func() parsedFile {
			file, err := parser.ParseFile(m.fset, f.path, f.data, parser.ParseComments|parser.SkipObjectResolution)
			return parsedFile{file: file, err: err}
		})
		m.files[f] = parse
	}
	m.mu.Unlock()
	return parse()
}

// prune returns file with the body of every function mentioning none of names
// replaced by one that type-checks by itself. data is file's content.
func prune(fset *token.FileSet, file *ast.File, data []byte, names []string) *ast.File {
	out := *file
	out.Decls = slices.Clone(file.Decls)
	for i, decl := range out.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start := fset.PositionFor(fn.Body.Pos(), false).Offset
		end := fset.PositionFor(fn.Body.End(), false).Offset
		if start < 0 || end > len(data) || start > end || mentionsAny(data[start:end], names) {
			continue
		}
		pruned := *fn
		// A loop without a condition ends the function, whatever it returns.
		loop := &ast.ForStmt{For: fn.Body.Lbrace, Body: &ast.BlockStmt{Lbrace: fn.Body.Lbrace, Rbrace: fn.Body.Rbrace}}
		pruned.Body = &ast.BlockStmt{Lbrace: fn.Body.Lbrace, List: []ast.Stmt{loop}, Rbrace: fn.Body.Rbrace}
		out.Decls[i] = &pruned
	}
	return &out
}

func mentionsAny(data []byte, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return name != "" && bytes.Contains(data, []byte(name)) })
}
