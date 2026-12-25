package langfeat

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"go/version"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// addTest offers a table-driven test of the function around the selection, in
// the _test.go file beside it.
func (c *actionContext) addTest() {
	if strings.HasSuffix(c.q.File, "_test.go") {
		return
	}
	decl, _ := enclosing[*ast.FuncDecl](c.path)
	if decl == nil || decl.Name.Name == "_" || decl.Recv == nil && decl.Name.Name == identInit {
		return
	}
	target, ok := c.testTarget(decl)
	if !ok {
		return
	}
	title := "Add test for " + decl.Name.Name
	c.addCreating(KindAddTest, title, !target.exists, func(context.Context) ([]FileChange, error) {
		return c.writeTest(&target)
	})
}

// testTarget is a function to be tested and the file its test goes into.
type testTarget struct {
	fn *types.Func
	// recv is the receiver's type, nil for a function.
	recv     *types.Named
	recvName string

	path string
	// exists reports whether the test file does, with text its content and
	// file and tf its syntax, nil if it is blank.
	exists bool
	text   []byte
	file   *ast.File
	tf     *token.File
	// pkg is the package the test file belongs to: the function's, or its
	// external test package.
	pkg *types.Package
}

func (t *testTarget) external(c *actionContext) bool { return t.pkg != c.pkg }

// ellipsis marks a variadic parameter or argument.
const ellipsis = "..."

// testTarget returns what testing decl takes; ok is false if no test that
// builds can be written.
func (c *actionContext) testTarget(decl *ast.FuncDecl) (testTarget, bool) {
	none := testTarget{}
	fn, ok := c.info.Defs[decl.Name].(*types.Func)
	if !ok {
		return none, false
	}
	sig := fn.Signature()
	// A test would have to pick the type arguments.
	if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
		return none, false
	}
	t := testTarget{fn: fn, path: strings.TrimSuffix(c.q.File, ".go") + "_test.go", pkg: c.pkg}
	if recv := sig.Recv(); recv != nil {
		if t.recv = namedType(recv.Type()); t.recv == nil {
			return none, false
		}
		if names := decl.Recv.List[0].Names; len(names) > 0 && names[0].Name != "_" {
			t.recvName = names[0].Name
		}
	}

	if !c.placeTest(&t) {
		return none, false
	}
	ok = c.testableFrom(&t, t.pkg)
	return t, ok
}

// placeTest reads t's test file and settles which package the test is in.
func (c *actionContext) placeTest(t *testTarget) bool {
	text, err := c.readFile(t.path)
	switch {
	case err == nil:
		t.exists, t.text = true, text
	case !errors.Is(err, fs.ErrNotExist):
		return false
	}
	outside := types.NewPackage(c.pkg.Path()+"_test", c.pkg.Name()+"_test")
	if len(bytes.TrimSpace(t.text)) == 0 {
		// A program cannot be imported; anything else is tested from
		// outside when the function can be reached from there.
		if c.pkg.Name() != "main" && c.testableFrom(t, outside) {
			t.pkg = outside
		}
		return true
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, t.path, t.text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return false
	}
	t.file, t.tf = file, fset.File(file.FileStart)
	switch file.Name.Name {
	case c.pkg.Name():
	case outside.Name():
		t.pkg = outside
	default:
		return false
	}
	return true
}

// testableFrom reports whether a test in pkg can call t's function and spell
// the types of its parameters and results.
func (c *actionContext) testableFrom(t *testTarget, pkg *types.Package) bool {
	if pkg != c.pkg && (!t.fn.Exported() || t.recv != nil && !t.recv.Obj().Exported()) {
		return false
	}
	sig := t.fn.Signature()
	s := &importSet{pkg: pkg}
	seen := map[types.Type]bool{}
	return s.nameableTuple(sig.Params(), seen) && s.nameableTuple(sig.Results(), seen)
}

// namedType returns the named type t is or points to, nil if none.
func namedType(t types.Type) *types.Named {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, _ := t.(*types.Named)
	return n
}

func (c *actionContext) readFile(name string) ([]byte, error) {
	if c.q.ReadFile != nil {
		return c.q.ReadFile(name)
	}
	return os.ReadFile(filepath.Clean(name))
}

// testImports names packages as one test file does, recording the imports it
// lacks.
type testImports struct {
	// file is the test file, nil if it has no syntax yet; source is the
	// file of the function under test.
	file, source *ast.File
	taken        map[string]bool
	used         map[string]string // path to local name
	added        []importSpecText
}

