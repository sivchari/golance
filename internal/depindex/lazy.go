package depindex

import (
	"context"
	"sync"

	"github.com/sivchari/golance/internal/graph"
)

// Lazy builds an Index on first use, so a session that never asks an
// implementation query pays nothing for it. It is safe for concurrent use.
type Lazy struct {
	snap *graph.Snapshot
	read func(string) ([]byte, error)

	mu    sync.Mutex
	index *Index
}

// NewLazy returns a Lazy over snap's dependencies, reading files with read.
func NewLazy(snap *graph.Snapshot, read func(string) ([]byte, error)) *Lazy {
	return &Lazy{snap: snap, read: read}
}

// Get returns the Index, building it if no earlier call did. A build that
// ctx cancels is not remembered: the next call starts over.
func (l *Lazy) Get(ctx context.Context) (*Index, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.index != nil {
		return l.index, nil
	}
	index, err := Build(ctx, l.snap, l.read)
	if err != nil {
		return nil, err
	}
	l.index = index
	return index, nil
}
