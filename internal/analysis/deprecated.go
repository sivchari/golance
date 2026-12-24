package analysis

import (
	"go/ast"
	"go/types"
	"strconv"
	"strings"

	goanalysis "golang.org/x/tools/go/analysis"
)

// deprecationFact records why a package or object should no longer be used.
type deprecationFact struct{ Notice string }

// AFact implements analysis.Fact.
func (*deprecationFact) AFact() {}

// String implements fmt.Stringer.
func (f *deprecationFact) String() string { return f.Notice }

var deprecatedAnalyzer = &goanalysis.Analyzer{
	Name:             nameDeprecated,
	Doc:              "check for uses of deprecated packages and symbols",
	URL:              goplsAnalysisDocs + nameDeprecated,
	Run:              runDeprecated,
	RunDespiteErrors: true,
	FactTypes:        []goanalysis.Fact{(*deprecationFact)(nil)},
}

const deprecationMarker = "Deprecated:"

// deprecationNotice returns the first doc paragraph marked deprecated,
// marker included.
func deprecationNotice(docs ...*ast.CommentGroup) (string, bool) {
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		for paragraph := range strings.SplitSeq(doc.Text(), "\n\n") {
			if strings.HasPrefix(paragraph, deprecationMarker) {
				return strings.TrimSpace(paragraph), true
			}
		}
	}
	return "", false
}

// exportDeprecations records a fact for every declaration marked deprecated.
func exportDeprecations(pass *goanalysis.Pass) {
	object := func(names []*ast.Ident, docs ...*ast.CommentGroup) {
		notice, ok := deprecationNotice(docs...)
		if !ok {
			return
		}
		for _, name := range names {
			if obj := pass.TypesInfo.Defs[name]; obj != nil && obj.Pkg() == pass.Pkg {
				pass.ExportObjectFact(obj, &deprecationFact{Notice: notice})
			}
		}
	}
	fields := func(list *ast.FieldList) {
		for _, f := range list.List {
			object(f.Names, f.Doc)
		}
	}
	for _, file := range pass.Files {
		if notice, ok := deprecationNotice(file.Doc); ok {
			pass.ExportPackageFact(&deprecationFact{Notice: notice})
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				object([]*ast.Ident{n.Name}, n.Doc)
				return false
			case *ast.GenDecl:
				for _, spec := range n.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						object([]*ast.Ident{s.Name}, s.Doc, n.Doc)
					case *ast.ValueSpec:
						object(s.Names, s.Doc, n.Doc)
					}
				}
			case *ast.StructType:
				fields(n.Fields)
			case *ast.InterfaceType:
				fields(n.Methods)
			}
			return true
		})
	}
}

// origin returns the declared object obj is an instance of.
func origin(obj types.Object) types.Object {
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Origin()
	case *types.Var:
		return obj.Origin()
	}
	return obj
}

func runDeprecated(pass *goanalysis.Pass) (any, error) {
	exportDeprecations(pass)

	// The external tests of a package may exercise what it deprecates.
	own := strings.TrimSuffix(pass.Pkg.Path(), "_test")
	use := func(n ast.Node, name string, obj types.Object) {
		if obj == nil || obj.Pkg() == nil || obj.Pkg() == pass.Pkg || obj.Pkg().Path() == own {
			return
		}
		var fact deprecationFact
		if pass.ImportObjectFact(origin(obj), &fact) {
			reason := strings.TrimSpace(strings.TrimPrefix(fact.Notice, deprecationMarker))
			pass.ReportRangef(n, "%s is deprecated: %s", name, reason)
		}
	}

	for _, file := range pass.Files {
		if ast.IsGenerated(file) {
			continue
		}
		for _, spec := range file.Imports {
			pkgName := pass.TypesInfo.PkgNameOf(spec)
			if pkgName == nil || pkgName.Imported().Path() == own {
				continue
			}
			var fact deprecationFact
			if pass.ImportPackageFact(pkgName.Imported(), &fact) {
				pass.ReportRangef(spec.Path, "%s is deprecated: %s",
					strconv.Quote(pkgName.Imported().Path()), fact.Notice)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				use(n, types.ExprString(n), pass.TypesInfo.Uses[n.Sel])
				ast.Inspect(n.X, func(x ast.Node) bool {
					if inner, ok := x.(*ast.SelectorExpr); ok {
						use(inner, types.ExprString(inner), pass.TypesInfo.Uses[inner.Sel])
					}
					return true
				})
				return false
			case *ast.Ident:
				use(n, n.Name, pass.TypesInfo.Uses[n])
			}
			return true
		})
	}
	return nil, nil
}