// local returns the name the test file refers to the package at path by,
// "" for a dot import.
func (s *testImports) local(path, pkgName string) string {
	if local, ok := s.used[path]; ok {
		return local
	}
	if name, ok := importName(s.file, path); ok {
		local := cmp.Or(name, pkgName)
		if local == "." {
			local = ""
		}
		s.used[path] = local
		return local
	}
	// The source file's alias is the one the reader knows.
	preferred := pkgName
	if name, ok := importName(s.source, path); ok && name != "" && name != "." {
		preferred = name
	}
	local := freshName(s.taken, preferred)
	spec := importSpecText{path: path, local: local}
	if local != assumedPackageName(path) {
		spec.name = local
	}
	s.added = append(s.added, spec)
	s.used[path] = local
	return local
}

// importName returns the name file's import of path declares, "" if it
// declares none. Blank imports do not count.
func importName(file *ast.File, path string) (string, bool) {
	if file == nil {
		return "", false
	}
	for _, spec := range file.Imports {
		if p, err := strconv.Unquote(spec.Path.Value); err != nil || p != path {
			continue
		}
		if spec.Name == nil {
			return "", true
		}
		if spec.Name.Name != "_" {
			return spec.Name.Name, true
		}
	}
	return "", false
}

// freshName returns name, numbered if taken, and takes it.
func freshName(taken map[string]bool, name string) string {
	out := name
	for i := 2; taken[out]; i++ {
		out = name + strconv.Itoa(i)
	}
	taken[out] = true
	return out
}

// testField is a field of the test case struct.
type testField struct{ name, typ string }

// testWriter writes one test function.
type testWriter struct {
	c       *actionContext
	t       *testTarget
	imports *testImports

	// fields holds the names of the case struct's fields, vars those of the
	// variables and of what the body refers to.
	fields, vars map[string]bool
}

func (w *testWriter) qualify(p *types.Package) string {
	if p.Path() == w.t.pkg.Path() {
		return ""
	}
	return w.imports.local(p.Path(), p.Name())
}

func (w *testWriter) typeString(t types.Type) string { return types.TypeString(t, w.qualify) }

// reference returns how the test refers to obj, a function or type of the
// package under test.
func (w *testWriter) reference(obj types.Object) string {
	if q := w.qualify(obj.Pkg()); q != "" {
		return q + "." + obj.Name()
	}
	return obj.Name()
}

// reserve keeps variables from hiding the identifiers expr refers to.
func (w *testWriter) reserve(expr string) {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", fset.Base(), len(expr)), []byte(expr), nil, 0)
	for _, tok, lit := s.Scan(); tok != token.EOF; _, tok, lit = s.Scan() {
		if tok == token.IDENT {
			w.vars[lit] = true
		}
	}
}

// testParam is one argument of a call the test makes.
type testParam struct {
	// field is set for a parameter the test case supplies; value is the
	// expression passed otherwise.
	field, value string
	spread       bool
	// context marks an argument taken from the test itself.
	context bool
}

// params plans the arguments of sig and the fields that supply them.
func (w *testWriter) params(sig *types.Signature) ([]testParam, []testField) {
	var args []testParam
	var fields []testField
	params := sig.Params()
	for i := range params.Len() {
		v := params.At(i)
		spread := sig.Variadic() && i == params.Len()-1
		switch {
		case i == 0 && isContext(v.Type()):
			args = append(args, testParam{context: true})
		case v.Name() == "" || v.Name() == "_":
			if !spread {
				value := w.zero(v.Type())
				w.reserve(value)
				args = append(args, testParam{value: value})
			}
		default:
			f := testField{name: freshName(w.fields, v.Name()), typ: w.typeString(v.Type())}
			w.reserve(f.typ)
			fields = append(fields, f)
			args = append(args, testParam{field: f.name, spread: spread})
		}
	}
	return args, fields
}

func (w *testWriter) zero(t types.Type) string {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return identFalse
		case u.Info()&types.IsNumeric != 0:
			return "0"
		case u.Info()&types.IsString != 0:
			return `""`
		}
	case *types.Struct, *types.Array:
		return w.typeString(t) + "{}"
	}
	return identNil
}

func isContext(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "context" && n.Obj().Name() == "Context"
}

