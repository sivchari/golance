package langfeat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/diff"
)

// Code action kinds, spelled as gopls spells them.
const (
	KindQuickFix           = "quickfix"
	KindExtractConstant    = "refactor.extract.constant"
	KindExtractConstantAll = "refactor.extract.constant-all"
	KindExtractFunction    = "refactor.extract.function"
	KindExtractMethod      = "refactor.extract.method"
	KindExtractToNewFile   = "refactor.extract.toNewFile"
	KindExtractVariable    = "refactor.extract.variable"
	KindExtractVariableAll = "refactor.extract.variable-all"
	KindInlineCall         = "refactor.inline.call"
	KindInlineVariable     = "refactor.inline.variable"
	KindAddTags            = "refactor.rewrite.addTags"
	KindChangeQuote        = "refactor.rewrite.changeQuote"
	KindEliminateDotImport = "refactor.rewrite.eliminateDotImport"
	KindFillStruct         = "refactor.rewrite.fillStruct"
	KindFillSwitch         = "refactor.rewrite.fillSwitch"
	KindInvertIf           = "refactor.rewrite.invertIf"
	KindJoinLines          = "refactor.rewrite.joinLines"
	KindMoveParamLeft      = "refactor.rewrite.moveParamLeft"
	KindMoveParamRight     = "refactor.rewrite.moveParamRight"
	KindRemoveTags         = "refactor.rewrite.removeTags"
	KindRemoveUnusedParam  = "refactor.rewrite.removeUnusedParam"
	KindSplitLines         = "refactor.rewrite.splitLines"
	KindAddTest            = "source.addTest"
)

// RefactorKinds lists every kind Refactorings can return.
var RefactorKinds = []string{
	KindQuickFix,
	KindExtractConstant, KindExtractFunction, KindExtractMethod, KindExtractToNewFile, KindExtractVariable,
	KindInlineCall, KindInlineVariable,
	KindAddTags, KindChangeQuote, KindEliminateDotImport, KindFillStruct, KindFillSwitch, KindInvertIf,
	KindJoinLines, KindMoveParamLeft, KindMoveParamRight, KindRemoveTags, KindRemoveUnusedParam, KindSplitLines,
	KindAddTest, KindExtractConstantAll, KindExtractVariableAll,
}

// ErrUnsafeRefactoring reports that a refactoring cannot be applied without
// risking a change of behavior or a build failure.
var ErrUnsafeRefactoring = errors.New("langfeat: refactoring is not safe here")

func unsafef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsafeRefactoring, fmt.Sprintf(format, args...))
}

// FileChange is the edits a refactoring makes to one file. Create marks a
// file that does not exist yet, whose single edit inserts its content.
type FileChange struct {
	File   string
	Create bool
	Edits  []Edit
	// Before is the content the edits' offsets refer to, which a caller
	// must find unchanged to apply them.
	Before []byte
}

// ActionDiagnostic is a diagnostic a quickfix may resolve: its start offset
// in the queried file and its message.
type ActionDiagnostic struct {
	Start, End int
	Message    string
}

// Workspace gives refactorings access to packages other than the queried
// one.
type Workspace interface {
	// Contains reports whether the package with the given import path
	// belongs to the workspace.
	Contains(pkgPath string) bool
	// Package returns the checked package with the given import path, which
	// must belong to the workspace.
	Package(ctx context.Context, pkgPath string) (*check.CheckedPackage, error)
	// Referrers returns the checked packages referring to the function
	// declared at offset in file, the declaring package included.
	Referrers(ctx context.Context, file string, offset int) ([]*check.CheckedPackage, error)
}

// ActionQuery asks for the refactorings available at a selection.
type ActionQuery struct {
	Package *check.CheckedPackage
	File    string
	// Start and End delimit the selection; they are equal for a cursor.
	Start, End int
	// Wants reports whether actions of a kind were requested.
	Wants func(kind string) bool
	// Automatic marks a request the editor made on its own, such as on
	// cursor motion.
	Automatic   bool
	Diagnostics []ActionDiagnostic
	// Workspace may be nil, which limits cross-package refactorings.
	Workspace Workspace
	// Context bounds the loading of other packages while listing; it may be
	// nil.
	Context context.Context
	// GoVersion is the language version of the file's module, such as
	// "go1.26"; "" if unknown.
	GoVersion string
	// ReadFile returns a file's content as the editor holds it, for files
	// outside the package; nil reads the disk.
	ReadFile func(filename string) ([]byte, error)
}

