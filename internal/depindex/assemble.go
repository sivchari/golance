package depindex

import (
	"cmp"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/sigmatch"
)

// maxAliasDepth bounds alias expansion, which invalid source could otherwise
// make cyclic.
const maxAliasDepth = 16

// assembler flattens the parsed packages' declarations into method sets.
type assembler struct {
	x      *Index
	pkgs   map[string]*rawPackage
	fileOf map[string]uint32
	declOf map[position]uint32
}

func assemble(raws []*rawPackage) *Index {
	a := &assembler{
		x:      &Index{idOf: make(map[string]uint32), named: make(map[typeRef]uint32), texts: make(map[uint64]string)},
		pkgs:   make(map[string]*rawPackage, len(raws)),
		fileOf: make(map[string]uint32),
		declOf: make(map[position]uint32),
	}
	for _, p := range raws {
		a.pkgs[p.path] = p
	}
	for _, p := range raws {
		names := make([]string, 0, len(p.types))
		for name, t := range p.types {
			if !t.alias {
				names = append(names, name)
			}
		}
		slices.SortFunc(names, func(i, j string) int { return cmp.Compare(p.types[i].declIndex, p.types[j].declIndex) })
		for _, name := range names {
			a.add(p, name)
		}
	}
	for _, p := range raws {
		for name, t := range p.types {
			if !t.alias || t.named == nil {
				continue
			}
			ref, _ := a.resolve(*t.named)
			if i, ok := a.x.named[ref]; ok {
				a.x.named[typeRef{pkg: p.path, name: name}] = i
			}
		}
	}
	a.x.byID = make([][]uint32, len(a.x.ids))
	for i := range a.x.types {
		for _, e := range a.x.types[i].methods {
			a.x.byID[e.id] = append(a.x.byID[e.id], uint32(i))
		}
	}
	return a.x
}

// add records the type name of p, if it has any method.
func (a *assembler) add(p *rawPackage, name string) {
	methods, iface := a.methodSet(typeRef{pkg: p.path, name: name})
	if len(methods) == 0 {
		return
	}
	slices.SortFunc(methods, func(i, j entry) int { return cmp.Compare(i.id, j.id) })
	t := p.types[name]
	a.x.named[typeRef{pkg: p.path, name: name}] = uint32(len(a.x.types)) //nolint:gosec // far fewer than 2^32 types
	a.x.types = append(a.x.types, typeInfo{
		pkg: p.path, name: name, iface: iface,
		decl: a.decl(t.pos, name), methods: slices.Clip(methods),
	})
}

// resolve follows aliases from ref to the declaration of a type, nil if the
// index has none.
func (a *assembler) resolve(ref typeRef) (typeRef, *rawType) {
	for range maxAliasDepth {
		p := a.pkgs[ref.pkg]
		if p == nil {
			return ref, nil
		}
		t := p.types[ref.name]
		if t == nil || !t.alias || t.named == nil {
			return ref, t
		}
		ref = *t.named
	}
	return ref, nil
}

// underlying follows the declarations naming another type, from t declared at
// ref, to the type literal at the end.
func (a *assembler) underlying(ref typeRef, t *rawType) (typeRef, *rawType) {
	for range maxAliasDepth {
		if t == nil || t.named == nil {
			break
		}
		ref, t = a.resolve(*t.named)
	}
	return ref, t
}

// isError reports whether ref is the predeclared error interface.
func isError(ref typeRef) bool { return ref.pkg == "" && ref.name == errorName }

// methodSet returns the method set of ref, or of *ref when ref is not an
// interface, and whether ref is an interface. Methods promoted through
// embedding follow Go's rule: the shallowest declaration of a name wins, and
// two at the same depth cancel out, except between embedded interfaces of an
// interface, where they are one method.
func (a *assembler) methodSet(ref typeRef) ([]entry, bool) {
	ref, root := a.resolve(ref)
	// A declaration naming another type takes its method set if that one is
	// an interface, and its embedded fields' promoted methods if a struct.
	underRef, underlying := a.underlying(ref, root)
	iface := isError(underRef) || (underlying != nil && underlying.iface)

	s := &setBuilder{a: a, iface: iface, seen: make(map[uint32]bool), shadowed: make(map[string]bool), visited: make(map[typeRef]bool)}
	var level []typeRef
	switch {
	case iface:
		level = append(level, underRef)
	case root != nil:
		s.declared(ref.pkg, root.methods)
		if underlying != nil {
			s.shadow(underRef.pkg, underlying)
			level = underlying.embeds
		}
		s.commit()
	}
	for len(level) > 0 {
		level = s.depth(level)
	}
	return s.out, iface
}

// setBuilder accumulates a method set one embedding depth at a time.
type setBuilder struct {
	a        *assembler
	iface    bool
	seen     map[uint32]bool // ids declared at a shallower depth
	shadowed map[string]bool // ids a shallower struct field's name hides
	visited  map[typeRef]bool
	level    []entry
	hidden   []string // ids of the current depth's field names
	out      []entry
}

