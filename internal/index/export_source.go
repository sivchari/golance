package index

import (
	"context"
	"sync"

	"github.com/sivchari/golance/internal/store"
)

// casExportSource serves exports produced by the current index run first.
// For an unchanged package it reads the previous export lazily from CAS.
type casExportSource struct {
	ctx  context.Context
	cas  *store.CAS
	keys *keyTable

	mu    sync.Mutex
	blobs map[string][]byte
}

func newCASExportSource(ctx context.Context, cas *store.CAS, keys *keyTable) *casExportSource {
	return &casExportSource{ctx: ctx, cas: cas, keys: keys, blobs: make(map[string][]byte)}
}

// Put replaces pkgPath's export for this run, including a withheld export.
func (s *casExportSource) Put(pkgPath string, blob []byte) {
	s.mu.Lock()
	s.blobs[pkgPath] = blob
	s.mu.Unlock()
}

// ExportData treats a withheld export as a miss, so the importer can
// check declarations from source without reviving older export data.
func (s *casExportSource) ExportData(pkgPath string) ([]byte, bool, error) {
	s.mu.Lock()
	blob, ok := s.blobs[pkgPath]
	s.mu.Unlock()
	if ok {
		if len(blob) == 0 {
			return nil, false, nil
		}
		return blob, true, nil
	}
	rec, ok := s.keys.get(pkgPath)
	if !ok {
		return nil, false, nil
	}
	blob, ok, err := s.cas.Get(s.ctx, rec.blobKey)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	_, export, err := store.UnitFactsAndExport(blob)
	if err != nil {
		return nil, false, err
	}
	if len(export) == 0 {
		return nil, false, nil
	}
	return export, true, nil
}
