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
	if d.pkg == nil {
		return token.Position{}, false
	}
	parts := strings.Split(name, ".")
	if path, ok := d.lookupPackage(parts[0]); ok && d.fileImport(path) != nil {
		return d.resolveImported(path, parts[1:])
	}
	obj := lookupName(d.pkg, parts[0])
	if obj == nil {
		return token.Position{}, false
	}
	return d.locate(deepestMember(obj, parts[1:]))
}

// resolveImported is resolveName for the names after that of the package at
// path, which the declaring file imports.
func (d *docScope) resolveImported(path string, names []string) (token.Position, bool) {
	if len(names) > 0 {
		if pkg := d.linked(path); pkg != nil {
			if obj := pkg.Scope().Lookup(names[0]); obj != nil {
				return d.locate(deepestMember(obj, names[1:]))
			}
		}
	}
	return d.importSpec(path)
}

// deepestMember follows names from the type obj through its fields and methods
// for as far as they exist.
func deepestMember(obj types.Object, names []string) types.Object {
	for _, name := range names {
		typ, ok := obj.(*types.TypeName)
		if !ok {
			break
		}
		member, _, _ := types.LookupFieldOrMethod(typ.Type(), true, typ.Pkg(), name)
		if member == nil {
			break
		}
		obj = member
	}
	return obj
}