// constructor returns the function of the package that best builds recv for
// the test, nil if none does: NewT, then New, then the first by name.
func (w *testWriter) constructor(recv *types.Named) *types.Func {
	scope := w.c.pkg.Scope()
	name := recv.Obj().Name()
	first, size := utf8.DecodeRuneInString(name)
	upper := string(unicode.ToUpper(first)) + name[size:]
	rank := func(fn *types.Func) int {
		switch fn.Name() {
		case "New" + upper, "new" + upper:
			return 0
		case "New", "new":
			return 1
		}
		return 2
	}
	var best *types.Func
	for _, n := range scope.Names() {
		fn, ok := scope.Lookup(n).(*types.Func)
		if ok && w.constructs(fn, recv) && (best == nil || rank(fn) < rank(best)) {
			best = fn
		}
	}
	return best
}

// constructs reports whether the test can call fn to obtain a recv.
func (w *testWriter) constructs(fn *types.Func, recv *types.Named) bool {
	sig := fn.Signature()
	res := sig.Results()
	if sig.TypeParams().Len() > 0 || res.Len() == 0 || res.Len() > 2 || res.Len() == 2 && !isError(res.At(1).Type()) {
		return false
	}
	if n := namedType(res.At(0).Type()); n == nil || !types.Identical(n, recv) {
		return false
	}
	if w.t.external(w.c) && !fn.Exported() || strings.HasSuffix(w.c.fset.Position(fn.Pos()).Filename, "_test.go") {
		return false
	}
	return (&importSet{pkg: w.t.pkg}).nameableTuple(sig.Params(), map[types.Type]bool{})
}

func isError(t types.Type) bool { return types.Identical(t, types.Universe.Lookup("error").Type()) }

// testNames returns the names a new test function must avoid.
func (c *actionContext) testNames(t *testTarget) map[string]bool {
	names := map[string]bool{}
	collect := func(content []byte) {
		// A file that does not parse still yields the declarations before
		// its error.
		file, _ := parser.ParseFile(token.NewFileSet(), "", content, parser.SkipObjectResolution)
		if file == nil {
			return
		}
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
				names[fn.Name.Name] = true
			}
		}
	}
	collect(t.text)
	dir := filepath.Dir(c.q.File)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return names
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") {
			if content, err := c.readFile(filepath.Join(dir, e.Name())); err == nil {
				collect(content)
			}
		}
	}
	if !t.external(c) {
		for _, n := range c.pkg.Scope().Names() {
			names[n] = true
		}
	}
	return names
}

// testName returns the name of the test of t's function, as go test and
// gopls spell it.
func testName(t *testTarget) string {
	name := t.fn.Name()
	if t.recv != nil {
		name = t.recv.Obj().Name() + "_" + name
	}
	if first, _ := utf8.DecodeRuneInString(name); unicode.IsUpper(first) {
		return "Test" + name
	}
	return "Test_" + name
}

// writeTest returns the change that adds the test of t's function.
func (c *actionContext) writeTest(t *testTarget) ([]FileChange, error) {
	w := &testWriter{
		c: c, t: t,
		imports: &testImports{file: t.file, source: c.file, taken: map[string]bool{}, used: map[string]string{}},
		fields:  map[string]bool{"name": true},
		vars:    map[string]bool{},
	}
	if !t.external(c) {
		for _, n := range c.pkg.Scope().Names() {
			w.imports.taken[n] = true
		}
	}
	if t.file != nil {
		for _, spec := range t.file.Imports {
			if spec.Name != nil {
				w.imports.taken[spec.Name.Name] = true
			}
		}
	}
	text, err := format.Source([]byte(w.function(freshName(c.testNames(t), testName(t)))))
	if err != nil {
		return nil, unsafef("the generated test does not parse: %v", err)
	}
	if t.file == nil {
		return c.newTestFile(t, w.imports.added, text)
	}
	edits := (&importSet{file: t.file, added: w.imports.added}).edits(t.tf, t.text)
	sep := "\n"
	if !bytes.HasSuffix(t.text, []byte("\n")) {
		sep = "\n\n"
	}
	end := len(t.text)
	edits = append(edits, Edit{Range: Range{StartOffset: end, EndOffset: end}, NewText: sep + string(text)})
	out, err := rewriteSource(t.path, t.text, edits)
	if err != nil {
		return nil, err
	}
	return []FileChange{{File: t.path, Edits: out, Before: t.text}}, nil
}

