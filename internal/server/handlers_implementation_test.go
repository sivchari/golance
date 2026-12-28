package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/store"
)

// corruptExportDataForTest overwrites pkgPath's stored CAS blob so its
// Export field decodes to nothing usable, while leaving its Facts field
// untouched.
func corruptExportDataForTest(t *testing.T, db *store.DB, cas *store.CAS, pkgPath string) {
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

// implementationResultLocations extracts result's protocol.Location slice,
// failing the test if result is not a protocol.LocationSlice.
func implementationResultLocations(t *testing.T, result any) protocol.LocationSlice {
	t.Helper()
	locs, ok := result.(protocol.LocationSlice)
	if !ok {
		t.Fatalf("handleImplementation: result = %#v (%T), want protocol.LocationSlice", result, result)
	}
	return locs
}

// TestHandleImplementation_MethodOnInterfaceListsImplementer is the
// baseline (no decode failure) case: querying Implementation on interface
// I's own F method (testdata/module/typeh/typeh.go) must list S's F.
func TestHandleImplementation_MethodOnInterfaceListsImplementer(t *testing.T) {
	s, snap, _ := newTestServer(t)
	file := snap.Packages["example.com/servermod/typeh"].GoFiles[0]
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	pos := identPositionIn(t, file, data, "F", 1) // I's own F declaration

	result, err := s.handleImplementation(context.Background(), mustMarshal(t, &protocol.ImplementationParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     pos,
		},
	}))
	if err != nil {
		t.Fatalf("handleImplementation: %v", err)
	}
	locs := implementationResultLocations(t, result)
	if len(locs) == 0 {
		t.Fatal("handleImplementation(I.F) = no locations, want at least S.F")
	}
}

// TestHandleImplementation_UnsavedInterface asks about methods of typeh.I
// that the index has no position for.
func TestHandleImplementation_UnsavedInterface(t *testing.T) {
	s, snap, _ := newTestServer(t)
	file := snap.Packages["example.com/servermod/typeh"].GoFiles[0]
	saved, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	openDoc(t, s, file, string(saved))

	tests := []struct {
		name, iface, method string
		// want is each answer's file and line, as the buffers have them.
		want []string
	}{
		{
			name:   "a method added",
			iface:  "type I interface {\n\tF()\n\tG()\n}",
			method: "G",
			want:   []string{"typeh.go: G()", "typeh.go: func (S) G() {}", "typehdep.go: G()", "typehdep.go: func (BS) G() {}"},
		},
		{
			// I, as saved, satisfies the query too: its method must still be
			// told apart as the one asked about.
			name:   "a method moved",
			iface:  "type I interface{ F() }",
			method: "F",
			want:   []string{"typeh.go: F()", "typeh.go: func (S) F() {}", "typehdep.go: F()", "typehdep.go: F()", "typehdep.go: func (BS) F() {}"},
		},
	}
	version := int32(1)
	for _, tt := range tests {
		version++
		t.Run(tt.name, func(t *testing.T) {
			text := strings.Replace(string(saved), "type I interface {\n\tF()\n}", tt.iface, 1)
			changeDoc(t, s, file, version, text)

			result, err := overUnsaved((*Server).handleImplementation)(s, context.Background(), mustMarshal(t, &protocol.ImplementationParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     identPositionIn(t, file, []byte(text), tt.method, 1),
				},
			}))
			if err != nil {
				t.Fatalf("handleImplementation: %v", err)
			}
			var got []string
			for _, loc := range implementationResultLocations(t, result) {
				answered, err := s.overlay.ReadFile(loc.URI.FsPath())
				if err != nil {
					t.Fatalf("read %s: %v", loc.URI, err)
				}
				line := strings.Split(string(answered), "\n")[loc.Range.Start.Line]
				got = append(got, filepath.Base(loc.URI.FsPath())+": "+strings.TrimSpace(line))
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("implementations of I.%s = %q, want %q", tt.method, got, tt.want)
			}
		})
	}
}

// TestHandleImplementation_QueriedPackageExportUnreadable answers a query on
// an interface's method and on its name when the export data of the package
// declaring it cannot be read.
func TestHandleImplementation_QueriedPackageExportUnreadable(t *testing.T) {
	s, snap, _ := newTestServer(t)
	idx := s.idx.Load()
	if idx == nil {
		t.Fatal("s.idx.Load() = nil, want an installed index")
	}
	corruptExportDataForTest(t, idx.db, idx.cas, "example.com/servermod/typeh")

	file := snap.Packages["example.com/servermod/typeh"].GoFiles[0]
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}

	t.Run("method", func(t *testing.T) {
		pos := identPositionIn(t, file, data, "F", 1) // I's own F declaration
		result, err := s.handleImplementation(context.Background(), mustMarshal(t, &protocol.ImplementationParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     pos,
			},
		}))
		if err != nil {
			t.Fatalf("handleImplementation(I.F): %v", err)
		}
		locs := implementationResultLocations(t, result)
		if len(locs) == 0 {
			t.Fatal("handleImplementation(I.F) with corrupted export data = no locations, want S.F")
		}
	})

	t.Run("type", func(t *testing.T) {
		pos := identPositionIn(t, file, data, "I", 1) // interface I's own declaration
		result, err := s.handleImplementation(context.Background(), mustMarshal(t, &protocol.ImplementationParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     pos,
			},
		}))
		if err != nil {
			t.Fatalf("handleImplementation(I): %v", err)
		}
		locs := implementationResultLocations(t, result)
		if len(locs) == 0 {
			t.Fatal("handleImplementation(I) with corrupted export data = no locations, want S")
		}
	})
}

// A local variable can have no implementations, which its file tells: the
// request does not wait for the index, here one that never completes.
func TestImplementation_Variable_RefusedDuringBuild(t *testing.T) {
	f := newAwaitFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()

	_, err := requestOf(t, f.s.handleImplementation, &protocol.ImplementationParams{TextDocumentPositionParams: f.on(t, "v", 1)})(ctx)
	if want := "golance: v is a variable; only a type or a method can have implementations"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("implementation of a variable = %v, want %q", err, want)
	}
}

// The name of an embedded field is that of the type it embeds, not only of a
// field, which could have no implementations.
func TestImplementation_EmbeddedField_IsItsType(t *testing.T) {
	const src = `package p

type Shape interface{ Area() int }

type square struct{}

func (square) Area() int { return 1 }

type wrapper struct{ Shape }
`
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/p\n\ngo 1.26\n")
	file := writeModuleFile(t, root, "p.go", src)
	s := newTestServerAtRoot(t, root)

	locs := askImplementation(t, s, protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
		Position:     identPositionIn(t, file, []byte(src), "Shape", 2),
	})
	var lines []uint32
	for _, loc := range locs {
		lines = append(lines, loc.Range.Start.Line)
	}
	slices.Sort(lines)
	// square, and wrapper which embeds Shape.
	if want := []uint32{4, 8}; !slices.Equal(lines, want) {
		t.Errorf("implementations of the embedded Shape on lines %v, want %v", lines, want)
	}
}
