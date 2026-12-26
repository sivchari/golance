package langfeat_test

import (
	"context"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// recordedUses refers to a declaration of every kind another package can be
// asked about, each use marked by the « before it.
const recordedUses = `package p

import (
	"bufio"
	"go/ast"
	"go/token"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

func recordedUses(b *strings.Builder, p token.Position, r io.ReadWriter, rw *bufio.ReadWriter, n *ast.Field) {
	b.«WriteString("a")
	_ = strings.«ToUpper
	_ = io.«EOF
	_ = io.«SeekStart
	_, _ = r.«Read(nil)
	_, _ = r.«Write(nil)
	_ = p.«Filename
	_ = p.«Line
	_ = p.«String
	var m sync.«Mutex
	m.«Lock()
	_ = sort.IntSlice(nil).«Len
	_ = rw.«Reader
	_ = rw.«ReadString
	_ = n.«Names
	_ = n.«Pos
	_ = slices.«Index[[]int]
	var a atomic.«Pointer[int]
	_ = a.«Load
	var e ast.«Expr
	_ = e.«End
}
`

// The position export data records, completed from the one file it names, is
// that of a source check of the package.
func TestRecordedDependencyDefinition_MatchesSourceCheck(t *testing.T) {
	root := writeModule(t, map[string]string{"p/p.go": strings.ReplaceAll(recordedUses, "«", "")})
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	path := filepath.Join(root, "p", "p.go")
	reader := overlay.New()
	depFset, depCache := token.NewFileSet(), typecheck.NewCache()
	meta := depcheck.NewGraphMetadataSource(snap)
	dp := depcheck.NewProvider(meta, depcheck.Options{})
	exports := depexport.NewCache(testCAS, meta, dp, depexport.Options{})
	engine := check.New(check.NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(depFset, nil, exports, depCache)
	}, check.Options{})
	cp, err := engine.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get(%s): %v", path, err)
	}
	if errs := cp.TypeErrors(); len(errs) != 0 {
		t.Fatalf("type errors: %v", errs)
	}

	offset, marks := 0, 0
	for rest := recordedUses; ; marks++ {
		before, after, found := strings.Cut(rest, "«")
		if !found {
			break
		}
		offset += len(before)
		rest = after
		name := after[:strings.IndexAny(after, "([\n")]
		t.Run(name, func(t *testing.T) {
			want, err := langfeat.DependencyDefinition(context.Background(), cp, dp, path, offset)
			if err != nil || want == nil {
				t.Fatalf("DependencyDefinition = %v, %v", want, err)
			}
			got, ok := langfeat.RecordedDependencyDefinition(cp, path, offset)
			if !ok {
				t.Fatalf("RecordedDependencyDefinition found nothing, want %+v", *want)
			}
			if *got != *want {
				t.Errorf("RecordedDependencyDefinition = %+v, want %+v", *got, *want)
			}
		})
	}
	if marks == 0 {
		t.Fatal("no uses marked")
	}
}

func TestRecordedDependencyDefinition_OwnPackage(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, "depuse", "depuse.go")
	text, err := reader.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, ok := langfeat.RecordedDependencyDefinition(cp, path, mustIndex(t, text, "package")); ok {
		t.Errorf("RecordedDependencyDefinition on a keyword = %+v, want nothing", *got)
	}
}