// function returns the source of the test function called name, recording
// the imports it needs.
func (w *testWriter) function(name string) string {
	sig := w.t.fn.Signature()
	testing := w.imports.local("testing", "testing")
	w.vars[testing] = true

	wants, hasErr := w.results(sig.Results())

	var callee, recvType, ctorName string
	var ctor *types.Func
	var ctorArgs []testParam
	var ctorFields []testField
	if w.t.recv != nil {
		recvType = w.reference(w.t.recv.Obj())
		w.reserve(recvType)
		if ctor = w.constructor(w.t.recv); ctor != nil {
			ctorName = w.reference(ctor)
			w.reserve(ctorName)
			ctorArgs, ctorFields = w.params(ctor.Signature())
		}
	} else {
		callee = w.reference(w.t.fn)
		w.reserve(callee)
	}
	args, fields := w.params(sig)

	// Every identifier the body refers to is known now.
	for _, local := range w.imports.used {
		w.vars[local] = true
	}
	tv := freshName(w.vars, "t")
	tests := freshName(w.vars, "tests")
	tt := freshName(w.vars, "tt")
	call := func(fn string, params []testParam) string {
		out := make([]string, len(params))
		for i, p := range params {
			switch {
			case p.context:
				out[i] = w.context(tv)
			case p.field != "":
				out[i] = tt + "." + p.field
			default:
				out[i] = p.value
			}
			if p.spread {
				out[i] += ellipsis
			}
		}
		return fn + "(" + strings.Join(out, ", ") + ")"
	}

	var setup string
	if w.t.recv != nil {
		var recv string
		recv, setup = w.receiver(ctor, recvType, tv, func() string { return call(ctorName, ctorArgs) })
		callee = recv + "." + w.t.fn.Name()
	}

	var got []string
	for range wants {
		got = append(got, freshName(w.vars, "got"))
	}
	outs := got
	var gotErr string
	if hasErr {
		gotErr = freshName(w.vars, "gotErr")
		outs = append(slices.Clone(got), gotErr)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "func %s(%s *%s.T) {\n%s := []struct {\n", name, tv, testing, tests)
	writeCaseFields(&b, ctorFields, fields, wants, hasErr)
	fmt.Fprintf(&b, "}{\n// TODO: Add test cases.\n}\nfor _, %s := range %s {\n", tt, tests)
	fmt.Fprintf(&b, "%s.Run(%s.name, func(%s *%s.T) {\n", tv, tt, tv, testing)
	b.WriteString(setup)
	if len(outs) > 0 {
		b.WriteString(strings.Join(outs, ", ") + " := ")
	}
	b.WriteString(call(callee, args) + "\n")
	w.checks(&b, tv, tt, gotErr, got, wants)
	b.WriteString("})\n}\n}\n")
	return b.String()
}

// results returns the fields holding the values the call is expected to
// return, and whether a final error result is checked apart. They claim
// their names first, so that "want" and "wantErr" mean the same in every
// test.
func (w *testWriter) results(results *types.Tuple) (wants []testField, hasErr bool) {
	values := results.Len()
	if values > 0 && isError(results.At(values-1).Type()) {
		values, hasErr = values-1, true
	}
	for i := range values {
		f := testField{name: freshName(w.fields, "want"), typ: w.typeString(results.At(i).Type())}
		w.reserve(f.typ)
		wants = append(wants, f)
	}
	if hasErr {
		w.fields["wantErr"] = true
	}
	return wants, hasErr
}

// writeCaseFields writes the fields of the test case struct.
func writeCaseFields(b *strings.Builder, ctor, params, wants []testField, hasErr bool) {
	b.WriteString("name string // description of this test case\n")
	write := func(comment string, fields []testField) {
		if len(fields) == 0 {
			return
		}
		b.WriteString(comment)
		for _, f := range fields {
			fmt.Fprintf(b, "%s %s\n", f.name, f.typ)
		}
	}
	write("// Named input parameters for receiver constructor.\n", ctor)
	write("// Named input parameters for target function.\n", params)
	write("", wants)
	if hasErr {
		b.WriteString("wantErr bool\n")
	}
}

