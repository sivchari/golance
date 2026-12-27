package xref

import (
	"context"
	"path/filepath"
	"testing"
)

// Export data carries neither unexported types nor what a _test.go file
// declares, so queries from or to them are answered from facts.
var withoutExportDataFixture = map[string]string{
	"go.mod": "module example.com/unexported\n\ngo 1.23\n",
	"dber/dber.go": `package dber

type DBer interface {
	NewDB() error
}
`,
	"dber/db.go": `package dber

type db struct{}

func (d *db) NewDB() error { return nil }

func NewDBer() DBer { return &db{} }
`,
	"iface/iface.go": `package iface

type fetcher interface {
	BatchGet() []int
}
`,
	"impl/impl.go": `package impl

type Repo struct{}

func (r Repo) BatchGet() []int { return nil }
func (r Repo) Close() error    { return nil }
`,
	"mock/mock.go": `package mock

type Flusher interface {
	Flush() error
}

type Real struct{}
`,
	"mock/mock_test.go": `package mock

type fakeThing struct{}

func (f fakeThing) Flush() error { return nil }

type Closer interface {
	Close() error
}
`,
}

func TestImplementation_WithoutExportData(t *testing.T) {
	root := writeFixture(t, withoutExportDataFixture)
	r, _ := newResolverForDir(t, root)

	// Each want is a file and the name declared first in it.
	tests := []struct {
		label, file, name string
		want              [][2]string
	}{
		{"exported interface, unexported implementer", "dber/dber.go", "DBer", [][2]string{{"dber/db.go", "db"}}},
		{"its method", "dber/dber.go", "NewDB", [][2]string{{"dber/db.go", "NewDB"}}},
		{"unexported type", "dber/db.go", "db", [][2]string{{"dber/dber.go", "DBer"}}},
		{"its method", "dber/db.go", "NewDB", [][2]string{{"dber/dber.go", "NewDB"}}},
		{"unexported interface", "iface/iface.go", "fetcher", [][2]string{{"impl/impl.go", "Repo"}}},
		{"type satisfying an unexported and a test file's interface", "impl/impl.go", "Repo", [][2]string{{"iface/iface.go", "fetcher"}, {"mock/mock_test.go", "Closer"}}},
		{"its method", "impl/impl.go", "BatchGet", [][2]string{{"iface/iface.go", "BatchGet"}}},
		{"type of a test file", "mock/mock_test.go", "fakeThing", [][2]string{{"mock/mock.go", "Flusher"}}},
		{"its method", "mock/mock_test.go", "Flush", [][2]string{{"mock/mock.go", "Flush"}}},
	}
	for _, tt := range tests {
		path, line, col := at(t, root, tt.file, tt.name, 0)
		locs, err := r.Implementation(context.Background(), path, line, col)
		if err != nil || len(locs) != len(tt.want) {
			t.Errorf("%s: Implementation = %+v, %v, want %v", tt.label, locs, err, tt.want)
			continue
		}
		for _, want := range tt.want {
			wantLoc(t, locs, filepath.Join(root, filepath.FromSlash(want[0])), want[1])
		}
	}
}

func TestTypeHierarchy_WithoutExportData(t *testing.T) {
	root := writeFixture(t, withoutExportDataFixture)
	r, _ := newResolverForDir(t, root)

	tests := []struct {
		file, name string
		sub        bool
		want       []string
	}{
		{"dber/db.go", "db", false, []string{"DBer"}},
		{"dber/dber.go", "DBer", true, []string{"db"}},
		{"impl/impl.go", "Repo", false, []string{"Closer", "fetcher"}},
		{"iface/iface.go", "fetcher", true, []string{"Repo"}},
		{"mock/mock_test.go", "fakeThing", false, []string{"Flusher"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, line, col := at(t, root, tt.file, tt.name, 0)
			query := r.Supertypes
			if tt.sub {
				query = r.Subtypes
			}
			got, err := query(context.Background(), path, line, col)
			if err != nil {
				t.Fatalf("type hierarchy of %s: %v", tt.name, err)
			}
			assertNames(t, got, tt.want...)
		})
	}
}

