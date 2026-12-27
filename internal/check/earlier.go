package check

import (
	"bytes"
	"go/ast"
	"go/scanner"
	"go/token"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"
)

// Earlier is what the last check of a file's unit still says about one place
// of the file, which may have been edited since.
type Earlier struct {
	// Package is that check.
	Package *CheckedPackage
	// Offset is the place, in Package's content of the file.
	Offset int

	edits map[string]bodyChange
}

// CurrentRange returns where the content held now has the bytes [start, end)
// of path, as Package's content has them. ok is false if it no longer does.
func (a Earlier) CurrentRange(path string, start, end int) (from, to int, ok bool) {
	ed, edited := a.edits[path]
	switch {
	case !edited || end <= ed.from:
		return start, end, true
	case start >= ed.to:
		return start + ed.delta, end + ed.delta, true
	}
	return 0, 0, false
}

// Earlier returns what the last check of filePath's unit says about offset of
// text, the content of filePath held now. Nothing is type-checked.
//
// It does so only where a check of that content would say the same about the
// identifier at offset: each file of the unit is as it was checked but for
// the inside of one of its function bodies, the identifier ends before that
// change or lies outside that body, and no dependency changed since. What a
// body's inside says reaches no other body, and what follows an identifier in
// its own body does not say what it names.
func (e *Engine) Earlier(filePath string, text []byte, offset int) (Earlier, bool) {
	if offset < 0 || offset > len(text) {
		return Earlier{}, false
	}
	pkgPath, dir, goFiles, ok := e.snap.PackageForFile(filePath)
	if !ok {
		return Earlier{}, false
	}
	key := unitKeyFor(pkgPath, dir)
	prev := e.completeCheck(key)
	if prev == nil {
		return Earlier{}, false
	}
	src, err := e.readUnit(pkgInfo{pkgPath: pkgPath, goFiles: goFiles}, dir)
	if err != nil {
		return Earlier{}, false
	}
	now, ok := contentOf(src, filePath)
	if !ok || !bytes.Equal(now, text) {
		return Earlier{}, false
	}
	a := Earlier{Package: prev, Offset: offset}
	if a.edits, ok = prev.bodyChanges(src); !ok {
		return Earlier{}, false
	}
	if ed, edited := a.edits[filePath]; edited {
		switch {
		case wordEnd(text, offset) < ed.from:
		case offset > ed.shut:
			a.Offset = offset - ed.delta
		default:
			return Earlier{}, false
		}
	}
	return a, true
}

// completeCheck returns the last check of key's unit, nil if there is none,
// it lacked a dependency, or a dependency changed since.
func (e *Engine) completeCheck(key unitKey) *CheckedPackage {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.cache[key]
	if entry == nil || entry.pkg.partial || entry.pkg.pending || entry.pkg.depSeq != e.jobStateLocked(key).depSeq {
		return nil
	}
	entry.lastUsed = time.Now()
	return entry.pkg
}

// contentOf returns the content src holds of path.
func contentOf(src *unitSource, path string) ([]byte, bool) {
	i := slices.IndexFunc(src.files, func(f sourceFile) bool { return f.path == path })
	if i < 0 {
		return nil, false
	}
	return src.files[i].data, true
}

// span is the bytes [from, to) of a file.
type span struct{ from, to int }

// bodies returns what lies inside the braces of each function body of path, in
// order. ok is false if path is not one of cp's files or a body has no extent
// in it.
func (cp *CheckedPackage) bodies(path string) (bodies []span, ok bool) {
	for _, f := range cp.files {
		tf := cp.fset.File(f.Package)
		if tf == nil || tf.Name() != path {
			continue
		}
		from := 0
		for _, decl := range f.Decls {
			fn, isFunc := decl.(*ast.FuncDecl)
			if !isFunc || fn.Body == nil {
				continue
			}
			open, shut := fn.Body.Lbrace, fn.Body.Rbrace
			if !open.IsValid() || !shut.IsValid() || int(shut) > tf.Base()+tf.Size() {
				return nil, false
			}
			b := span{from: tf.Offset(open) + 1, to: tf.Offset(shut)}
			if b.from < from || b.to < b.from {
				return nil, false
			}
			bodies = append(bodies, b)
			from = b.to
		}
		return bodies, true
	}
	return nil, false
}

// bodyChange is a change to the inside of one function body of a file.
type bodyChange struct {
	from, to int // the bytes changed, of the content checked
	delta    int // how many bytes longer the content held now is
	shut     int // where the content held now has the body's closing brace
}

// bodyChanges returns the changes from what cp was checked against to src, by
// file. ok is false unless both have the same files, each as it was or
// changed inside one function body.
func (cp *CheckedPackage) bodyChanges(src *unitSource) (map[string]bodyChange, bool) {
	files := slices.Concat(src.files, src.clauseless)
	if len(files) != len(cp.texts) {
		return nil, false
	}
	edits := make(map[string]bodyChange)
	for _, f := range files {
		was, ok := cp.texts[f.path]
		if !ok {
			return nil, false
		}
		if bytes.Equal(was, f.data) {
			continue
		}
		ed, ok := cp.bodyChange(f.path, f.data)
		if !ok {
			return nil, false
		}
		edits[f.path] = ed
	}
	return edits, true
}

// bodyChange returns how now differs from the content of path cp was checked
// against, if by the inside of one function body alone.
func (cp *CheckedPackage) bodyChange(path string, now []byte) (bodyChange, bool) {
	// A syntax error leaves where the bodies end in doubt.
	if slices.ContainsFunc(cp.parseErrs, func(err *scanner.Error) bool { return err.Pos.Filename == path }) {
		return bodyChange{}, false
	}
	bodies, ok := cp.bodies(path)
	if !ok {
		return bodyChange{}, false
	}
	was := cp.texts[path]
	from := 0
	for from < len(was) && from < len(now) && was[from] == now[from] {
		from++
	}
	tail := 0
	for tail < len(was)-from && tail < len(now)-from && was[len(was)-1-tail] == now[len(now)-1-tail] {
		tail++
	}
	to := len(was) - tail
	for _, b := range bodies {
		if from < b.from || to > b.to {
			continue
		}
		delta := len(now) - len(was)
		if !closedByLast(now[b.from : b.to+delta+1]) {
			return bodyChange{}, false
		}
		return bodyChange{from: from, to: to, delta: delta, shut: b.to + delta}, true
	}
	return bodyChange{}, false
}

// closedByLast reports whether src, which follows the brace opening a block,
// closes that block with its last byte and no sooner, with every bracket in
// between matched.
func closedByLast(src []byte) bool {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var (
		s      scanner.Scanner
		broken bool
		open   []token.Token // what would close each bracket still open
	)
	s.Init(file, src, func(token.Position, string) { broken = true }, 0)
	for {
		pos, tok, _ := s.Scan()
		switch tok {
		case token.EOF:
			return false
		case token.LPAREN:
			open = append(open, token.RPAREN)
		case token.LBRACK:
			open = append(open, token.RBRACK)
		case token.LBRACE:
			open = append(open, token.RBRACE)
		case token.RPAREN, token.RBRACK, token.RBRACE:
			if len(open) == 0 {
				return tok == token.RBRACE && !broken && file.Offset(pos) == len(src)-1
			}
			if open[len(open)-1] != tok {
				return false
			}
			open = open[:len(open)-1]
		}
	}
}

// wordEnd returns where the identifier going on at offset of text ends,
// offset itself if none does.
func wordEnd(text []byte, offset int) int {
	for offset < len(text) {
		r, size := utf8.DecodeRune(text[offset:])
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		offset += size
	}
	return offset
}
