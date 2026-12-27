package symbols

import (
	"cmp"
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"go.lsp.dev/protocol"
)

// Symbol is a declaration a search found.
type Symbol struct {
	// Name is the declaration's name, "Type.method" for a method or field,
	// qualified by its package as far as the query reached.
	Name      string
	Container string // the import path
	Kind      protocol.SymbolKind
	File      string
	Line      uint32 // 0-based
	Start     uint32 // UTF-16 code units
	End       uint32
}

// How much the score of a symbol of a dependency, and of an unexported one,
// is worth.
const (
	dependencyFactor = 0.5
	unexportedFactor = 0.5
	depthPenalty     = 0.01
)

// found is a match on its way to being a Symbol.
type found struct {
	score     float64
	qualifier string
	name      string
	entry     *entry
	decl      decl
}

// compare orders better matches first: by score, then the shorter name, then
// the name and the place.
func compare(a, b *found) int {
	x, y := a.name, b.name
	// Joined only where it decides, as most matches share a qualifier.
	if a.qualifier != b.qualifier {
		x, y = a.qualifier+x, b.qualifier+y
	}
	return cmp.Or(
		cmp.Compare(b.score, a.score),
		cmp.Compare(len(a.qualifier)+len(a.name), len(b.qualifier)+len(b.name)),
		cmp.Compare(x, y),
		cmp.Compare(a.entry.path, b.entry.path),
		cmp.Compare(a.decl.line, b.decl.line),
	)
}

// best keeps the limit best matches offered to it, in order.
type best struct {
	limit int
	list  []found
}

// floor is the score below which a match has no place.
func (b *best) floor() float64 {
	if len(b.list) < b.limit {
		return 0
	}
	return b.list[len(b.list)-1].score
}

func (b *best) offer(f *found) {
	i, _ := slices.BinarySearchFunc(b.list, f, func(have found, want *found) int { return compare(&have, want) })
	if i >= b.limit {
		return
	}
	if len(b.list) == b.limit {
		b.list = b.list[:b.limit-1]
	}
	b.list = slices.Insert(b.list, i, *f)
}

// query is a search's terms, compiled.
type query struct {
	terms []term
	mask  uint32
	// head is the pattern a symbol must contain in order, the first fuzzy
	// term's, to be worth scoring.
	head string
}

func compile(q string) query {
	c := query{terms: parseQuery(q)}
	for _, t := range c.terms {
		c.mask |= maskOf(t.text)
		// head is matched byte by byte, so it must be ASCII.
		if t.fuzzy && c.head == "" && strings.IndexFunc(t.text, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
			c.head = t.text
		}
	}
	return c
}

// consumed returns how many leading characters of pattern, from the k-th on,
// s has in order, ignoring case.
func consumed(pattern string, k int, s string) int {
	for i := 0; i < len(s) && k < len(pattern); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c == pattern[k] {
			k++
		}
	}
	return k
}

// worker searches a share of the files.
type worker struct {
	match  matcher
	q      *query
	chunks [2]string
	best   best
	// reached is consumed's answer for the qualifiers of pkg.
	pkg     *packageNames
	reached int
}

