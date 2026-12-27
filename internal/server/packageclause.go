package server

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/check"
)

const (
	// docPackage files are ignored by the go command.
	docPackage = "documentation"
	// mismatchedCode is go/types' code for a file of another package.
	mismatchedCode = "MismatchedPkgName"
	// foundPackages starts what the go command says of a directory with files
	// of several packages.
	foundPackages = "found packages "
)

// packageClause is the package clause of one Go file.
type packageClause struct {
	file string // base name
	name string // as written
	// base is name without the "_test" of an external test file, which is
	// what the files of a directory must agree on.
	base string
	// at is where the package keyword is.
	at protocol.Range
}

// packageClauseDiagnostics reports, on the open file at path, a directory
// whose files do not name one package, and remembers what it said.
func (s *Server) packageClauseDiagnostics(path string) []protocol.Diagnostic {
	out := s.disagreement(path)
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	if len(out) == 0 {
		delete(s.modules.clauses, path)
		return nil
	}
	if s.modules.clauses == nil {
		s.modules.clauses = make(map[string]string)
	}
	s.modules.clauses[path] = fmt.Sprint(out)
	return out
}

func (s *Server) disagreement(path string) []protocol.Diagnostic {
	ws := s.workspace()
	if ws == nil || s.overlay == nil || !strings.HasSuffix(path, ".go") || !s.overlay.IsOpen(path) {
		return nil
	}
	dir := filepath.Dir(path)
	// Only a directory the workspace was loaded with: a testdata directory
	// may well hold files of many packages.
	node, ok := ws.snap.Package(ws.snap.PackageOfDir(dir))
	if !ok || !s.mayDisagree(dir, node.Name, node.Errors) {
		return nil
	}
	return clauseDiagnostics(path, s.packageClauses(ws, dir))
}

// clauseDiagnostics is [clauseFindings] in its LSP form.
func clauseDiagnostics(path string, clauses []packageClause) []protocol.Diagnostic {
	found := clauseFindings(path, clauses)
	out := make([]protocol.Diagnostic, len(found))
	for i := range found {
		out[i] = protocolDiagnostic(&found[i])
	}
	return out
}

// clauseFindings is what is said about the file at path of a directory with
// these clauses, open or not: what the go command says on every file, and on a
// file disagreeing with the first what type checking says.
func clauseFindings(path string, clauses []packageClause) []check.Diag {
	i := slices.IndexFunc(clauses, func(c packageClause) bool { return c.file == filepath.Base(path) })
	if i < 0 {
		return nil
	}
	first := clauses[0]
	other := slices.IndexFunc(clauses, func(c packageClause) bool { return c.base != first.base })
	if other < 0 {
		return nil
	}
	out := []check.Diag{{
		File:     path,
		Severity: check.SeverityError,
		Source:   check.SourceGoList,
		Message: fmt.Sprintf("%s%s (%s) and %s (%s) in %s", foundPackages,
			first.base, first.file, clauses[other].base, clauses[other].file, filepath.Dir(path)),
	}}
	if c := clauses[i]; c.base != first.base {
		out = append(out, check.Diag{
			File:      path,
			StartLine: c.at.Start.Line,
			StartCol:  c.at.Start.Character,
			EndLine:   c.at.End.Line,
			EndCol:    c.at.End.Character,
			Severity:  check.SeverityError,
			Source:    check.SourceCompiler,
			Code:      mismatchedCode,
			Message:   fmt.Sprintf("package %s; expected package %s", c.name, first.base),
		})
	}
	return out
}

// mayDisagree spares a directory with nothing wrong the reading of all its
// files: only one the go command complained about, or with an open file naming
// another package than the load did, can disagree.
func (s *Server) mayDisagree(dir, name string, errs []string) bool {
	if slices.ContainsFunc(errs, func(e string) bool { return strings.HasPrefix(e, foundPackages) }) {
		return true
	}
	return slices.ContainsFunc(s.overlay.OpenFilesInDir(dir), func(path string) bool {
		c, ok := s.packageClause(path)
		return ok && c.base != name
	})
}

// packageClauses returns the package clauses of the files of dir the go
// command would build, open or not, ordered as it reads them.
func (s *Server) packageClauses(ws *workspace, dir string) []packageClause {
	files := s.overlay.OpenFilesInDir(dir)
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				files = append(files, filepath.Join(dir, e.Name()))
			}
		}
	}
	slices.Sort(files)
	var out []packageClause
	for _, path := range slices.Compact(files) {
		base := filepath.Base(path)
		if !strings.HasSuffix(base, ".go") || strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") {
			continue
		}
		if ws.graphSrc.FileExcluded(path, s.overlay.ReadFile, false) {
			continue
		}
		if c, ok := s.packageClause(path); ok {
			out = append(out, c)
		}
	}
	return out
}

