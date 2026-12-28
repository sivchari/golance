package depcheck

import (
	"context"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// blobExportSource serves pre-encoded packages without checking source.
type blobExportSource struct {
	blobs map[string][]byte
}

func (s blobExportSource) ExportDataComplete(pkgPath string) (data []byte, complete, ok bool, err error) {
	data, ok = s.blobs[pkgPath]
	return data, true, ok, nil
}

// TestExportResolver_Resolve_WorkingSetAboveShrunkCapStaysResident checks
// that the cap uses blob bytes. Comparing Bytes()*10 would discard packages
// from a closure whose export data fits, splitting type identity.
func TestExportResolver_Resolve_WorkingSetAboveShrunkCapStaysResident(t *testing.T) {
	const numFat = 4

	dir := t.TempDir()
	writeStarFixture(t, dir, 0, numFat, 0, 0)
	meta := starMetadataSource{dir: dir, numFat: numFat}
	p := NewProvider(meta, Options{})

	blobs := make(map[string][]byte, numFat)
	var total int64
	for k := range numFat {
		cp, err := p.Package(context.Background(), starFatPkgPath(k))
		if err != nil {
			t.Fatalf("Package(%s): %v", starFatPkgPath(k), err)
		}
		blob, err := typecheck.WriteExport(cp.Types(), p.FileSet())
		if err != nil {
			t.Fatalf("WriteExport(%s): %v", starFatPkgPath(k), err)
		}
		blobs[starFatPkgPath(k)] = blob
		total += int64(len(blob))
	}
	beforeLast := total - int64(len(blobs[starFatPkgPath(numFat-1)]))
	if beforeLast*10 <= total {
		t.Fatalf("first %d blobs total %d bytes, want more than a tenth of %d", numFat-1, beforeLast, total)
	}

	r := newExportResolver(blobExportSource{blobs: blobs}, total)
	ctx := context.Background()
	for k := range numFat {
		path := starFatPkgPath(k)
		pkg, complete, ok, err := r.resolve(ctx, path)
		if err != nil {
			t.Fatalf("resolve(%s): %v", path, err)
		}
		if !ok || pkg == nil {
			t.Fatalf("resolve(%s) = ok=%v pkg=%v, want ok=true and a non-nil package", path, ok, pkg)
		}
		if !complete {
			t.Errorf("resolve(%s) complete = false, want true", path)
		}
	}

	for k := range numFat {
		path := starFatPkgPath(k)
		pkg, _, ok := r.get(path)
		if !ok || pkg == nil {
			t.Errorf("r.get(%s) after resolving all packages: ok=%v pkg=%v, want a cache hit", path, ok, pkg)
		}
	}
	if got := r.cache.Decodes(); got != numFat {
		t.Errorf("cache.Decodes() = %d, want %d (one decode per package)", got, numFat)
	}
}
