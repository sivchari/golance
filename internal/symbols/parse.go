package symbols

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.lsp.dev/protocol"
)

// file holds the declarations of one file, compactly: the index of a
// module's dependencies has hundreds of thousands.
type file struct {
	names string // the declarations' names, one after another
	decls []decl
}

type decl struct {
	mask  uint32 // the classes of the name's characters, see maskOf
	line  uint32 // 0-based
	start uint16 // UTF-16 code units, as LSP counts
	end   uint16
	size  uint16 // bytes of the name in file.names
	kind  uint8  // protocol.SymbolKind
	flags uint8
}

// The flags of a decl: the low bits are its nesting depth, at most 3.
const (
	depthBits  = 3
	unexported = 4 // some part of the name is not exported
	nonASCII   = 8
)

// maskOf returns the classes of characters s has, ignoring case: a symbol can
// only match a query whose classes it all has.
func maskOf(s string) uint32 {
	var mask uint32
	for i := range len(s) {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z':
			mask |= 1 << (c - 'a')
		case 'A' <= c && c <= 'Z':
			mask |= 1 << (c - 'A')
		case '0' <= c && c <= '9':
			mask |= 1 << 26
		case c == '_':
			mask |= 1 << 27
		case c == '.':
			mask |= 1 << 28
		case c == '/':
			mask |= 1 << 29
		case c == '-':
			mask |= 1 << 30
		default:
			mask |= 1 << 31
		}
	}
	return mask
}

// declarer collects the declarations of a file.
type declarer struct {
	tok   *token.File
	src   []byte
	names strings.Builder
	decls []decl
}

// parseFile returns the declarations of the file at path holding src: the
// package-level ones and the fields and methods of the types declared there,
// as far as src parses.
func parseFile(path string, src []byte) *file {
	fset := token.NewFileSet()
	// A file with syntax errors still has the declarations that parsed.
	f, _ := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if f == nil || !f.Package.IsValid() {
		return &file{}
	}
	d := &declarer{tok: fset.File(f.Package), src: src}
	for _, decl := range f.Decls {
		d.declaration(decl)
	}
	return &file{names: strings.Clone(d.names.String()), decls: append([]decl(nil), d.decls...)}
}

func (d *declarer) declaration(n ast.Decl) {
	switch n := n.(type) {
	case *ast.FuncDecl:
		if n.Recv.NumFields() == 0 {
			d.add(n.Name.Name, protocol.SymbolKindFunction, n.Name)
			return
		}
		name := n.Name.Name
		if recv := receiverName(n.Recv.List[0].Type); recv != "" {
			name = recv + "." + name
		}
		d.add(name, protocol.SymbolKindMethod, n.Name)
	case *ast.GenDecl:
		for _, spec := range n.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				d.typeSpec(spec)
			case *ast.ValueSpec:
				kind := protocol.SymbolKindVariable
				if n.Tok == token.CONST {
					kind = protocol.SymbolKindConstant
				}
				for _, name := range spec.Names {
					d.add(name.Name, kind, name)
				}
			}
		}
	}
}

// receiverName returns the name of the type a receiver of type expr belongs
// to, empty if it has none.
func receiverName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

func (d *declarer) typeSpec(spec *ast.TypeSpec) {
	kind := protocol.SymbolKindClass
	switch spec.Type.(type) {
	case *ast.InterfaceType:
		kind = protocol.SymbolKindInterface
	case *ast.StructType:
		kind = protocol.SymbolKindStruct
	}
	d.add(spec.Name.Name, kind, spec.Name)
	d.members(spec.Type, spec.Name.Name+".")
}

// members declares the fields of a struct type and the methods of an
// interface type, and theirs in turn, their names behind prefix.
func (d *declarer) members(expr ast.Expr, prefix string) {
	var fields *ast.FieldList
	embedded, named := protocol.SymbolKindField, protocol.SymbolKindField
	switch t := expr.(type) {
	case *ast.StructType:
		fields = t.Fields
	case *ast.InterfaceType:
		fields = t.Methods
		embedded, named = protocol.SymbolKindInterface, protocol.SymbolKindMethod
	default:
		return
	}
	for _, field := range fields.List {
		if len(field.Names) == 0 {
			var name string
			if sel, ok := field.Type.(*ast.SelectorExpr); ok {
				name = sel.Sel.Name
			} else {
				name = types.ExprString(field.Type)
			}
			d.add(prefix+name, embedded, field)
		}
		for _, name := range field.Names {
			d.add(prefix+name.Name, named, name)
			d.members(field.Type, prefix+name.Name+".")
		}
	}
}

// add declares name, shown at node.
func (d *declarer) add(name string, kind protocol.SymbolKind, node ast.Node) {
	if name == "" || len(name) > math.MaxUint16 {
		return
	}
	offset := d.tok.Offset(node.Pos())
	// Not Line, which a //line directive moves away from LineStart's lines.
	line := d.tok.PositionFor(node.Pos(), false).Line
	lineStart := d.tok.Offset(d.tok.LineStart(line))
	length := d.tok.Offset(node.End()) - offset
	if offset+length > len(d.src) {
		return
	}
	text := d.src[offset : offset+length]
	if i := bytes.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	start := utf16Len(d.src[lineStart:offset])
	end := start + utf16Len(text)
	if end > math.MaxUint16 || line < 1 || line > math.MaxInt32 {
		return
	}
	d.names.WriteString(name)
	d.decls = append(d.decls, decl{
		mask:  maskOf(name),
		line:  uint32(line - 1),
		start: uint16(start),     //nolint:gosec // at most end, bounded above
		end:   uint16(end),       //nolint:gosec // bounded above
		size:  uint16(len(name)), //nolint:gosec // bounded above
		kind:  uint8(kind),       //nolint:gosec // LSP has under 256 symbol kinds
		flags: flagsOf(name),
	})
}

func flagsOf(name string) uint8 {
	var flags uint8
	for part := range strings.SplitSeq(name, ".") {
		if r, _ := utf8.DecodeRuneInString(part); !unicode.IsUpper(r) {
			flags |= unexported
		}
	}
	flags |= uint8(min(strings.Count(name, "."), depthBits)) //nolint:gosec // at most depthBits
	for i := range len(name) {
		if name[i] >= utf8.RuneSelf {
			flags |= nonASCII
			break
		}
	}
	return flags
}

func utf16Len(b []byte) int {
	n := 0
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		n++
		if r >= 0x10000 {
			n++
		}
		b = b[size:]
	}
	return n
}