// packageClause reads path's package clause, as the editor holds it.
func (s *Server) packageClause(path string) (packageClause, bool) {
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		return packageClause{}, false
	}
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, path, text, parser.PackageClauseOnly)
	if f == nil || f.Name == nil || !f.Package.IsValid() || f.Name.Name == "_" {
		return packageClause{}, false
	}
	c := packageClause{file: filepath.Base(path), name: f.Name.Name, base: f.Name.Name}
	if c.name == docPackage {
		return packageClause{}, false
	}
	if strings.HasSuffix(c.file, "_test.go") {
		c.base = strings.TrimSuffix(c.name, "_test")
	}
	rng, ok := offsetRangeToLSP(text, fset.Position(f.Package).Offset, fset.Position(f.Package).Offset+len(token.PACKAGE.String()))
	c.at = rng
	return c, ok
}

// republishPackageClauses publishes anew those open files of path's directory
// of which something else is now to be said: an edit of one package clause
// changes it for the others, and a file of another package than the rest is
// checked by nothing else. The other files are left to their checks, whose
// last diagnostics an edit may have moved.
func (s *Server) republishPackageClauses(ws *workspace, path string) {
	dir := filepath.Dir(path)
	node, ok := ws.snap.Package(ws.snap.PackageOfDir(dir))
	if !ok {
		return
	}
	open := s.overlay.OpenFilesInDir(dir)
	said := s.saidOfClauses(open)
	if len(said) == 0 && !s.mayDisagree(dir, node.Name, node.Errors) {
		return
	}
	clauses := s.packageClauses(ws, dir)
	for _, file := range open {
		now := ""
		if out := clauseDiagnostics(file, clauses); len(out) > 0 {
			now = fmt.Sprint(out)
		}
		if now != said[file] {
			s.republishDiagnostics(file)
		}
	}
}

// saidOfClauses returns what was last said about the package clauses of
// those of files something was said of.
func (s *Server) saidOfClauses(files []string) map[string]string {
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	said := make(map[string]string)
	for _, file := range files {
		if v, ok := s.modules.clauses[file]; ok {
			said[file] = v
		}
	}
	return said
}

// disagreeing returns the clauses of the files of dir, if they can disagree.
func (s *Server) disagreeing(ws *workspace, dir string) []packageClause {
	node, ok := ws.snap.Package(ws.snap.PackageOfDir(dir))
	if !ok || !inWorkspace(ws.snap, node) || !s.mayDisagree(dir, node.Name, node.Errors) {
		return nil
	}
	return s.packageClauses(ws, dir)
}

// addClauseFindings adds to want, what the index has to publish, the findings
// about package clauses: the same as for an open file. They are not recorded in
// the index, whose units do not hold the files of another package.
func (s *Server) addClauseFindings(ws *workspace, want map[string][]check.Diag) {
	for path, pkg := range ws.snap.Packages {
		dir := pkg.Dir
		if ws.snap.PackageOfDir(dir) != path {
			continue // another package stands for the directory
		}
		clauses := s.disagreeing(ws, dir)
		for _, c := range clauses {
			path := filepath.Join(dir, c.file)
			found := clauseFindings(path, clauses)
			if len(found) == 0 {
				continue
			}
			// A unit may hold the file all the same, and say so elsewhere.
			rest := slices.DeleteFunc(want[path], func(d check.Diag) bool { return d.Code == mismatchedCode })
			want[path] = append(rest, found...)
		}
	}
}

// addClosedClauseDiagnostics adds to byFile, what res publishes, the findings
// about the package clauses of its closed files. Those of an open file are
// added as it is sent.
func (s *Server) addClosedClauseDiagnostics(res *check.Result, byFile map[string][]protocol.Diagnostic) {
	ws := s.workspace()
	if ws == nil || s.overlay == nil {
		return
	}
	clauses := s.disagreeing(ws, res.Dir)
	if len(clauses) == 0 {
		return
	}
	for _, file := range res.Files {
		if s.overlay.IsOpen(file) {
			continue
		}
		if out := clauseDiagnostics(file, clauses); len(out) > 0 {
			byFile[file] = append(byFile[file], out...)
		}
	}
}

// withoutClauseDiagnostics returns diags without the findings about package
// clauses, which are added anew to an open file each time it is sent.
func withoutClauseDiagnostics(diags []protocol.Diagnostic) []protocol.Diagnostic {
	return slices.DeleteFunc(slices.Clone(diags), func(d protocol.Diagnostic) bool {
		if code, ok := d.Code.(protocol.String); ok && string(code) == mismatchedCode {
			return true
		}
		message, ok := d.Message.(protocol.String)
		return ok && strings.HasPrefix(string(message), foundPackages)
	})
}

// handsClausesToIndex reports whether the file at path, just closed, has
// findings about package clauses that the index is about to publish, and if so
// forgets what was said of it as an open one.
func (s *Server) handsClausesToIndex(path string) bool {
	ws := s.workspace()
	if ws == nil || s.idx.Load() == nil || !s.indexDiags.verified.Load() ||
		len(clauseFindings(path, s.disagreeing(ws, filepath.Dir(path)))) == 0 {
		return false
	}
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	delete(s.modules.clauses, path)
	return true
}
