package index

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

func TestBuild_SameSourcesSameUnits(t *testing.T) {
	// Enough uses and selections that the order of a map would show.
	var uses strings.Builder
	uses.WriteString("package app\n\nimport \"example.com/app/lib\"\n")
	for i := range 20 {
		fmt.Fprintf(&uses, "\nfunc Use%d(t lib.T) int { return t.A + t.B + t.Sum() + lib.Size }\n", i)
	}
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "lib/lib.go", "package lib\n\nconst Size = 1\n\ntype T struct{ A, B int }\n\nfunc (t T) Sum() int { return t.A + t.B }\n")
	writeFile(t, dir, "app.go", uses.String())
	snap := loadSnapshot(t, dir)

	unit := func() []byte {
		db, cas := openTestDB(t), openTestCAS(t)
		if _, err := Build(context.Background(), snap, db, cas, &Options{}); err != nil {
			t.Fatalf("Build: %v", err)
		}
		ptr, err := db.GetUnit(context.Background(), store.Hash("example.com/app"))
		if err != nil {
			t.Fatalf("GetUnit: %v", err)
		}
		blob, ok, err := cas.Get(context.Background(), ptr.BlobKey)
		if err != nil || !ok {
			t.Fatalf("CAS.Get: ok %v, %v", ok, err)
		}
		return blob
	}
	if !bytes.Equal(unit(), unit()) {
		t.Error("two builds of the same sources stored different units")
	}
}
