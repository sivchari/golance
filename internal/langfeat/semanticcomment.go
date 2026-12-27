package langfeat

import (
	"bytes"
	"go/ast"
	"go/token"
	"go/types"
	"iter"
	"regexp"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/typecheck"
)

// compilerDirectives are the //go: directives gopls picks out.
var compilerDirectives = map[string]bool{
	"binary-only-package": true,
	"build":               true,
	"embed":               true,
	"linkname":            true,
	"noescape":            true,
	"noinline":            true,
	"norace":              true,
	"nosplit":             true,
	"uintptrescapes":      true,
}

// docLink matches a link of a doc comment, such as [F], [*p.T] or [p.T.M].
var docLink = regexp.MustCompile(`\[\*?((?:[\pL_][\pL_0-9]*\.){0,2}[\pL_][\pL_0-9]*)\]`)

// comment appends the tokens of the comment from start to end: a comment,
// apart from the name of a directive and from the names doc links refer to.
func (v *tokenVisitor) comment(toks []Token, start, end int) []Token {
	end = min(end, len(v.text))
	src := v.text[start:end]
	at := start
	add := func(to int, kind TokenKind, mods TokenModifier) {
		if to > at {
			toks = append(toks, Token{Range: Range{StartOffset: at, EndOffset: to}, Kind: kind, Modifiers: mods})
			at = to
		}
	}
	if bytes.HasPrefix(src, []byte("//go:")) {
		directive, _, _ := strings.Cut(string(src), " ")
		if compilerDirectives[directive[len("//go:"):]] {
			add(start+len("//"), TokenComment, 0)
			add(start+len(directive), TokenNamespace, 0)
			at = min(at+len(" "), end)
		}
		add(end, TokenComment, 0)
		return toks
	}
	for lineStart := 0; lineStart < len(src); {
		line := string(src[lineStart:])
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		v.docLinks(start+lineStart, line, add)
		lineStart += len(line) + 1
	}
	add(end, TokenComment, 0)
	return toks
}

// docLinks adds the names that the doc links of line, which starts at the
// offset start, refer to, each after the comment before it.
func (v *tokenVisitor) docLinks(start int, line string, add func(int, TokenKind, TokenModifier)) {
	for at, name := range linkedNames(line) {
		offset := start + at
		for i, obj := range v.lookupLink(name) {
			part, rest, _ := strings.Cut(name, ".")
			name = rest
			if i > 0 {
				offset += len(".")
			}
			if kind, ok := objectKind(obj); ok {
				add(offset, TokenComment, 0)
				add(offset+len(part), kind, v.objectModifiers(obj, kind))
			}
			offset += len(part)
		}
	}
}

// linkedNames yields the name each doc link of text refers to, without its
// brackets and "*", and where in text it starts.
func linkedNames(text string) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		if strings.IndexByte(text, '[') < 0 {
			return
		}
		for _, m := range docLink.FindAllStringSubmatchIndex(text, -1) {
			if !isLinkDefinition(text[m[1]:]) && !yield(m[2], text[m[2]:m[3]]) {
				return
			}
		}
	}
}

// DocLink is the part of a comment's doc link at a position.
type DocLink struct {
	// Names are those of the link up to the one at the position, such as
	// "fmt" and "Stringer".
	Names []string
	Range Range // of the name at the position
	File  *ast.File
}

// DocLinkAt returns the doc link whose name at offset is in file, ok=false if
// offset is on none. A name ends where its "." or "]" begins, and offset may
// be there.
func DocLinkAt(cp *check.CheckedPackage, file string, offset int) (DocLink, bool) {
	astFile, pos, tf, err := locate(cp, file, offset)
	if err != nil {
		return DocLink{}, false
	}
	for _, group := range astFile.Comments {
		for _, c := range group.List {
			if pos < c.Pos() || pos > c.End() {
				continue
			}
			at := int(pos - c.Pos())
			for start, name := range linkedNames(c.Text) {
				names := strings.Split(name, ".")
				for i, part := range names {
					if at >= start && at <= start+len(part) {
						from := c.Pos() + token.Pos(start)
						return DocLink{Names: names[:i+1], Range: rangeOf(tf, from, from+token.Pos(len(part))), File: astFile}, true
					}
					start += len(part) + len(".")
				}
			}
		}
	}
	return DocLink{}, false
}

// isLinkDefinition reports whether rest, what follows a "]", makes it the
// name of a link's URL.
func isLinkDefinition(rest string) bool {
	url, ok := strings.CutPrefix(rest, ":")
	if !ok {
		return false
	}
	scheme, _, ok := strings.Cut(strings.TrimSpace(url), "://")
	switch scheme {
	case "file", "ftp", "gopher", "http", schemeHTTPS, "mailto", "nntp":
		return ok
	}
	return false
}

// lookupLink returns what each part of the doc link name refers to, nil if
// it refers to nothing: an exported name of this package or of one imported,
// or a field or method of such a type.
func (v *tokenVisitor) lookupLink(name string) []types.Object {
	if qualifier, rest, ok := strings.Cut(name, "."); ok {
		if pkg := v.importNamed(qualifier); pkg != nil {
			// Decodes share the packages they write into, so another's scope
			// is read in turn with them.
			var objs []types.Object
			typecheck.ReadScopes(func() { objs = v.linkIn(pkg.Imported().Scope(), rest) })
			if objs == nil {
				return nil
			}
			return append([]types.Object{pkg}, objs...)
		}
	}
	return v.linkIn(v.cp.Package().Scope(), name)
}

// linkIn is lookupLink for a name without a package, looked up in scope.
func (v *tokenVisitor) linkIn(scope *types.Scope, name string) []types.Object {
	if receiver, member, ok := strings.Cut(name, "."); ok {
		tn, ok := scope.Lookup(receiver).(*types.TypeName)
		if !ok {
			return nil
		}
		named, ok := tn.Type().(*types.Named)
		if !ok {
			return nil
		}
		obj, _, _ := types.LookupFieldOrMethod(named, true, v.cp.Package(), member)
		if obj == nil {
			return nil
		}
		return []types.Object{tn, obj}
	}
	obj := scope.Lookup(name)
	if obj == nil || !obj.Exported() {
		return nil
	}
	return []types.Object{obj}
}

// importNamed returns the import the package's files know as name, nil if
// there is none or they disagree about it.
func (v *tokenVisitor) importNamed(name string) *types.PkgName {
	if v.imports == nil {
		v.imports = make(map[string]*types.PkgName)
		for _, file := range v.cp.Files() {
			for _, spec := range file.Imports {
				pkg := v.info.PkgNameOf(spec)
				if pkg == nil {
					continue
				}
				if old, ok := v.imports[pkg.Name()]; !ok {
					v.imports[pkg.Name()] = pkg
				} else if old != nil && old.Imported() != pkg.Imported() {
					v.imports[pkg.Name()] = nil
				}
			}
		}
	}
	return v.imports[name]
}