// Refactoring is one available code action whose edits are computed only
// when Apply is called.
type Refactoring struct {
	Title string
	Kind  string
	// Diagnostic is the index in ActionQuery.Diagnostics this action
	// fixes, or -1.
	Diagnostic int
	// CreatesFile marks an action whose edit writes a new file.
	CreatesFile bool

	apply func(context.Context) ([]FileChange, error)
}

// Apply computes the refactoring's edits. It returns an error wrapping
// ErrUnsafeRefactoring when no correct edit can be produced.
func (r *Refactoring) Apply(ctx context.Context) ([]FileChange, error) {
	return r.apply(ctx)
}

// actionContext is the state the refactoring producers share for one query.
type actionContext struct {
	q    ActionQuery
	cp   *check.CheckedPackage
	info *types.Info
	pkg  *types.Package
	fset *token.FileSet
	file *ast.File
	tf   *token.File
	text []byte

	start, end token.Pos
	// path holds the nodes enclosing [start, end), innermost first.
	path []ast.Node

	out []Refactoring
}

// Predeclared identifiers the refactorings spell.
const (
	identNil   = "nil"
	identTrue  = "true"
	identInit  = "init"
	identFalse = "false"
)

// enclosingPath returns the nodes around [start, end). A cursor just past an
// identifier counts as on it.
func enclosingPath(file *ast.File, start, end token.Pos) []ast.Node {
	path, _ := astutil.PathEnclosingInterval(file, start, end)
	if start != end || start <= file.FileStart {
		return path
	}
	if len(path) > 0 {
		if _, ok := path[0].(*ast.Ident); ok {
			return path
		}
	}
	before, _ := astutil.PathEnclosingInterval(file, start-1, start-1)
	if len(before) > 0 {
		if id, ok := before[0].(*ast.Ident); ok && id.End() == start {
			return before
		}
	}
	return path
}

// producers lists each refactoring producer with the kinds it can emit, in
// the order the actions are returned.
var producers = []struct {
	kinds []string
	run   func(*actionContext)
}{
	{[]string{KindQuickFix}, (*actionContext).quickFixes},
	{[]string{KindExtractFunction, KindExtractMethod}, (*actionContext).extractFunction},
	{[]string{KindExtractConstant, KindExtractVariable}, (*actionContext).extractVariable},
	{[]string{KindExtractConstantAll, KindExtractVariableAll}, (*actionContext).extractAll},
	{[]string{KindExtractToNewFile}, (*actionContext).extractToNewFile},
	{[]string{KindInlineCall}, (*actionContext).inlineCall},
	{[]string{KindInlineVariable}, (*actionContext).inlineVariable},
	{[]string{KindChangeQuote}, (*actionContext).changeQuote},
	{[]string{KindFillStruct}, (*actionContext).fillStruct},
	{[]string{KindFillSwitch}, (*actionContext).fillSwitch},
	{[]string{KindInvertIf}, (*actionContext).invertIf},
	{[]string{KindJoinLines, KindSplitLines}, (*actionContext).splitJoinLines},
	{[]string{KindMoveParamLeft, KindMoveParamRight}, (*actionContext).moveParam},
	{[]string{KindRemoveUnusedParam}, (*actionContext).removeUnusedParam},
	{[]string{KindEliminateDotImport}, (*actionContext).eliminateDotImport},
	{[]string{KindAddTags, KindRemoveTags}, (*actionContext).modifyTags},
	{[]string{KindAddTest}, (*actionContext).addTest},
}

// Refactorings returns the code actions available for q. It returns none for
// a generated file or a file with syntax errors.
func Refactorings(q *ActionQuery) ([]Refactoring, error) {
	file, tf, err := astFileByName(q.Package, q.File)
	if err != nil {
		return nil, err
	}
	text, ok := q.Package.FileText(q.File)
	if !ok {
		return nil, fmt.Errorf("langfeat: no content for %s", q.File)
	}
	start, err := posForOffset(tf, q.Start)
	if err != nil {
		return nil, err
	}
	end, err := posForOffset(tf, max(q.Start, q.End))
	if err != nil {
		return nil, err
	}
	// The check parsed the file already; only a package it did not read has
	// to be parsed again to tell.
	broken, known := q.Package.SyntaxError(q.File)
	if !known {
		broken = hasSyntaxErrors(q.File, text)
	}
	if ast.IsGenerated(file) || broken {
		return nil, nil
	}
	path := enclosingPath(file, start, end)
	c := &actionContext{
		q: *q, cp: q.Package, info: q.Package.Info(), pkg: q.Package.Package(), fset: q.Package.FileSet(),
		file: file, tf: tf, text: text, start: start, end: end, path: path,
	}
	for _, p := range producers {
		if slices.ContainsFunc(p.kinds, q.Wants) {
			p.run(c)
		}
	}
	return c.out, nil
}

