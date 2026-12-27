package check

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"math"
	"slices"
	"strings"
)

// maxTokenBase is the highest token base handed out before the allocator
// starts over (see reserveBases). Half of the int range leaves AddFile's own
// overflow check unreachable, and is only ever met on a 32-bit platform.
const maxTokenBase = math.MaxInt / 2

// sourceFile is one file of a unit as a single recheck read it: the content
// its hash and its AST both come from.
type sourceFile struct {
	path string
	data []byte
	sum  [sha256.Size]byte
}

// unitSource is what a check of a unit reads: the content of every file, the
// Go version it is checked with, and the hash that identifies the two.
type unitSource struct {
	files []sourceFile
	// clauseless are the files of the directory whose package clause does not
	// parse: in no package, but the unit's to report the syntax errors of.
	clauseless []sourceFile
	goVersion  string
	hash       string
}

// SourceFiles returns the files of the package pkgPath that are built outside
// tests, as the editor has them: a check of the package reads the same ones,
// including those not saved yet.
func (e *Engine) SourceFiles(pkgPath string) ([]string, error) {
	dir, goFiles, ok := e.snap.PackageDir(pkgPath)
	if !ok {
		return nil, fmt.Errorf("check: %s is not a known package", pkgPath)
	}
	files, _, err := e.resolveFiles(pkgInfo{pkgPath: pkgPath, goFiles: goFiles}, dir, e.newUnitReader())
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(files, func(path string) bool { return strings.HasSuffix(path, "_test.go") }), nil
}

// readUnit reads pi's files in dir (see resolveFiles) and hashes their
// content together with their paths, so both edits and additions/removals
// change the hash, as does the module declaring another Go version.
func (e *Engine) readUnit(pi pkgInfo, dir string) (*unitSource, error) {
	r := e.newUnitReader()
	paths, clauseless, err := e.resolveFiles(pi, dir, r)
	if err != nil {
		return nil, err
	}
	src := &unitSource{goVersion: e.goVersion(dir)}
	h := sha256.New()
	h.Write([]byte(src.goVersion))
	h.Write([]byte{0})
	read := func(paths []string) ([]sourceFile, error) {
		files := make([]sourceFile, 0, len(paths))
		for _, path := range paths {
			data, err := r.read(path)
			if err != nil {
				return nil, fmt.Errorf("check: read %s: %w", path, err)
			}
			sum := e.contentSum(path, data)
			files = append(files, sourceFile{path: path, data: data, sum: sum})
			h.Write([]byte(path))
			h.Write([]byte{0})
			h.Write(sum[:])
		}
		return files, nil
	}
	if src.files, err = read(paths); err != nil {
		return nil, err
	}
	if src.clauseless, err = read(clauseless); err != nil {
		return nil, err
	}
	src.hash = hex.EncodeToString(h.Sum(nil))
	return src, nil
}

// fileMeta memoizes what is derived from one content of a file, so that an
// unchanged file is neither hashed nor scanned for its package clause again.
type fileMeta struct {
	data []byte

	sum    [sha256.Size]byte
	hasSum bool

	pkgName string
	nameOK  bool
	hasName bool
}

// metaFor returns the memo for path if it was derived from data, or an empty
// one otherwise. Callers must hold e.fcMu.
func (e *Engine) metaFor(path string, data []byte) fileMeta {
	if m, ok := e.meta[path]; ok && bytes.Equal(m.data, data) {
		return m
	}
	return fileMeta{data: data}
}

// storeMeta records m for path, dropping an arbitrary other entry at
// capacity. Callers must hold e.fcMu.
func (e *Engine) storeMeta(path string, m *fileMeta) {
	if _, ok := e.meta[path]; !ok && len(e.meta) >= maxFileCache {
		for other := range e.meta {
			delete(e.meta, other)
			break
		}
	}
	e.meta[path] = *m
}

// contentSum returns the SHA-256 of data, path's current content.
func (e *Engine) contentSum(path string, data []byte) [sha256.Size]byte {
	e.fcMu.Lock()
	defer e.fcMu.Unlock()
	m := e.metaFor(path, data)
	if !m.hasSum {
		m.sum, m.hasSum = sha256.Sum256(data), true
		e.storeMeta(path, &m)
	}
	return m.sum
}

// packageClauseName reads path's package clause without parsing the rest of
// the file. ok is false if the file cannot be read or has no parseable
// package clause.
func (e *Engine) packageClauseName(path string) (string, bool) {
	data, err := e.ReadFile(path)
	if err != nil {
		return "", false
	}
	return e.clauseNameOf(path, data)
}

