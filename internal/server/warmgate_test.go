package server

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// patience is long enough that only something that never happens exceeds it.
const patience = 30 * time.Second

// returns reports whether f returns, giving it patience.
func returns(f func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
		return true
	case <-time.After(patience):
		return false
	}
}

// A request the client gave up on stops waiting for the index being opened.
func TestHandleReferences_CancelledWhileTheIndexOpens(t *testing.T) {
	s := newWorkspaceOnlyServer(t)
	s.status.enter(indexOpening)
	t.Cleanup(s.status.arrived)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	params := mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(s.workspace().root + "/greet/greet.go")},
		},
	})
	var err error
	if !returns(func() { _, err = s.handleReferences(ctx, params) }) {
		t.Fatal("a cancelled request is still waiting for the index being opened")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("handleReferences = %v, want context.Canceled rather than a report on the index", err)
	}
}

// Seeding from a sibling checkout holds queries no longer than opening an
// index of one's own.
func TestTryWarmOpen_SlowSiblingCloneReleasesWaitingQueries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mainRoot, otherRoot := gitRepoWithModuleWorktree(t)
	mainSnap, err := graph.Load(graph.Options{Dir: mainRoot}, "./...")
	if err != nil {
		t.Fatalf("graph.Load(main): %v", err)
	}
	mainCAS, err := store.OpenCAS(casDir(mainRoot))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, mainSnap, indexDBFile(mainRoot), mainCAS)
	registerCASMember(t, indexDBFile(mainRoot), casDir(mainRoot))
	otherSnap, err := graph.Load(graph.Options{Dir: otherRoot}, "./...")
	if err != nil {
		t.Fatalf("graph.Load(other): %v", err)
	}
	s := newWorkspaceOnlyServerAt(t, otherRoot, otherSnap)

	cloning, finish := make(chan struct{}), make(chan struct{})
	clone := cloneSharedIndex
	cloneSharedIndex = func(src, dst string) error {
		close(cloning)
		<-finish
		return clone(src, dst)
	}
	t.Cleanup(func() { cloneSharedIndex = clone })

	s.status.enter(indexOpening)
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		if idx, ok := s.tryWarmOpen(otherRoot); ok {
			if err := idx.db.Close(); err != nil {
				t.Errorf("db.Close: %v", err)
			}
		}
	}()
	t.Cleanup(func() { <-opened })
	t.Cleanup(func() { close(finish) })
	if !returns(func() { <-cloning }) {
		t.Fatalf("tryWarmOpen never cloned the sibling's index (stat: %v)", statError(indexDBFile(mainRoot)))
	}
	if !returns(func() { _, _, _ = s.view(t.Context(), needOpened) }) {
		t.Fatal("queries are held for as long as the sibling's index takes to clone")
	}
}

func statError(path string) error {
	_, err := os.Stat(path)
	return err
}

// The dependency cache stays usable while one caller waits for the index
// being opened.
func TestDepCacheImporter_WaitsForTheIndexOutsideItsLock(t *testing.T) {
	s := newWorkspaceOnlyServer(t)
	holder := s.workspace().depCache
	s.status.enter(indexOpening)
	imported := make(chan struct{})
	go func() {
		defer close(imported)
		holder.importer()
	}()
	t.Cleanup(func() { <-imported })
	t.Cleanup(s.status.arrived)

	// There is no observing that importer has reached the gate; asking
	// several times gives it every chance to have taken its lock first.
	for range 100 {
		if !returns(holder.reset) {
			t.Fatal("reset is held up by a caller waiting for the index")
		}
		time.Sleep(time.Millisecond)
	}
}
