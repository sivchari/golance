package index

import (
	"bytes"
	"crypto/sha256"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"hash"
	"hash/fnv"
	"io"
	"path/filepath"
	"slices"

	"github.com/sivchari/golance/internal/graph"
)

// DeclarationFingerprint hashes what src declares: its package clause and its
// declarations, without comments or function bodies. Two versions of a file
// with equal fingerprints look the same to the packages importing it. parsed
// is false if src has syntax errors, leaving sum to cover only what could be
// parsed.
func DeclarationFingerprint(src []byte) (sum [sha256.Size]byte, parsed bool) {
	sum, _, _, err := fingerprintFile(src)
	return sum, err == nil
}

// fingerprintFile is DeclarationFingerprint, also returning the syntax tree it
// read, nil if there is none, with its positions.
func fingerprintFile(src []byte) (sum [sha256.Size]byte, f *ast.File, tf *token.File, err error) {
	fset := token.NewFileSet()
	f, err = parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	h := sha256.New()
	if f != nil {
		tf = fset.File(f.FileStart)
		writeTokens(h, []byte("package "+f.Name.Name))
		for _, decl := range f.Decls {
			end := decl.End()
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				end = fn.Body.Lbrace
			}
			from, to := tf.Offset(decl.Pos()), tf.Offset(end)
			if from < 0 || to > len(src) || from > to {
				continue
			}
			writeTokens(h, src[from:to])
		}
	}
	h.Sum(sum[:0])
	return sum, f, tf, err
}

// writeTokens writes src's tokens to h, leaving out comments and layout.
func writeTokens(h hash.Hash, src []byte) {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", fset.Base(), len(src)), src, nil, 0)
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON {
			lit = ""
		}
		_, _ = io.WriteString(h, tok.String())
		_, _ = io.WriteString(h, lit)
		_, _ = h.Write([]byte{0})
	}
	_, _ = h.Write([]byte{1})
}

// declarationHash returns the [store.UnitPointer].DeclHash of pkg, whose
// in-package test files are testFiles, as reader has them: 0 if it cannot be
// told, for a file that cannot be read or has syntax errors.
//
// It covers the files export data is written from (see checkAndStoreOutcome),
// their build constraints and, a preamble being a comment, the whole of those
// that import "C". An edit of a function literal in a package variable's
// initializer changes it, being part of the declaration; no function body
// decides the type of anything declared outside it.
func declarationHash(pkg *graph.Package, testFiles []string, reader FileReader) uint64 {
	files := includedGoFiles(pkg, reader)
	if len(files) == 0 {
		files = testFiles
	}
	h := fnv.New64a()
	for _, path := range slices.Sorted(slices.Values(files)) {
		if !writeFileDeclarations(h, path, reader) {
			return 0
		}
	}
	return h.Sum64()
}

// writeFileDeclarations writes to h what declarationHash covers of the file at
// path, reporting false if that cannot be told.
func writeFileDeclarations(h hash.Hash, path string, reader FileReader) bool {
	src, err := reader(path)
	if err != nil {
		return false
	}
	sum, f, tf, err := fingerprintFile(src)
	if err != nil {
		return false
	}
	if importsC(f) {
		sum = sha256.Sum256(src)
	}
	_, _ = io.WriteString(h, filepath.Base(path))
	_, _ = h.Write([]byte{0})
	for line := range bytes.Lines(src[:tf.Offset(f.Package)]) {
		if text := string(bytes.TrimSpace(line)); constraint.IsGoBuild(text) || constraint.IsPlusBuild(text) {
			_, _ = io.WriteString(h, text)
			_, _ = h.Write([]byte{0})
		}
	}
	_, _ = h.Write(sum[:])
	return true
}
