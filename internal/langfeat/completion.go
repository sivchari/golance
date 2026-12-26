package langfeat

import (
	"context"
	"errors"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sivchari/golance/internal/check"
	"golang.org/x/tools/go/ast/astutil"
)

// CompletionKind categorizes a CompletionItem, independent of any LSP
// protocol type.
type CompletionKind int

// Kinds a CompletionItem can have.
const (
	KindText CompletionKind = iota
	KindFunc
	KindMethod
	KindField
	KindVar
	KindConst
	KindType // a named type that is neither a struct nor an interface
	KindPackage
	KindKeyword
	KindSnippet
	KindStruct
	KindInterface
)

// CompletionItem is one completion candidate.
type CompletionItem struct {
	Label    string
	Kind     CompletionKind
	Detail   string
	SortText string
	// AdditionalTextEdits are edits applied alongside accepting this item,
	// disjoint from the range the item's own text is inserted at: import
	// insertions, an operator placed before a selector's base, or the
	// removal of a postfix completion's receiver.
	AdditionalTextEdits []Edit
	// InsertText replaces the list's Insert (or Replace) range when the
	// item is accepted; empty means Label.
	InsertText string
	// FilterText is what a client should match the typed text against;
	// empty means Label.
	FilterText string
	// Snippet reports whether InsertText is in LSP snippet syntax.
	Snippet    bool
	Preselect  bool
	Deprecated bool
}

// CompletionOptions selects what CompletionWithOptions offers. The zero
// value yields plain-text items.
type CompletionOptions struct {
	// Snippets allows InsertText in snippet syntax: call arguments,
	// postfix completions and statement completions.
	Snippets bool
	// Placeholders names each call argument in a call snippet.
	Placeholders bool
	// Postfix offers postfix snippets such as "xs.append!"; it has no
	// effect without Snippets.
	Postfix bool
	// DeepBudget bounds the search for "a.b.c" candidates. Zero selects
	// the default and a negative value disables the search.
	DeepBudget time.Duration
	// MaxItems caps the number of items returned; zero selects the
	// default.
	MaxItems int
	// ImportPaths lists the importable packages, for completion inside an
	// import spec. nil offers nothing there.
	ImportPaths func() []string
	// Deprecated reports whether obj, declared outside the package being
	// edited, is documented as deprecated.
	Deprecated func(obj types.Object) bool
}

// CompletionList is CompletionWithOptions' result.
type CompletionList struct {
	Items []CompletionItem
	// Insert is the typed part of the identifier at the cursor, and
	// Replace the whole identifier: the two ranges an accepted item's
	// InsertText can replace.
	Insert  Range
	Replace Range
	// IsIncomplete reports that candidates were left out, so a client
	// must ask again as the user keeps typing instead of filtering.
	IsIncomplete bool
	// Unimported reports that candidates from packages not yet imported
	// apply at this position (see Unimported).
	Unimported bool
}

