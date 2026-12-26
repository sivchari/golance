package xref

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// corruptExportData overwrites pkgPath's stored CAS blob so its Export
// field decodes to nothing usable, while leaving its Facts field (and
// therefore its name/method index entries -- what makes it a LookupMethod
// candidate in the first place) untouched. This simulates "the dependency's
// export data becoming unavailable at query time" without needing an actual
// GOCACHE eviction or a second module: any package's own stored blob can go
// missing or get corrupted the same way, whether or not its signatures
// reference a module dependency.
func corruptExportData(t *testing.T, db *store.DB, cas *store.CAS, pkgPath string) {
	t.Helper()
	pkgHash := store.Hash(pkgPath)
	ptr, err := db.GetUnit(context.Background(), pkgHash)
	if err != nil {
		t.Fatalf("GetUnit(%s): %v", pkgPath, err)
	}
	blob, ok, err := cas.Get(context.Background(), ptr.BlobKey)
	if err != nil || !ok {
		t.Fatalf("CAS.Get(%s) ok=%v err=%v", pkgPath, ok, err)
	}
	u, err := store.DecodeUnitBlob(blob)
	if err != nil {
		t.Fatalf("DecodeUnitBlob(%s): %v", pkgPath, err)
	}
	u.Export = []byte("not valid gc export data")
	if err := cas.Put(ptr.BlobKey, store.EncodeUnitBlob(&u)); err != nil {
		t.Fatalf("CAS.Put(%s): %v", pkgPath, err)
	}
}

// partlyMatchingModule writes a module in which broken and healthy each have
// a type implementing iface.Repo, and broken another with its method name
// but not its signature.
func partlyMatchingModule(t *testing.T, module string) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module "+module+"\n\ngo 1.23\n")
	writeTestFile(t, dir, "iface/iface.go", `package iface

type Repo interface {
	Save() error
}
`)
	writeTestFile(t, dir, "broken/broken.go", `package broken

type Match struct{}

func (Match) Save() error { return nil }

type Mismatch struct{}

func (Mismatch) Save() int { return 0 }
`)
	writeTestFile(t, dir, "healthy/healthy.go", `package healthy

type Healthy struct{}

func (h Healthy) Save() error { return nil }
`)
	return dir
}

// TestImplementation_UndecodableExportDataKeepsImplementers pins that the
// implementers of an interface are found from the facts alone: a candidate
// package whose export data cannot be decoded changes nothing, for a query
// on the interface's name and one on its method's.
func TestImplementation_UndecodableExportDataKeepsImplementers(t *testing.T) {
	for _, tt := range []struct {
		name  string
		query string
		want  [2]string // in broken, then in healthy
	}{
		{name: "type name", query: "Repo", want: [2]string{"Match", "Healthy"}},
		{name: "method name", query: "Save", want: [2]string{"Save", "Save"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := partlyMatchingModule(t, "example.com/decodefail")
			r, snap, db, cas := newResolverAndStoreForDir(t, dir)
			corruptExportData(t, db, cas, "example.com/decodefail/broken")

			ifaceFile := goFile(t, snap, "example.com/decodefail/iface", "iface.go")
			line, col := identOccurrence(t, ifaceFile, tt.query)
			locs, err := r.Implementation(context.Background(), ifaceFile, line, col)
			if err != nil {
				t.Fatalf("Implementation(%s): %v", tt.query, err)
			}
			if len(locs) != 2 {
				t.Fatalf("Implementation(%s) = %+v, want the two matching implementers", tt.query, locs)
			}
			wantLoc(t, locs, goFile(t, snap, "example.com/decodefail/broken", "broken.go"), tt.want[0])
			wantLoc(t, locs, goFile(t, snap, "example.com/decodefail/healthy", "healthy.go"), tt.want[1])
		})
	}
}

// TestImplementation_EmptyResultLogsDiagnostics pins that an empty result
// leaves a server-side trail (via Resolver.SetLogger) telling a candidate
// that was rejected apart from there being none at all.
func TestImplementation_EmptyResultLogsDiagnostics(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/decodefailempty\n\ngo 1.23\n")
	writeTestFile(t, dir, "iface/iface.go", `package iface

type Repo interface {
	Save() error
}
`)
	writeTestFile(t, dir, "broken/broken.go", `package broken

type Broken struct{}

func (b Broken) Save() int { return 0 }
`)

	r, snap := newResolverForDir(t, dir)

	var logBuf bytes.Buffer
	r.SetLogger(log.New(&logBuf, "", 0))

	ifaceFile := goFile(t, snap, "example.com/decodefailempty/iface", "iface.go")
	line, col := identOccurrence(t, ifaceFile, "Repo")
	locs, err := r.Implementation(context.Background(), ifaceFile, line, col)
	if err != nil {
		t.Fatalf("Implementation(Repo): %v", err)
	}
	if len(locs) != 0 {
		t.Fatalf("Implementation(Repo) = %+v, want no results", locs)
	}

	logged := logBuf.String()
	for _, want := range []string{"implementations of interface Repo", "Save", "fingerprint-mismatches=1"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log output = %q, want it to contain %q", logged, want)
		}
	}
}