// TestImplementation_UnexportedImplementerWithPromotedMethod covers an
// implementer that gets the method by embedding: the method-name query must
// resolve to the embedded type's declaration, once, not to the embedder.
func TestImplementation_UnexportedImplementerWithPromotedMethod(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/unexportedpromoted\n\ngo 1.23\n")
	writeTestFile(t, dir, "closer/closer.go", `package closer

type Closer interface {
	Close() error
}
`)
	writeTestFile(t, dir, "closer/impl.go", `package closer

// closeHelper declares Close directly; conn gets it only by embedding
// closeHelper, never redeclaring it itself.
type closeHelper struct{}

func (closeHelper) Close() error { return nil }

// conn is the unexported implementer: its own scope has no Close
// declaration at all, only closeHelper's, promoted through embedding.
type conn struct {
	closeHelper
}

func NewConn() Closer { return conn{} }
`)

	r, snap := newResolverForDir(t, dir)
	closerFile := goFile(t, snap, "example.com/unexportedpromoted/closer", "closer.go")
	implFile := goFile(t, snap, "example.com/unexportedpromoted/closer", "impl.go")

	line, col := identOccurrence(t, closerFile, "Closer")
	locs, err := r.Implementation(context.Background(), closerFile, line, col)
	if err != nil {
		t.Fatalf("Implementation(Closer): %v", err)
	}
	if len(locs) != 2 {
		t.Fatalf("Implementation(Closer) = %+v, want exactly 2 results (closeHelper, which implements Closer directly, and conn, via embedding it)", locs)
	}
	wantLoc(t, locs, implFile, "closeHelper")
	wantLoc(t, locs, implFile, "conn")

	line, col = identOccurrence(t, closerFile, "Close")
	locs, err = r.Implementation(context.Background(), closerFile, line, col)
	if err != nil {
		t.Fatalf("Implementation(Closer.Close): %v", err)
	}
	if len(locs) != 1 {
		t.Fatalf("Implementation(Closer.Close) = %+v, want exactly 1 location (closeHelper.Close, shared by both implementers)", locs)
	}
	wantLoc(t, locs, implFile, "Close")
}

// TestImplementation_FingerprintMismatchExcludesUnexportedCandidate is the
// fingerprint-soundness pin: two unexported candidates share a method name
// with the queried interface, but only one shares its full signature.
func TestImplementation_FingerprintMismatchExcludesUnexportedCandidate(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/fpmismatch\n\ngo 1.23\n")
	writeTestFile(t, dir, "iface/iface.go", `package iface

type Saver interface {
	Save(x int) error
}
`)
	writeTestFile(t, dir, "match/match.go", `package match

// saverA's Save signature matches Saver's exactly.
type saverA struct{}

func (saverA) Save(x int) error { return nil }

func NewSaverA() *saverA { return &saverA{} }
`)
	writeTestFile(t, dir, "mismatch/mismatch.go", `package mismatch

// saverB shares Saver's method NAME but not its signature: the parameter
// type differs (string, not int). It must never be reported as an
// implementer.
type saverB struct{}

func (saverB) Save(x string) error { return nil }

func NewSaverB() *saverB { return &saverB{} }
`)

	r, snap := newResolverForDir(t, dir)
	ifaceFile := goFile(t, snap, "example.com/fpmismatch/iface", "iface.go")
	matchFile := goFile(t, snap, "example.com/fpmismatch/match", "match.go")

	line, col := identOccurrence(t, ifaceFile, "Saver")
	locs, err := r.Implementation(context.Background(), ifaceFile, line, col)
	if err != nil {
		t.Fatalf("Implementation(Saver): %v", err)
	}
	if len(locs) != 1 {
		t.Fatalf("Implementation(Saver) = %+v, want exactly 1 result (saverA only; saverB's Save(string) must not match Save(int))", locs)
	}
	wantLoc(t, locs, matchFile, "saverA")
}
