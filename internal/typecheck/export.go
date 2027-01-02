package typecheck

import (
	"bytes"
	"fmt"
	"go/token"
	"go/types"
	"io"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
)

// WriteExport encodes pkg's exported API as a self-contained blob, later
// decodable by ReadExport or by an Importer via ExportSource.
func WriteExport(pkg *types.Package, fset *token.FileSet) ([]byte, error) {
	var buf bytes.Buffer
	if err := gcexportdata.Write(&buf, fset, pkg); err != nil {
		return nil, fmt.Errorf("typecheck: write export data for %s: %w", pkg.Path(), err)
	}
	return buf.Bytes(), nil
}

// readExportBytes lets gcexportdata allocate its input buffer at the known size.
func readExportBytes(data []byte, fset *token.FileSet, imports map[string]*types.Package, path string) (*types.Package, error) {
	return gcexportdata.Read(io.LimitReader(bytes.NewReader(data), int64(len(data))), fset, imports, path)
}

// DuplicateImportPath reports an import path represented by two different
// packages in tpkg's dependency graph. Export data uses package identity,
// so the decoder cannot resolve a manifest with two copies of one path.
func DuplicateImportPath(tpkg *types.Package) string {
	// A subsequent decode can complete a dependency and fill in its imports.
	scopes.Lock()
	defer scopes.Unlock()

	seen := make(map[string]*types.Package)
	var visit func(*types.Package) string
	visit = func(pkg *types.Package) string {
		path := pkg.Path()
		if existing := seen[path]; existing != nil {
			if existing != pkg {
				return path
			}
			return ""
		}
		seen[path] = pkg
		for _, imp := range pkg.Imports() {
			if dup := visit(imp); dup != "" {
				return dup
			}
		}
		return ""
	}
	return visit(tpkg)
}

// ExportVerifier checks that export data decodes. Its packages and positions
// belong only to the verifier. One verifier can reuse dependencies across
// export blobs from the same build, where a path identifies one version.
type ExportVerifier struct {
	mu         sync.Mutex
	fset       *token.FileSet
	imports    map[string]*types.Package
	inputBytes int
}

// maxVerificationBytes bounds how much export data can contribute to one
// verifier's retained types and positions.
const maxVerificationBytes = 32 << 20

// Verify decodes pkgPath anew. Keep existing package identities together:
// if pkgPath already has a package in the set, start with a fresh set.
func (v *ExportVerifier) Verify(data []byte, pkgPath string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.fset == nil || v.imports[pkgPath] != nil || v.inputBytes+len(data) > maxVerificationBytes {
		v.fset = token.NewFileSet()
		v.imports = make(map[string]*types.Package)
		v.inputBytes = 0
	}
	_, err := readExportBytes(data, v.fset, v.imports, pkgPath)
	if err != nil {
		// A failed decode may leave incomplete declarations behind.
		v.fset, v.imports = nil, nil
		return err
	}
	v.inputBytes += len(data)
	return nil
}

// ReadExport decodes a blob written by WriteExport back into a
// *types.Package for pkgPath, adding position information to fset and
// registering the result in cache. Unlike a GOCACHE-generated export file,
// a WriteExport blob has no archive header, so it is passed directly to
// gcexportdata.Read rather than through gcexportdata.NewReader first.
//
// ReadExport is cheap to call repeatedly for the same pkgPath against the
// same cache: a prior successful decode is served straight from
// cache.pkgs without touching data again (mirroring Importer.cacheGet's
// short-circuit — gcexportdata.Read itself has no such check, so calling
// it unconditionally on every call would re-copy and re-parse data's
// manifest every time even though the expensive per-declaration decode it
// skips internally for an already-complete package is the only part that
// was actually free), and a prior FAILED decode is served from a cached
// error instead of repeating it. The latter matters because gcimporter
// recovers an internal panic into largely the same error shape a genuine
// EOF or malformed-input error takes (see iimportCommon's recover), so a
// bad blob's decode attempt costs roughly what a good one's full first
// decode does, every single call, without this: the field symptom this
// closes is an implementation/references query that costs about as long
// as a first decode on EVERY call for a workspace package whose export
// data cannot be decoded, because nothing remembered the earlier failure.
// A pkgPath's cached failure survives until cache.Invalidate names it (see
// the doc there), the same reindex-triggered invalidation a successful
// decode gets.
func ReadExport(data []byte, fset *token.FileSet, pkgPath string, cache *Cache) (*types.Package, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if pkg, ok := cache.pkgs[pkgPath]; ok && pkg.Complete() {
		return pkg, nil
	}
	if err, ok := cache.failed[pkgPath]; ok {
		return nil, err
	}
	scopes.RLock()
	pkg, err := readExportBytes(data, fset, cache.pkgs, pkgPath)
	scopes.RUnlock()
	if err != nil {
		wrapped := fmt.Errorf("typecheck: decode export data for %s: %w", pkgPath, err)
		cache.failed[pkgPath] = wrapped
		return nil, wrapped
	}
	cache.bytes += int64(len(data))
	cache.sizes[pkgPath] = int64(len(data))
	cache.decodes++
	return pkg, nil
}