// Completion returns completion candidates for the cursor at offset (a
// byte offset from the start of file) against text, which must be the same
// content cp was checked against (see check.CheckedPackage.FileText), as
// plain-text items.
func Completion(cp *check.CheckedPackage, text []byte, file string, offset int) ([]CompletionItem, error) {
	list, err := CompletionWithOptions(context.Background(), cp, text, file, offset, CompletionOptions{})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// ErrNeedsWholePackage is returned by CompletionWithOptions for a file check
// (see check.CheckedPackage.FileOnly) that cannot rank the candidates as the
// check of the whole package would.
var ErrNeedsWholePackage = errors.New("langfeat: needs the check of the whole package")

// CompletionWithOptions is Completion with client-dependent behavior and
// cancellation: it returns ctx's error if ctx ends before the candidates
// are collected.
//
// The syntax around the cursor is read from a repaired copy of the
// enclosing declaration, so that half-typed code still has a usable shape,
// while types come from cp. A selector whose base cannot be resolved yields
// no items: whether it names a package not yet imported is Unimported's
// question, which needs the workspace graph this package never reads.
func CompletionWithOptions(ctx context.Context, cp *check.CheckedPackage, text []byte, file string, offset int, opts CompletionOptions) (*CompletionList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c, err := newCompleter(ctx, cp, text, file, offset, opts)
	if err != nil {
		return nil, err
	}
	c.collect()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.canRank() {
		return nil, ErrNeedsWholePackage
	}
	return c.list(), nil
}

// MergeUnimported concatenates candidates (typically resolved from the
// xref symbol-name index by the server layer, for symbols not yet
// imported) after items. It performs no deduplication or re-ranking: the
// server layer owns how unimported candidates are sourced and ordered.
func MergeUnimported(items, candidates []CompletionItem) []CompletionItem {
	return append(items, candidates...)
}

// UnimportedContext describes what unimported-package lookup, if any,
// applies to the same cursor position a Completion call was made against —
// a second, cheap pass over the same AST (Completion's own path is not
// exposed to callers), for the server layer to resolve candidates against
// its own workspace/graph state (Completion itself never reads the graph)
// and turn into CompletionItems via UnimportedPackageItems/
// UnimportedMemberItems.
type UnimportedContext struct {
	// Prefix is the identifier prefix already typed at the cursor — the
	// package name being typed for a Selector == "" (shape 1) context, or
	// the member name prefix for a Selector != "" (shape 2) one.
	Prefix string
	// Selector is the base identifier's name in a "Selector.Prefix"
	// qualified-selector position whose base does not already resolve (to
	// an imported package or a value) — a shape-2 candidate. Empty for a
	// bare lexical-position prefix instead (shape 1).
	Selector string
}

// Unimported reports the UnimportedContext for the cursor at offset in
// text (see Completion for the shared coordinate system), or ok=false if
// no unimported-package lookup applies there: a shape-2 selector whose
// base already resolves (nothing to add), or a shape-1 lexical position
// with an empty prefix — mirroring gopls's own "don't suggest unimported
// packages if we have absolutely nothing to go on" cutoff, since scoring
// every package in the workspace against an empty prefix is all cost and
// no signal.
func Unimported(cp *check.CheckedPackage, text []byte, file string, offset int) (UnimportedContext, bool) {
	offset = min(max(offset, 0), len(text))
	prefixStart := scanIdentBack(text, offset)
	prefix := string(text[prefixStart:offset])

	astFile, ctxPos, _, err := locate(cp, file, prefixStart)
	if err != nil {
		return UnimportedContext{}, false
	}
	path, _ := astutil.PathEnclosingInterval(astFile, ctxPos, ctxPos)

	if sel := enclosingSelector(path); sel != nil {
		if name, ok := unresolvedSelectorBase(cp, sel); ok {
			return UnimportedContext{Selector: name, Prefix: prefix}, true
		}
		return UnimportedContext{}, false
	}

	if prefix == "" {
		return UnimportedContext{}, false
	}
	return UnimportedContext{Prefix: prefix}, true
}

// UnimportedPackageCandidate names a graph-known package that could satisfy
// an unimported-package completion: its declared name (e.g. "strings",
// read from its package clause — can differ from its import path's last
// segment) and import path.
type UnimportedPackageCandidate struct {
	Name       string
	ImportPath string
}

// UnimportedPackageItems returns one KindPackage CompletionItem per
// candidate (shape 1: the user is typing a package name itself, not yet
// imported), ranked below every in-scope candidate via SortText (see the
// rank* constants) — each carrying the AdditionalTextEdits that import
// candidate's path into file's current content text. A candidate whose
// import edit cannot be computed (e.g. text fails to parse) is silently
// skipped rather than failing the whole completion request.
func UnimportedPackageItems(file string, text []byte, prefix string, candidates []UnimportedPackageCandidate) []CompletionItem {
	items := make([]CompletionItem, 0, len(candidates))
	for _, c := range candidates {
		edit, err := importInsertEdit(file, text, c.Name, c.ImportPath)
		if err != nil {
			continue
		}
		items = append(items, CompletionItem{
			Label:               c.Name,
			Kind:                KindPackage,
			Detail:              strconv.Quote(c.ImportPath),
			AdditionalTextEdits: []Edit{edit},
		})
	}
	return filterAndRankBase(items, prefix, rankUnimported, rankUnimportedFuzzy)
}

// UnimportedMemberItems returns candidate's exported member
// CompletionItems (shape 2: "pkg.Prefix" where pkg names candidate but is
// not yet imported), matching prefix, with the same Kind/Detail formatting
// as an already-imported package's members. Every returned item carries the
// same AdditionalTextEdits importing candidate's path; pkg is candidate's
// already-decoded *types.Package (the caller resolves this from export
// data — see internal/typecheck — since Unimported itself never reads the
// graph).
func UnimportedMemberItems(file string, text []byte, prefix string, candidate UnimportedPackageCandidate, pkg *types.Package) []CompletionItem {
	edit, err := importInsertEdit(file, text, candidate.Name, candidate.ImportPath)
	if err != nil {
		return nil
	}
	items := packageMemberItems(pkg)
	for i := range items {
		items[i].AdditionalTextEdits = []Edit{edit}
	}
	return filterAndRankBase(items, prefix, rankUnimported, rankUnimportedFuzzy)
}

// SnippetUnimportedCalls turns the function items of UnimportedMemberItems
// for pkg into call snippets, the way an imported package's functions are
// completed, where opts and the text after the cursor allow it.
func SnippetUnimportedCalls(items []CompletionItem, pkg *types.Package, text []byte, offset int, opts CompletionOptions) {
	if !opts.Snippets {
		return
	}
	c := &completer{pkg: pkg, text: text, identEnd: scanIdentForward(text, offset), opts: opts}
	if c.followedByParen() {
		return
	}
	c.imports = map[string]string{}
	for i := range items {
		if fn, ok := pkg.Scope().Lookup(items[i].Label).(*types.Func); ok {
			// The signature is written from outside pkg.
			c.pkg = nil
			items[i].InsertText, items[i].Snippet = c.callSnippet(&candidate{obj: fn}, fn.Name()), true
			c.pkg = pkg
		}
	}
}

// enclosingSelector returns the nearest *ast.SelectorExpr in path, or nil
// if path contains none.
func enclosingSelector(path []ast.Node) *ast.SelectorExpr {
	for _, n := range path {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			return sel
		}
	}
	return nil
}