// receiver returns the variable the method is called on and the statements
// declaring it; construct spells the call to ctor, if there is one.
func (w *testWriter) receiver(ctor *types.Func, recvType, tv string, construct func() string) (name, setup string) {
	name = w.t.recvName
	if name == "" {
		first, _ := utf8.DecodeRuneInString(w.t.recv.Obj().Name())
		name = string(unicode.ToLower(first))
	}
	if w.vars[name] {
		name = "r"
	}
	name = freshName(w.vars, name)
	switch {
	case ctor == nil:
		setup = fmt.Sprintf("// TODO: construct the receiver type.\nvar %s %s\n", name, recvType)
	case ctor.Signature().Results().Len() == 2:
		err := freshName(w.vars, "err")
		setup = fmt.Sprintf("%s, %s := %s\nif %s != nil {\n%s.Fatalf(\"could not construct receiver type: %%v\", %s)\n}\n",
			name, err, construct(), err, tv, err)
	default:
		setup = fmt.Sprintf("%s := %s\n", name, construct())
	}
	return name, setup
}

// checks writes the statements judging what the call returned: gotErr is ""
// for a function returning no error.
func (w *testWriter) checks(b *strings.Builder, tv, tt, gotErr string, got []string, wants []testField) {
	what := w.t.fn.Name()
	if gotErr != "" {
		fmt.Fprintf(b, "if %s != nil {\nif !%s.wantErr {\n%s.Errorf(\"%s() failed: %%v\", %s)\n}\nreturn\n}\n", gotErr, tt, tv, what, gotErr)
		fmt.Fprintf(b, "if %s.wantErr {\n%s.Fatal(\"%s() succeeded unexpectedly\")\n}\n", tt, tv, what)
	}
	for i, want := range wants {
		if i == 0 {
			fmt.Fprintf(b, "// TODO: update the condition below to compare %s with %s.%s.\n", got[0], tt, want.name)
		}
		fmt.Fprintf(b, "if true {\n%s.Errorf(\"%s() = %%v, want %%v\", %s, %s.%s)\n}\n", tv, what, got[i], tt, want.name)
	}
}

// context returns the context the test passes; tv is its testing.T.
func (w *testWriter) context(tv string) string {
	// A build constraint of the file overrides the module's version.
	v := cmp.Or(w.c.file.GoVersion, w.c.q.GoVersion)
	if version.IsValid(v) && version.Compare(v, "go1.24") >= 0 {
		return tv + ".Context()"
	}
	if local := w.imports.local("context", "context"); local != "" {
		return local + ".Background()"
	}
	return "Background()"
}

// newTestFile returns the change that writes the test function into a test
// file with no syntax yet.
func (c *actionContext) newTestFile(t *testTarget, imports []importSpecText, function []byte) ([]FileChange, error) {
	var b bytes.Buffer
	b.WriteString(c.fileHeader())
	fmt.Fprintf(&b, "package %s\n\n", t.pkg.Name())
	specs := slices.Clone(imports)
	slices.SortFunc(specs, func(a, b importSpecText) int { return strings.Compare(a.path, b.path) })
	lines := make([]string, len(specs))
	for i, s := range specs {
		lines[i] = strings.TrimSpace(fmt.Sprintf("%s %q", s.name, s.path))
	}
	if len(lines) == 1 {
		fmt.Fprintf(&b, "import %s\n\n", lines[0])
	} else {
		fmt.Fprintf(&b, "import (\n\t%s\n)\n\n", strings.Join(lines, "\n\t"))
	}
	b.Write(function)
	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, unsafef("the generated file does not parse: %v", err)
	}
	change := FileChange{File: t.path, Create: !t.exists, Before: t.text}
	change.Edits = []Edit{{Range: Range{EndOffset: len(t.text)}, NewText: string(out)}}
	return []FileChange{change}, nil
}

// fileHeader returns the copyright notice and build constraint of the source
// file, which a file written beside it shares.
func (c *actionContext) fileHeader() string {
	var notice, constraint []string
	for i, group := range c.file.Comments {
		if group.Pos() >= c.file.Package {
			break
		}
		var other []string
		for _, comment := range group.List {
			if strings.HasPrefix(comment.Text, "//go:build ") || strings.HasPrefix(comment.Text, "// +build ") {
				constraint = append(constraint, comment.Text)
			} else {
				other = append(other, comment.Text)
			}
		}
		text := strings.ToLower(group.Text())
		isDoc := group == c.file.Doc && strings.HasPrefix(text, "package ")
		if i == 0 && !isDoc && (strings.Contains(text, "copyright") || strings.Contains(text, "spdx-license")) {
			notice = other
		}
	}
	var out string
	for _, block := range [][]string{notice, constraint} {
		if len(block) > 0 {
			out += strings.Join(block, "\n") + "\n\n"
		}
	}
	return out
}