func hasSyntaxErrors(file string, text []byte) bool {
	_, err := parser.ParseFile(token.NewFileSet(), file, text, parser.SkipObjectResolution)
	return err != nil
}

// add offers an action if its kind was requested.
func (c *actionContext) add(kind, title string, apply func(context.Context) ([]FileChange, error)) {
	c.addFix(kind, title, -1, apply)
}

// addCreating is add for an action that may write a new file.
func (c *actionContext) addCreating(kind, title string, creates bool, apply func(context.Context) ([]FileChange, error)) {
	if c.q.Wants(kind) {
		c.out = append(c.out, Refactoring{Title: title, Kind: kind, Diagnostic: -1, CreatesFile: creates, apply: apply})
	}
}

func (c *actionContext) addFix(kind, title string, diagnostic int, apply func(context.Context) ([]FileChange, error)) {
	if c.q.Wants(kind) {
		c.out = append(c.out, Refactoring{Title: title, Kind: kind, Diagnostic: diagnostic, apply: apply})
	}
}

func (c *actionContext) off(pos token.Pos) int { return c.tf.Offset(pos) }

// src returns the source text of n.
func (c *actionContext) src(n ast.Node) string { return c.slice(n.Pos(), n.End()) }

func (c *actionContext) slice(from, to token.Pos) string {
	return string(c.text[c.off(from):c.off(to)])
}

// edit replaces [from, to) with text.
func (c *actionContext) edit(from, to token.Pos, text string) Edit {
	return Edit{Range: rangeOf(c.tf, from, to), NewText: text}
}

// change turns edits to the queried file into the action's result.
func (c *actionContext) change(edits ...Edit) ([]FileChange, error) {
	out, err := rewriteSource(c.q.File, c.text, edits)
	if err != nil {
		return nil, err
	}
	return []FileChange{{File: c.q.File, Edits: out, Before: c.text}}, nil
}

// lineIndent returns the leading whitespace of the line holding pos.
func (c *actionContext) lineIndent(pos token.Pos) string {
	return indentAt(c.text, c.off(pos))
}

func indentAt(text []byte, offset int) string {
	start := bytes.LastIndexByte(text[:offset], '\n') + 1
	end := start
	for end < len(text) && (text[end] == ' ' || text[end] == '\t') {
		end++
	}
	return string(text[start:end])
}

// splice applies non-overlapping edits to text.
func splice(text []byte, edits []Edit) ([]byte, error) {
	sorted := slices.Clone(edits)
	slices.SortStableFunc(sorted, func(a, b Edit) int {
		if a.Range.StartOffset != b.Range.StartOffset {
			return a.Range.StartOffset - b.Range.StartOffset
		}
		return a.Range.EndOffset - b.Range.EndOffset
	})
	var out []byte
	last := 0
	for _, e := range sorted {
		if e.Range.StartOffset < last || e.Range.EndOffset > len(text) {
			return nil, unsafef("overlapping edits")
		}
		out = append(out, text[last:e.Range.StartOffset]...)
		out = append(out, e.NewText...)
		last = e.Range.EndOffset
	}
	return append(out, text[last:]...), nil
}

// rewriteSource applies edits to text and returns the line-level edits that
// produce the result, gofmt'ed if text was. It fails rather than return
// source that no longer parses.
func rewriteSource(file string, text []byte, edits []Edit) ([]Edit, error) {
	out, err := splice(text, edits)
	if err != nil {
		return nil, err
	}
	if hasSyntaxErrors(file, out) {
		return nil, unsafef("the edit would not parse")
	}
	if formatted, err := format.Source(text); err == nil && bytes.Equal(formatted, text) {
		if formatted, err := format.Source(out); err == nil {
			out = formatted
		}
	}
	var res []Edit
	for _, e := range diff.Lines(text, out) {
		res = append(res, Edit{Range: Range{StartOffset: e.Start, EndOffset: e.End}, NewText: e.New})
	}
	return res, nil
}

// scopeAt returns the innermost scope enclosing pos.
func (c *actionContext) scopeAt(pos token.Pos) *types.Scope {
	if fs := c.info.Scopes[c.file]; fs != nil {
		if s := fs.Innermost(pos); s != nil {
			return s
		}
		return fs
	}
	return c.pkg.Scope()
}