// clauseNameOf returns the name in the package clause of data, path's content.
func (e *Engine) clauseNameOf(path string, data []byte) (string, bool) {
	e.fcMu.Lock()
	defer e.fcMu.Unlock()
	m := e.metaFor(path, data)
	if !m.hasName {
		f, err := parser.ParseFile(token.NewFileSet(), path, data, parser.PackageClauseOnly)
		m.hasName = true
		if m.nameOK = err == nil && f != nil; m.nameOK {
			m.pkgName = f.Name.Name
		}
		e.storeMeta(path, &m)
	}
	return m.pkgName, m.nameOK
}

// parsedFile is one parsed version of a file. It is immutable: go/types only
// reads an AST, so any number of checks may share it.
type parsedFile struct {
	src   []byte
	file  *ast.File
	tok   *token.File
	errs  scanner.ErrorList
	epoch uint64
}

// parseUnit returns the ASTs of sources and a FileSet resolving them,
// parsing only the files whose content differs from key's previous parse,
// with every parse error sorted by position.
//
// Each returned FileSet holds exactly the files of this one result, so a
// CheckedPackage stays valid however often its unit is parsed afterward, and
// a superseded version's position data is released along with it. Files
// parsed at different times therefore do not have positions in file order,
// which go/types only observes in which member of a declaration cycle
// spanning files it reports the cycle at.
func (e *Engine) parseUnit(key unitKey, sources []sourceFile, keep bool) (*token.FileSet, []*ast.File, map[string][]byte, scanner.ErrorList) {
	e.mu.Lock()
	prev, epoch := e.parsed[key], e.baseEpoch
	e.mu.Unlock()

	var next map[string]*parsedFile
	var base int
	for {
		next = make(map[string]*parsedFile, len(sources))
		need := 0
		for _, f := range sources {
			if p, ok := prev[f.path]; ok && p.epoch == epoch && bytes.Equal(p.src, f.data) {
				next[f.path] = p
				continue
			}
			need += len(f.data) + 2
		}
		var got uint64
		if base, got = e.reserveBases(need); got == epoch {
			break
		}
		epoch = got
	}

	var errs scanner.ErrorList
	files := make([]*ast.File, 0, len(sources))
	toks := make([]*token.File, 0, len(sources))
	texts := make(map[string][]byte, len(sources))
	for _, f := range sources {
		p, ok := next[f.path]
		if !ok {
			p = parseAt(base, f.path, f.data)
			p.epoch = epoch
			base += len(f.data) + 2
			next[f.path] = p
		}
		texts[f.path] = f.data
		errs = append(errs, p.errs...)
		if p.file != nil {
			files = append(files, p.file)
			toks = append(toks, p.tok)
		}
	}
	errs.Sort()

	if keep {
		e.mu.Lock()
		e.parsed[key] = next
		e.mu.Unlock()
	}

	fset := token.NewFileSet()
	fset.AddExistingFiles(toks...)
	return fset, files, texts, errs
}

// reserveBases reserves n token positions no other parsed file of this
// Engine uses, returning the first of them and the allocator's epoch:
// positions of different epochs may collide, so their files must never share
// a FileSet.
func (e *Engine) reserveBases(n int) (base int, epoch uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.nextBase > maxTokenBase-n {
		e.nextBase = 1
		e.baseEpoch++
	}
	base = e.nextBase
	e.nextBase += n
	return base, e.baseEpoch
}

// parseMode is how the files of a unit are parsed: with parser.AllErrors, so
// that a syntax error still yields a partial AST.
const parseMode = parser.ParseComments | parser.AllErrors | parser.SkipObjectResolution

// parseAt parses data as path at token base base+1. The errors are those of
// data as it is; a file with an unfinished selector is otherwise read
// repaired (see ParseRepaired).
func parseAt(base int, path string, data []byte) *parsedFile {
	fset := token.NewFileSet()
	// An empty placeholder moves fset's next base to the reserved one.
	fset.AddFile("", base, 0)
	f, err := ParseRepaired(fset, path, data, parseMode)
	p := &parsedFile{src: data, file: f, tok: fset.File(token.Pos(base + 1))}
	if err != nil {
		if list, ok := errors.AsType[scanner.ErrorList](err); ok {
			p.errs = list
		} else {
			p.errs.Add(token.Position{Filename: path}, err.Error())
		}
	}
	return p
}