// unresolvedSelectorBase reports whether sel.X is a plain identifier that
// resolves to neither an imported package nor a typed value — the shape
// Unimported's shape-2 lookup (and ResolveCompletionDoc's identical
// fallback in completiondoc.go) treats as a candidate unimported-package
// qualifier instead, along with that identifier's own name. This is also
// exactly the shape completion itself offers nothing for: an undeclared
// identifier, or one whose own initializer never type-checked far enough to
// record anything for it, leaves nothing in cp's type information to base
// member candidates on.
func unresolvedSelectorBase(cp *check.CheckedPackage, sel *ast.SelectorExpr) (name string, ok bool) {
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", false
	}
	// An identifier naming nothing has no object; whether go/types also
	// records Typ[Invalid] for it differs between Go releases.
	if cp.Info().ObjectOf(id) != nil {
		return "", false // an imported package or a value; ordinary member completion handles it
	}
	return id.Name, true
}

// underlyingStruct returns t's underlying *types.Struct, unwrapping a
// single pointer indirection first. It returns nil if t is not (or does
// not point to) a struct.
func underlyingStruct(t types.Type) *types.Struct {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	st, _ := t.Underlying().(*types.Struct)
	return st
}

// packageMemberItems returns pkg's exported package-level members.
func packageMemberItems(pkg *types.Package) []CompletionItem {
	scope := pkg.Scope()
	items := make([]CompletionItem, 0, len(scope.Names()))
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		kind := kindForObject(obj)
		if kind == KindStruct {
			// A package read from its symbols does not tell a struct apart.
			kind = KindType
		}
		items = append(items, CompletionItem{
			Label:  name,
			Kind:   kind,
			Detail: unimportedDetail(kind, pkg.Path()),
		})
	}
	return items
}