// lookup returns what name denotes at pos.
func (c *actionContext) lookup(name string, pos token.Pos) types.Object {
	_, obj := c.scopeAt(pos).LookupParent(name, pos)
	return obj
}

// enclosing returns the innermost node of type N on path.
func enclosing[N ast.Node](path []ast.Node) (N, int) {
	for i, n := range path {
		if m, ok := n.(N); ok {
			return m, i
		}
	}
	var zero N
	return zero, -1
}

// namesIn returns every identifier spelled within n.
func namesIn(n ast.Node) map[string]bool {
	names := make(map[string]bool)
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			names[id.Name] = true
		}
		return true
	})
	return names
}

// importSet qualifies types as they must be written in one file, recording
// the imports that writing them needs.
type importSet struct {
	file  *ast.File
	info  *types.Info
	pkg   *types.Package
	added []importSpecText
}

type importSpecText struct{ name, path, local string }

func (c *actionContext) imports() *importSet {
	return &importSet{file: c.file, info: c.info, pkg: c.pkg}
}

func (s *importSet) qualify(p *types.Package) string {
	if p == nil || p == s.pkg || p.Path() == s.pkg.Path() {
		return ""
	}
	return s.local(p.Path(), p.Name())
}

// local returns the name under which the package at path is referred to in
// the file, importing it if needed.
func (s *importSet) local(path, pkgName string) string {
	for _, spec := range s.file.Imports {
		pn := s.info.PkgNameOf(spec)
		if pn == nil || pn.Imported().Path() != path || pn.Name() == "_" {
			continue
		}
		if pn.Name() == "." {
			return ""
		}
		return pn.Name()
	}
	for _, a := range s.added {
		if a.path == path {
			return a.local
		}
	}
	taken := namesIn(s.file)
	for _, name := range s.pkg.Scope().Names() {
		taken[name] = true
	}
	for _, a := range s.added {
		taken[a.local] = true
	}
	local := pkgName
	for i := 2; s.declares(local); i++ {
		local = fmt.Sprintf("%s%d", pkgName, i)
	}
	spec := importSpecText{path: path, local: local}
	if local != assumedPackageName(path) {
		spec.name = local
	}
	s.added = append(s.added, spec)
	return local
}

// declares reports whether name is already bound at file or package level.
func (s *importSet) declares(name string) bool {
	if s.pkg.Scope().Lookup(name) != nil {
		return true
	}
	if fs := s.info.Scopes[s.file]; fs != nil && fs.Lookup(name) != nil {
		return true
	}
	return slices.ContainsFunc(s.added, func(a importSpecText) bool { return a.local == name })
}

// usedBy returns s reduced to the added imports that text refers to.
func (s *importSet) usedBy(text string) *importSet {
	out := *s
	out.added = slices.DeleteFunc(slices.Clone(s.added), func(a importSpecText) bool { return !qualifies(text, a.local) })
	return &out
}

// qualifies reports whether text selects something from the name local.
func qualifies(text, local string) bool {
	for rest, qualifier := text, local+"."; ; {
		i := strings.Index(rest, qualifier)
		if i < 0 {
			return false
		}
		before, _ := utf8.DecodeLastRuneInString(rest[:i])
		if i == 0 || before != '.' && before != '_' && !unicode.IsLetter(before) && !unicode.IsDigit(before) {
			return true
		}
		rest = rest[i+len(qualifier):]
	}
}

// edits returns the edits adding the recorded imports to the file.
func (s *importSet) edits(tf *token.File, text []byte) []Edit {
	if len(s.added) == 0 {
		return nil
	}
	specs := make([]string, len(s.added))
	for i, a := range s.added {
		specs[i] = strings.TrimSpace(fmt.Sprintf("%s %q", a.name, a.path))
	}
	var last *ast.GenDecl
	for _, d := range s.file.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			last = gd
		}
	}
	at := func(pos token.Pos, end token.Pos, text string) []Edit {
		return []Edit{{Range: rangeOf(tf, pos, end), NewText: text}}
	}
	switch {
	case last == nil:
		block := "\n\nimport " + specs[0]
		if len(specs) > 1 {
			block = "\n\nimport (\n\t" + strings.Join(specs, "\n\t") + "\n)"
		}
		return at(s.file.Name.End(), s.file.Name.End(), block)
	case last.Lparen.IsValid():
		add := "\t" + strings.Join(specs, "\n\t") + "\n"
		if tf.Line(last.Lparen) == tf.Line(last.Rparen) {
			add = "\n" + add
		}
		return at(last.Rparen, last.Rparen, add)
	default:
		spec := last.Specs[0]
		old := string(text[tf.Offset(spec.Pos()):tf.Offset(spec.End())])
		return at(last.Pos(), last.End(), "import (\n\t"+old+"\n\t"+strings.Join(specs, "\n\t")+"\n)")
	}
}

