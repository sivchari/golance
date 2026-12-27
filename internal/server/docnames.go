package server

import (
	"go/doc/comment"
	"go/token"
	"go/types"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// bracketedName matches a name in brackets, of at most a package, a type and a
// member.
var bracketedName = regexp.MustCompile(`\[(\*?[\pL_][\pL_0-9]*(?:\.[\pL_][\pL_0-9]*){0,2})\]`)

// linkNames adds to blocks the doc links go/doc/comment leaves as text because
// the name is unexported or only partly resolves, which gopls links too.
// Unlike gopls, and like go/doc/comment, it takes no bracket inside a word,
// which is an index or part of one.
func (d *docScope) linkNames(blocks []comment.Block) {
	for _, b := range blocks {
		switch b := b.(type) {
		case *comment.Paragraph:
			b.Text = d.linkTexts(b.Text)
		case *comment.List:
			for _, item := range b.Items {
				d.linkNames(item.Content)
			}
		}
	}
}

func (d *docScope) linkTexts(texts []comment.Text) []comment.Text {
	var out []comment.Text
	for _, t := range texts {
		plain, ok := t.(comment.Plain)
		if !ok {
			out = append(out, t)
			continue
		}
		s, done := string(plain), 0
		for _, m := range bracketedName.FindAllStringSubmatchIndex(s, -1) {
			if !standsAlone(s[:m[0]], s[m[1]:]) {
				continue
			}
			label := s[m[2]:m[3]]
			pos, ok := d.resolveName(strings.TrimPrefix(label, "*"))
			if !ok {
				continue
			}
			link := &comment.DocLink{Text: []comment.Text{comment.Plain(label)}}
			if d.named == nil {
				d.named = make(map[*comment.DocLink]token.Position)
			}
			d.named[link] = pos
			out = append(out, comment.Plain(s[done:m[0]]), link)
			done = m[1]
		}
		out = append(out, comment.Plain(s[done:]))
	}
	return out
}

// standsAlone reports whether what is between before and after is set apart
// from them by punctuation or space, as a doc link has to be.
func standsAlone(before, after string) bool {
	apart := func(r rune) bool { return r == utf8.RuneError || unicode.IsPunct(r) || unicode.IsSpace(r) }
	last, _ := utf8.DecodeLastRuneInString(before)
	next, _ := utf8.DecodeRuneInString(after)
	return apart(last) && apart(next)
}

// resolveName returns where name, a dotted one, leads: the declaration of the
// longest leading part of it that means anything here.
func (d *docScope) resolveName(name string) (token.Position, bool) {
	obj, path, n := d.meaning(strings.Split(name, "."))
	switch {
	case n == 0:
		return token.Position{}, false
	case obj == nil:
		return d.importSpec(path)
	}
	return d.locate(obj)
}

// meaning returns what the longest leading part of names, those of a dotted
// name, means here and how many of them it has: an object, or nil for the
// declaring file's import of path. n is 0 if not even the first means
// anything.
func (d *docScope) meaning(names []string) (obj types.Object, path string, n int) {
	if d.pkg == nil {
		return nil, "", 0
	}
	if path, ok := d.lookupPackage(names[0]); ok && d.fileImport(path) != nil {
		var member types.Object
		if len(names) > 1 {
			if pkg := d.linked(path); pkg != nil {
				member = scopeLookup(pkg, names[1])
			}
		}
		if member != nil {
			obj, n = deepestMember(member, names[2:])
			return obj, path, n + 2
		}
		return nil, path, 1
	}
	if first := lookupName(d.pkg, names[0]); first != nil {
		obj, n = deepestMember(first, names[1:])
		return obj, "", n + 1
	}
	return nil, "", 0
}

// deepestMember follows names from the type obj through its fields and methods
// for as far as they exist, and returns how many it followed.
func deepestMember(obj types.Object, names []string) (types.Object, int) {
	for i, name := range names {
		typ, ok := obj.(*types.TypeName)
		if !ok {
			return obj, i
		}
		member, _, _ := types.LookupFieldOrMethod(typ.Type(), true, typ.Pkg(), name)
		if member == nil {
			return obj, i
		}
		obj = member
	}
	return obj, len(names)
}