// Search returns the at most limit declarations best matching q, a query in
// gopls's syntax, best first.
func (x *Index) Search(ctx context.Context, q string, limit int) ([]Symbol, error) {
	compiled := compile(q)
	if len(compiled.terms) == 0 || limit <= 0 {
		return nil, nil
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if err := x.refresh(ctx, func(*entry) bool { return true }); err != nil {
		return nil, err
	}

	workers := make([]*worker, runtime.GOMAXPROCS(0))
	for i := range workers {
		// A matcher keeps a buffer, so each worker parses its own.
		own := compile(q)
		workers[i] = &worker{q: &own, match: combine(own.terms), best: best{limit: limit}}
	}
	// The workspace first: once it fills the list with scores no dependency
	// can reach, those are not looked at.
	floor := 0.0
	for _, workspace := range []bool{true, false} {
		var wg sync.WaitGroup
		for n, w := range workers {
			wg.Go(func() {
				// Changes of file at a time, so that the shares are even.
				for i := n; i < len(x.entries); i += len(workers) {
					e := &x.entries[i]
					if e.pkg.workspace != workspace || ctx.Err() != nil {
						continue
					}
					w.file(e, floor)
				}
			})
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		floor = merged(workers, limit).floor()
	}
	list := merged(workers, limit).list
	out := make([]Symbol, len(list))
	for i := range list {
		f := &list[i]
		out[i] = Symbol{
			Name:      strings.Clone(f.qualifier + f.name),
			Container: f.entry.pkg.path,
			Kind:      protocol.SymbolKind(f.decl.kind),
			File:      f.entry.path,
			Line:      f.decl.line,
			Start:     uint32(f.decl.start),
			End:       uint32(f.decl.end),
		}
	}
	return out, nil
}

// Declaring returns the sorted import paths of the workspace's packages that
// declare name at package level outside their test files: all of them, where
// [Index.Search] stops at its limit.
func (x *Index) Declaring(ctx context.Context, name string) ([]string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	// The files whose declarations another package can import.
	importable := func(e *entry) bool { return e.pkg.workspace && !strings.HasSuffix(e.path, "_test.go") }
	if err := x.refresh(ctx, importable); err != nil {
		return nil, err
	}
	var paths []string
	for i := range x.entries {
		e := &x.entries[i]
		if !importable(e) {
			continue
		}
		offset := 0
		for _, d := range e.file.decls {
			// A method or field is named after its type, so it never equals name.
			if e.file.names[offset:offset+int(d.size)] == name {
				paths = append(paths, e.pkg.path)
				break
			}
			offset += int(d.size)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func merged(workers []*worker, limit int) *best {
	all := &best{limit: limit}
	for _, w := range workers {
		for i := range w.best.list {
			all.offer(&w.best.list[i])
		}
	}
	return all
}

// file offers the declarations of e that match and can score at least floor.
func (w *worker) file(e *entry, floor float64) {
	pkg, head := e.pkg, w.q.head
	bound := 1.0
	if !pkg.workspace {
		bound = dependencyFactor
	}
	if bound < floor {
		return
	}
	if pkg != w.pkg {
		w.pkg = pkg
		w.reached = max(consumed(head, 0, pkg.dottedPath), consumed(head, 0, pkg.dottedName))
	}
	offset := 0
	for _, d := range e.file.decls {
		name := e.file.names[offset : offset+int(d.size)]
		offset += int(d.size)
		if w.q.mask&^(pkg.mask|d.mask) != 0 {
			continue
		}
		limit := bound
		if !pkg.workspace && d.flags&unexported != 0 {
			limit *= unexportedFactor
		}
		least := max(floor, w.best.floor())
		if limit < least {
			continue
		}
		if d.flags&nonASCII == 0 && consumed(head, w.reached, name) < len(head) {
			continue
		}
		qualifier, score := w.qualify(pkg, name)
		if !pkg.workspace {
			score *= dependencyFactor
			if d.flags&unexported != 0 {
				score *= unexportedFactor
			}
		}
		score *= 1 - depthPenalty*float64(d.flags&depthBits)
		if score <= 0 || score < least {
			continue
		}
		w.best.offer(&found{score: score, qualifier: qualifier, name: name, entry: e, decl: d})
	}
}

// qualify scores name the way gopls's default "dynamic" symbol style does,
// returning the qualifier to show it with: none if the match is within name,
// the package name if it reaches that far, else the import path, which also
// costs score.
func (w *worker) qualify(pkg *packageNames, name string) (string, float64) {
	short := pkg.dottedName[:len(pkg.dottedName)-1]
	endsInName := strings.HasSuffix(pkg.path, short)
	w.chunks[1] = name
	if !endsInName {
		w.chunks[0] = pkg.dottedName
		at, score := w.match(w.chunks[:])
		if score > 0 {
			if at >= len(pkg.dottedName) {
				return "", score
			}
			return pkg.dottedName, score * 0.8
		}
	}
	w.chunks[0] = pkg.dottedPath
	at, score := w.match(w.chunks[:])
	switch {
	case at >= len(pkg.dottedPath):
		return "", score
	case endsInName && at >= 0 && at >= len(pkg.path)-len(short):
		return pkg.dottedName, score
	default:
		return pkg.dottedPath, score * 0.6
	}
}