// typeString spells t as it can be written in the file, or fails if it
// cannot be named there.
func (s *importSet) typeString(t types.Type) (string, error) {
	if !s.nameable(t, map[types.Type]bool{}) {
		return "", unsafef("type %s cannot be written in this package", t)
	}
	return types.TypeString(t, s.qualify), nil
}

// nameable reports whether every type name t mentions can be referred to
// from the file's package.
func (s *importSet) nameable(t types.Type, seen map[types.Type]bool) bool {
	if seen[t] {
		return true
	}
	seen[t] = true
	if m, ok := t.(*types.Map); ok && !s.nameable(m.Key(), seen) {
		return false
	}
	if e, ok := t.(interface{ Elem() types.Type }); ok {
		return s.nameable(e.Elem(), seen)
	}
	switch t := t.(type) {
	case *types.Basic:
		return t.Kind() != types.Invalid
	case *types.Signature:
		return s.nameableTuple(t.Params(), seen) && s.nameableTuple(t.Results(), seen)
	case *types.Struct:
		return s.nameableFields(t, seen)
	case *types.Interface:
		return s.nameableInterface(t, seen)
	case *types.Named:
		return s.nameableObject(t.Obj()) && s.nameableList(t.TypeArgs(), seen)
	case *types.Alias:
		return s.nameableObject(t.Obj()) && s.nameableList(t.TypeArgs(), seen)
	}
	return true
}

func (s *importSet) nameableFields(t *types.Struct, seen map[types.Type]bool) bool {
	for f := range t.Fields() {
		if !f.Exported() && f.Pkg() != nil && f.Pkg().Path() != s.pkg.Path() || !s.nameable(f.Type(), seen) {
			return false
		}
	}
	return true
}

// nameableInterface reports whether an interface literal means the same when
// written here: an unexported method belongs to the package that wrote it.
func (s *importSet) nameableInterface(t *types.Interface, seen map[types.Type]bool) bool {
	for m := range t.ExplicitMethods() {
		if !m.Exported() && m.Pkg() != nil && m.Pkg().Path() != s.pkg.Path() || !s.nameable(m.Type(), seen) {
			return false
		}
	}
	for e := range t.EmbeddedTypes() {
		if !s.nameable(e, seen) {
			return false
		}
	}
	return true
}

func (s *importSet) nameableTuple(t *types.Tuple, seen map[types.Type]bool) bool {
	for v := range t.Variables() {
		if !s.nameable(v.Type(), seen) {
			return false
		}
	}
	return true
}

func (s *importSet) nameableList(l *types.TypeList, seen map[types.Type]bool) bool {
	for t := range l.Types() {
		if !s.nameable(t, seen) {
			return false
		}
	}
	return true
}

func (s *importSet) nameableObject(obj *types.TypeName) bool {
	p := obj.Pkg()
	if p == nil || p.Path() == s.pkg.Path() {
		return true
	}
	return obj.Exported() && obj.Parent() == p.Scope() && importable(s.pkg.Path(), p.Path())
}

// importable reports whether the package at from may import the one at path,
// honoring the internal directory rule.
func importable(from, path string) bool {
	i := strings.LastIndex("/"+path+"/", "/internal/")
	if i < 0 {
		return true
	}
	root := strings.TrimSuffix(path[:i], "/")
	if root == "" {
		// A path without a dot in its first element is the standard library's.
		fromHost, _, _ := strings.Cut(from, "/")
		pathHost, _, _ := strings.Cut(path, "/")
		return strings.Contains(fromHost, ".") == strings.Contains(pathHost, ".")
	}
	return from == root || strings.HasPrefix(from, root+"/")
}

// zeroValue spells the zero value of t.
func (s *importSet) zeroValue(t types.Type) (string, error) {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return identFalse, nil
		case u.Info()&types.IsNumeric != 0:
			return "0", nil
		case u.Info()&types.IsString != 0:
			return `""`, nil
		case u.Kind() == types.Invalid:
			return "", unsafef("invalid type")
		}
		return identNil, nil
	case *types.Struct, *types.Array:
		if _, ok := t.(*types.TypeParam); !ok {
			name, err := s.typeString(t)
			return name + "{}", err
		}
	}
	if _, ok := t.(*types.TypeParam); ok {
		name, err := s.typeString(t)
		return "*new(" + name + ")", err
	}
	return identNil, nil
}