// depth adds the methods of the types embedded at one depth and returns the
// types embedded one deeper.
func (s *setBuilder) depth(level []typeRef) []typeRef {
	var next []typeRef
	for i := 0; i < len(level); i++ {
		r, t := s.a.resolve(level[i])
		if isError(r) {
			s.builtinError()
			continue
		}
		if t == nil || s.visited[r] {
			continue
		}
		s.visited[r] = true
		underRef, under := s.a.underlying(r, t)
		if isError(underRef) {
			s.builtinError()
		}
		if !t.iface {
			s.declared(r.pkg, t.methods)
		}
		switch {
		case under == nil:
		case under.iface:
			s.declared(underRef.pkg, under.methods)
			if s.iface {
				level = append(level, under.embeds...) // one union, whatever the depth
			} else {
				next = append(next, under.embeds...)
			}
		default:
			s.shadow(underRef.pkg, under)
			next = append(next, under.embeds...)
		}
	}
	s.commit()
	return next
}

func (s *setBuilder) declared(pkgPath string, methods []rawMethod) {
	for i := range methods {
		m := &methods[i]
		var sig uint64
		if !m.tricky {
			if text, ok := s.a.expand(m.sig, 0); ok {
				sig = s.a.signature(text)
			}
		}
		s.level = append(s.level, entry{id: s.a.id(MethodID(pkgPath, m.name)), arity: m.arity, sig: sig, decl: s.a.decl(m.pos, m.name)})
	}
}

// builtinError adds the predeclared error interface's method, which has no
// declaration to point at.
func (s *setBuilder) builtinError() {
	s.level = append(s.level, entry{id: s.a.id("Error"), arity: Arity(0, 1, false), sig: s.a.signature("()(string)"), decl: s.a.decl(position{}, "Error")})
}

// signature returns the fingerprint of the canonical signature text, keeping
// the text.
func (a *assembler) signature(text string) uint64 {
	fp := sigmatch.Fingerprint(text)
	a.x.texts[fp] = text
	return fp
}

// shadow records the field names of t, declared in pkgPath: they hide the
// methods of the same name that t's embedded fields promote. An embedded
// field is named after its type.
func (s *setBuilder) shadow(pkgPath string, t *rawType) {
	if t.iface {
		return
	}
	for _, f := range t.fields {
		s.hidden = append(s.hidden, MethodID(pkgPath, f))
	}
	for _, e := range t.embeds {
		s.hidden = append(s.hidden, MethodID(pkgPath, e.name))
	}
}

// commit ends the current depth. A field hides the methods of its name at its
// own depth and below.
func (s *setBuilder) commit() {
	for _, name := range s.hidden {
		s.shadowed[name] = true
	}
	count := make(map[uint32]int, len(s.level))
	for _, e := range s.level {
		count[e.id]++
	}
	for _, e := range s.level {
		if s.seen[e.id] || s.shadowed[s.a.x.ids[e.id]] || (count[e.id] > 1 && !s.iface) {
			continue
		}
		s.seen[e.id] = true
		s.out = append(s.out, e)
	}
	for id := range count {
		s.seen[id] = true
	}
	s.level, s.hidden = s.level[:0], s.hidden[:0]
}

// expand replaces the references of a rendered signature with their canonical
// form: the path and name of the type, or what an alias stands for.
func (a *assembler) expand(sig string, depth int) (string, bool) {
	if !strings.Contains(sig, refMark) {
		return sig, true
	}
	if depth > maxAliasDepth {
		return "", false
	}
	var b strings.Builder
	for i, part := range strings.Split(sig, refMark) {
		if i%2 == 0 {
			b.WriteString(part)
			continue
		}
		text, ok := a.expandRef(part, depth)
		if !ok {
			return "", false
		}
		b.WriteString(text)
	}
	return b.String(), true
}

func (a *assembler) expandRef(ref string, depth int) (string, bool) {
	dot := strings.LastIndexByte(ref, '.')
	if dot < 0 {
		return ref, true // error, comparable
	}
	p := a.pkgs[ref[:dot]]
	if p == nil {
		return ref, true
	}
	t := p.types[ref[dot+1:]]
	switch {
	case t == nil || !t.alias:
		return ref, true
	case t.named != nil:
		if t.named.pkg == "" {
			return a.expand(predeclared[t.named.name], depth+1)
		}
		return a.expandRef(t.named.pkg+"."+t.named.name, depth+1)
	case t.aliasRaw:
		return "", false
	default:
		return a.expand(t.aliasSig, depth+1)
	}
}

func (a *assembler) id(name string) uint32 {
	id, ok := a.x.idOf[name]
	if !ok {
		id = uint32(len(a.x.ids)) //nolint:gosec // far fewer than 2^32 method names
		a.x.ids = append(a.x.ids, name)
		a.x.idOf[name] = id
	}
	return id
}

func (a *assembler) decl(pos position, name string) uint32 {
	if i, ok := a.declOf[pos]; ok {
		return i
	}
	file, ok := a.fileOf[pos.file]
	if !ok {
		file = uint32(len(a.x.files)) //nolint:gosec // far fewer than 2^32 files
		a.x.files = append(a.x.files, pos.file)
		a.fileOf[pos.file] = file
	}
	i := uint32(len(a.x.decls))                                                                               //nolint:gosec // far fewer than 2^32 declarations
	a.x.decls = append(a.x.decls, decl{file: file, line: pos.line, col: pos.col, nameLen: uint32(len(name))}) //nolint:gosec // identifier length
	a.declOf[pos] = i
	return i
}
