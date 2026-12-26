package depexport

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/store"
)

// raceUse declares, over standard library types, what takes a reader through
// many packages the module does not import itself.
const raceUse = `package p%d

import (
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"go/types"
	"net/http"
)

type T struct {
	S   *http.Server
	D   *json.Decoder
	C   *types.Config
	DB  *sql.DB
	TLS *tls.Config
}
`

const raceConsumer = `package consumer

import p "example.com/race/p%d"

func use(v p.T) {
	_ = v.S.Handler.ServeHTTP
	_ = v.S.TLSConfig.Certificates
	_ = v.D.Token
	_ = v.C.Sizes.Sizeof
	_ = v.DB.QueryContext
	_ = v.TLS.RootCAs.AppendCertsFromPEM
	_, _ = v.S.BaseContext(nil).Deadline()
}
`

// raceReferred are packages the ones above only refer to, taken while others
// read what refers to them.
var raceReferred = []string{
	"bufio", "context", "crypto/x509", "crypto/x509/pkix", "go/constant", "go/token", "io", "io/fs",
	"log", "mime/multipart", "net", "net/url", "reflect", "sync", "time",
}

// raceOther are packages the ones above do not reach, decoded while those are
// read.
var raceOther = []string{
	"archive/zip", "compress/gzip", "encoding/xml", "go/build", "go/parser", "go/printer",
	"html/template", "image/png", "net/smtp", "os/exec", "testing", "text/tabwriter",
}

// readType reads all that t is made of, as far as depth goes.
func readType(t types.Type, seen map[types.Type]bool, depth int) {
	if depth == 0 || seen[t] {
		return
	}
	seen[t] = true
	next := func(t types.Type) { readType(t, seen, depth-1) }
	switch u := t.(type) {
	case *types.Named:
		_ = types.ObjectString(u.Obj(), nil)
		methods := types.NewMethodSet(types.NewPointer(u))
		for i := range methods.Len() {
			next(methods.At(i).Obj().Type())
		}
		next(u.Underlying())
	case *types.Struct:
		for i := range u.NumFields() {
			next(u.Field(i).Type())
		}
	case *types.Signature:
		for i := range u.Params().Len() {
			next(u.Params().At(i).Type())
		}
		for i := range u.Results().Len() {
			next(u.Results().At(i).Type())
		}
	case *types.Interface:
		for i := range u.NumMethods() {
			next(u.Method(i).Type())
		}
	case interface{ Elem() types.Type }:
		next(u.Elem())
	}
}

// checkConsumer checks the i-th consumer against closure and reads the types of
// the package path it uses.
func checkConsumer(t *testing.T, closure *Closure, i int, path string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "consumer.go", fmt.Sprintf(raceConsumer, i), 0)
	if err != nil {
		t.Errorf("parse: %v", err)
		return
	}
	conf := types.Config{Importer: imports{closure}, Error: func(err error) { t.Error(err) }}
	_, _ = conf.Check("consumer", fset, []*ast.File{f}, nil)
	pkg, _, err := closure.Package(path)
	if err != nil || pkg == nil {
		t.Errorf("Package(%s): %v", path, err)
		return
	}
	readType(pkg.Scope().Lookup("T").Type(), map[types.Type]bool{}, 8)
}

// readPackage reads the types of what closure holds as path.
func readPackage(t *testing.T, closure *Closure, path string) {
	pkg, ok, err := closure.Package(path)
	if err != nil || !ok {
		t.Errorf("Package(%s): ok=%t err=%v", path, ok, err)
		return
	}
	for _, name := range pkg.Scope().Names() {
		readType(pkg.Scope().Lookup(name).Type(), map[types.Type]bool{}, 3)
	}
}

// Checks read a closure's packages while it decodes others into the same set,
// filling in the packages those have only referred to. Run with -race.
func TestClosure_Package_ReadWhileDecoding(t *testing.T) {
	t.Parallel()
	const users = 6
	files := map[string]string{"go.mod": "module example.com/race\n\ngo 1.26\n"}
	var paths []string
	for i := range users {
		files[fmt.Sprintf("p%d/p.go", i)] = fmt.Sprintf(raceUse, i)
		paths = append(paths, fmt.Sprintf("example.com/race/p%d", i))
	}
	// Only so that the module knows them.
	var other strings.Builder
	other.WriteString("package other\n\n")
	for _, path := range raceOther {
		fmt.Fprintf(&other, "import _ %q\n", path)
	}
	files["other/other.go"] = other.String()
	root := t.TempDir()
	writeTree(t, root, files)
	meta := loadDir(t, root)
	persisted := newTestCAS(t)
	newClosure := func(cas *store.CAS) *Closure {
		closure := NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{}).NewClosure(context.Background())
		awaitPersisting(t, closure)
		return closure
	}
	// What the closures over persisted take is then decoded rather than checked.
	if err := newClosure(persisted).Start(slices.Concat(paths, raceReferred, raceOther))(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}

	for _, cas := range []*store.CAS{newTestCAS(t), persisted, persisted, persisted} {
		closure := newClosure(cas)
		var wg sync.WaitGroup
		for i, path := range paths {
			wg.Go(func() { checkConsumer(t, closure, i, path) })
		}
		for _, path := range slices.Concat(raceReferred, raceOther) {
			wg.Go(func() { readPackage(t, closure, path) })
		}
		wg.Wait()

		// One identity each, whichever came first.
		server := packageOf(t, closure, "net/http").Scope().Lookup("Server").Type()
		for _, path := range paths {
			st, ok := packageOf(t, closure, path).Scope().Lookup("T").Type().Underlying().(*types.Struct)
			if !ok {
				t.Fatalf("%s.T is not a struct", path)
			}
			if ptr, ok := st.Field(0).Type().(*types.Pointer); !ok || ptr.Elem() != server {
				t.Errorf("%s.T.S is %v, not a pointer to net/http's Server", path, st.Field(0).Type())
			}
		}
	}
}

// imports is packages for goroutines other than the test's.
type imports struct{ cl *Closure }

func (i imports) Import(path string) (*types.Package, error) {
	pkg, ok, err := i.cl.Package(path)
	if err == nil && !ok {
		err = fmt.Errorf("no package %s", path)
	}
	return pkg, err
}