// unimportedDetail describes a member of a package not imported yet, whose
// type the item does not spell out.
func unimportedDetail(kind CompletionKind, importPath string) string {
	word := "type"
	switch kind {
	case KindFunc:
		word = "func"
	case KindVar:
		word = "var"
	case KindConst:
		word = "const"
	}
	return word + " (from " + strconv.Quote(importPath) + ")"
}

// kindForObject maps a types.Object to its CompletionKind.
func kindForObject(obj types.Object) CompletionKind {
	switch o := obj.(type) {
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			return KindMethod
		}
		return KindFunc
	case *types.Builtin:
		return KindFunc
	case *types.Var:
		if o.IsField() {
			return KindField
		}
		return KindVar
	case *types.Const, *types.Label:
		return KindConst
	case *types.Nil:
		return KindVar
	case *types.TypeName:
		switch o.Type().Underlying().(type) {
		case *types.Struct:
			return KindStruct
		case *types.Interface:
			return KindInterface
		}
		return KindType
	case *types.PkgName:
		return KindPackage
	default:
		return KindText
	}
}

// Rank prefixes SortText values sort by: in-scope candidates
// (rankInScope) always precede unimported ones, matching gopls's
// unimportedScore, which always scores below any in-scope candidate — see
// UnimportedPackageItems/UnimportedMemberItems.
const (
	rankInScope         = "0"
	rankUnimported      = "2"
	rankUnimportedFuzzy = "3"
)

// filterAndRankBase keeps only items whose Label starts with prefix, sets
// each survivor's SortText from exactBase (case-sensitive match) or
// fuzzyBase (case-insensitive match), and returns them sorted by rank then
// label.
func filterAndRankBase(items []CompletionItem, prefix, exactBase, fuzzyBase string) []CompletionItem {
	lowerPrefix := strings.ToLower(prefix)
	out := make([]CompletionItem, 0, len(items))
	for _, it := range items {
		switch {
		case prefix == "" || strings.HasPrefix(it.Label, prefix):
			it.SortText = exactBase + it.Label
		case strings.HasPrefix(strings.ToLower(it.Label), lowerPrefix):
			it.SortText = fuzzyBase + it.Label
		default:
			continue
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SortText < out[j].SortText })
	return out
}

// scanIdentBack returns the byte offset of the start of the identifier
// ending at offset in text, or offset itself if text[offset-1] is not an
// identifier rune. offset is clamped to [0, len(text)] first: callers'
// offsets are validated against one overlay read, but ResolveCompletionDoc
// passes its own offset straight through without re-checking it against the
// text (read separately, and possibly later) passed in here.
func scanIdentBack(text []byte, offset int) int {
	i := min(max(offset, 0), len(text))
	for i > 0 {
		r, size := utf8.DecodeLastRune(text[:i])
		if !isIdentRune(r) {
			break
		}
		i -= size
	}
	return i
}

// scanIdentForward returns the byte offset just past the identifier
// starting at offset in text, or offset itself if none starts there.
func scanIdentForward(text []byte, offset int) int {
	i := min(max(offset, 0), len(text))
	for i < len(text) {
		r, size := utf8.DecodeRune(text[i:])
		if !isIdentRune(r) {
			break
		}
		i += size
	}
	return i
}

func isIdentRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// posAt returns the token.Pos for offset in tf, clamped to tf's bounds.
func posAt(tf *token.File, offset int) token.Pos {
	return tf.Pos(min(max(offset, 0), tf.Size()))
}
