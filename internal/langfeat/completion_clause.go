package langfeat

import (
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// mainPackage is the name of a command's package.
const mainPackage = "main"

// PackageClauseCompletion returns the package clauses offered at offset of
// src, the content of the Go file filename, or nil if it has a clause or none
// can be written at offset.
//
// The names come from the other files of the directory, read with read, and
// from the name of the directory.
func PackageClauseCompletion(filename string, src []byte, offset int, read func(string) ([]byte, error)) *CompletionList {
	if !strings.HasSuffix(filename, ".go") || clauseName(src) != "" {
		return nil
	}
	start, end, ok := clauseSpan(src, offset)
	if !ok {
		return nil
	}
	list := &CompletionList{Insert: Range{StartOffset: start, EndOffset: offset}, Replace: Range{StartOffset: start, EndOffset: end}}
	for i, name := range clauseNames(filename, read) {
		list.Items = append(list.Items, CompletionItem{Label: "package " + name, Kind: KindPackage, SortText: fmt.Sprintf("%05d", i)})
	}
	return list
}

// clauseName returns the name in src's package clause, empty if it has none.
func clauseName(src []byte) string {
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.PackageClauseOnly)
	if err != nil {
		return ""
	}
	return file.Name.Name
}

// clauseSpan returns what a package clause completed at offset replaces: the
// part of it written so far. A clause goes above everything but comments.
func clauseSpan(src []byte, offset int) (start, end int, ok bool) {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	for {
		pos, tok, lit := s.Scan()
		at := file.Offset(pos)
		switch {
		case tok == token.COMMENT:
			if at <= offset && offset <= at+len(lit) {
				return 0, 0, false
			}
		case tok == token.EOF || offset < at:
			return offset, offset, true
		case tok == token.IDENT && offset <= at+len(lit):
			return at, at + len(lit), strings.HasPrefix(token.PACKAGE.String(), lit)
		case tok == token.PACKAGE:
			return at, offset, strings.TrimRight(string(src[at:offset]), " ") == token.PACKAGE.String()
		default:
			return offset, offset, offset == at
		}
	}
}

// clauseNames returns the names offered to filename, the likeliest first:
// those the other files of its directory declare, the one the directory's name
// suggests, their external test packages, and main.
func clauseNames(filename string, read func(string) ([]byte, error)) []string {
	dir := filepath.Dir(filename)
	// A directory not yet on disk has no other files.
	entries, _ := os.ReadDir(dir)
	declared := map[string]bool{}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if path == filename || !strings.HasSuffix(path, ".go") {
			continue
		}
		if src, err := read(path); err == nil {
			declared[clauseName(src)] = true
		}
	}
	// main beside other names is a generator the build leaves out, so it
	// leads only where it is alone.
	command := declared[mainPackage]
	delete(declared, mainPackage)
	delete(declared, "")
	names := slices.Sorted(maps.Keys(declared))
	if command && len(names) == 0 {
		names = []string{mainPackage}
	}
	// Files of a directory disagree while one of them is being typed, and the
	// directory's name is then the likelier.
	own := directoryPackageName(dir)
	if i := slices.Index(names, own); i > 0 {
		names = slices.Insert(slices.Delete(names, i, i+1), 0, own)
	}

	add := func(name string) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if token.IsIdentifier(own) {
		add(own)
	}
	for _, name := range slices.Clone(names) {
		if name != mainPackage && !strings.HasSuffix(name, "_test") {
			add(name + "_test")
		}
	}
	add(mainPackage)
	return names
}

// directoryPackageName returns the package name the name of dir suggests: its
// ASCII letters in lower case, and the digits after the first of them.
func directoryPackageName(dir string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(filepath.Base(dir)) {
		if 'a' <= r && r <= 'z' || b.Len() > 0 && '0' <= r && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
