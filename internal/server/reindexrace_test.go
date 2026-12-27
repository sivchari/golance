package server

import (
	"bytes"
	"context"
	"log"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
)

// newReindexRaceServer builds a Server wired over testdata/module exactly
// like newTestServer, except its logger is backed by buf instead of
// t.Logf — so a test that deliberately races a detached reindex against a
// concurrent index close can assert directly on what (if anything) got
// logged, rather than depending on a background goroutine finishing before
// the test function itself returns (see server_test.go's testLogWriter,
// which panics if Write is called afterward — exactly the failure mode
// this whole file exists to pin down without ever risking it).
func newReindexRaceServer(t *testing.T) (s *Server, ws *workspace, idx *indexState, buf *bytes.Buffer) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	buf = &bytes.Buffer{}
	logger := log.New(buf, "", 0)
	s = New(rpc.NewServer(rpc.WithLogger(logger)), Options{Logger: logger})
	idx, _ = newIndex(t, snap, root)
	installIndex(t, s, snap, root, idx)

	ws = s.workspace()
	return s, ws, idx, buf
}

const reindexRaceTestPkg = "example.com/servermod/greet"

// TestBeginReindex_RejectsOnceIndexSuperseded verifies beginReindex's own
// freshness check: it registers (ok=true) against the server's actual
// current index, and refuses (ok=false, nothing registered) once s.idx no
// longer points at that same database — the exact condition
// revalidateIndex's rebuild branch creates via Store(nil) before it ever
// reaches Close (see indexer.go).
func TestBeginReindex_RejectsOnceIndexSuperseded(t *testing.T) {
	s, _, idx, _ := newReindexRaceServer(t)

	if !s.beginReindex(idx) {
		t.Fatal("beginReindex() against the server's own current index = false, want true")
	}
	s.reindexWG.Done()

	s.idx.Store(nil)
	if s.beginReindex(idx) {
		t.Error("beginReindex() after s.idx.Store(nil) = true, want false (must not register against a superseded index)")
	}
}

// Dropping the index, as a rebuild does, closes its database only once every
// registered reindex is done writing to it.
func TestDropIndex_WaitsForRegisteredReindex(t *testing.T) {
	s, _, idx, _ := newReindexRaceServer(t)

	synctest.Test(t, func(t *testing.T) {
		if !s.beginReindex(idx) {
			t.Fatal("beginReindex() = false, want true")
		}
		dropped := make(chan struct{})
		go func() {
			defer close(dropped)
			s.idxMu.Lock()
			defer s.idxMu.Unlock()
			s.dropIndexLocked()
		}()

		synctest.Wait()
		if _, err := idx.db.GetUnit(t.Context(), store.Hash(reindexRaceTestPkg)); err != nil {
			t.Errorf("the database cannot be read while a reindex is registered: %v", err)
		}

		s.reindexWG.Done()
		<-dropped
		// A WaitGroup stays the bubble's until waited for inside it, which a
		// drop that does not wait would leave to the cleanups.
		s.reindexWG.Wait()
		if _, err := idx.db.GetUnit(t.Context(), store.Hash(reindexRaceTestPkg)); err == nil {
			t.Error("the dropped index's database was not closed")
		}
	})
}

// TestReindex_DatabaseClosedExternally_SkipsSilently pins
// reindexDBClosedUnderfoot's own reason to exist: idx.db can be closed by
// code entirely outside this package's control — concretely, a test
// harness that owns the same *store.DB handle newTestServer wires into
// s.idx and closes it via t.Cleanup, exactly as
// TestDidOpenDidChangeReflectedInHover's own fixture does — without ever
// going through revalidateIndex's Store(nil)/reindexWG.Wait()/Close
// sequence beginReindex otherwise serializes against. reindex must still
// treat the resulting persist failure as the same benign, self-healing
// outcome reindexIfStillCurrent's own bail-out is (see its doc): no log
// line (the one difference from an ordinary reindex failure — see
// reindex's own error branch), since a background goroutine logging after
// its owning test has already returned is exactly what panics
// testLogWriter.Write in server_test.go.
func TestReindex_DatabaseClosedExternally_SkipsSilently(t *testing.T) {
	s, ws, idx, buf := newReindexRaceServer(t)

	if err := idx.db.Close(); err != nil {
		t.Fatalf("close idx.db: %v", err)
	}

	// s.idx still points at idx — nothing told the server this specific
	// database handle was closed, exactly like the race this test pins.
	_ = s.reindex(context.Background(), ws, idx, reindexRaceTestPkg)

	if buf.String() != "" {
		t.Errorf("reindex against an externally-closed database logged %q, want silence (self-heals on the next trigger — see reindexDBClosedUnderfoot's doc)", buf.String())
	}
}
