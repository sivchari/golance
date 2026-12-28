package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
	"go.lsp.dev/protocol"
)

// declarationIndexed reports whether resolver's index holds the declaration
// named name in the file at path, as it is on disk.
func declarationIndexed(t *testing.T, resolver *xref.Resolver, path, name string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	pos := identPositionIn(t, path, data, name, 1)
	locs, err := resolver.References(t.Context(), path, int(pos.Line)+1, int(pos.Character)+1, true)
	if err != nil && !errors.Is(err, xref.ErrNoSymbolAt) {
		t.Fatalf("References(%s): %v", name, err)
	}
	return len(locs) > 0
}

// newWorkspaceOnlyServer builds a Server with its workspace populated (so
// s.workspace() is non-nil, as it is by the time handleInitialize calls
// tryWarmOpen/buildIndex) but with no facts index open yet.
func newWorkspaceOnlyServer(t *testing.T) *Server {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	return s
}

// newWorkspaceOnlyServerWithLogBuffer is newWorkspaceOnlyServer with s's own
// logger backed by a buffer instead of t.Logf, so a test can assert on the
// exact text openIndexAfterBuild logs (e.g. the indexer stderr block or the
// errors=N warning) rather than only on s.idx's resulting state.
func newWorkspaceOnlyServerWithLogBuffer(t *testing.T) (*Server, *bytes.Buffer) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	var buf bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	s := New(rpcServer, Options{Logger: log.New(&buf, "", 0)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	return s, &buf
}

// openTestCAS returns a fresh CAS under a temp directory.
func openTestCAS(t *testing.T) *store.CAS {
	t.Helper()
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	return cas
}

// buildTestIndexDB runs a full index.Build for snap into a fresh database
// at dbPath and cas (recording its build fingerprint on success) and
// closes the database.
func buildTestIndexDB(t *testing.T, snap *graph.Snapshot, dbPath string, cas *store.CAS) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: RelativeIndexPaths(snap.Dir())})); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
}

// A build that fails with no earlier database leaves no index.
func TestOpenIndexAfterBuild_NothingToOpen(t *testing.T) {
	s, _ := newWorkspaceOnlyServerWithLogBuffer(t)

	s.openIndexAfterBuild(context.Background(), filepath.Join(t.TempDir(), "index.db"), errors.New("boom"), "", 0)

	if s.idx.Load() != nil {
		t.Error("an index was opened though none was ever built")
	}
}

// What a finished build leaves where there is a database: the index is opened,
// even after a failed build, and what the indexer said reaches the log. A build
// that succeeds forgets the notices of an earlier attempt.
func TestOpenIndexAfterBuild(t *testing.T) {
	for _, tt := range []struct {
		name        string
		waitErr     error
		stderr      string
		statsErrors int
		wantLog     string
		wantNotLog  []string
	}{
		{name: "failed build keeps the earlier database", waitErr: errors.New("boom"), stderr: "indexer stderr"},
		{name: "clean build", wantNotLog: []string{"indexer stderr", "package error(s)"}},
		// A panic in one package does not fail the build.
		{name: "clean exit with stderr", stderr: "panic: something went wrong\n", wantLog: "panic: something went wrong"},
		{name: "package errors", statsErrors: 3, wantLog: "3 package error(s)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, logs := newWorkspaceOnlyServerWithLogBuffer(t)
			dbPath := filepath.Join(t.TempDir(), "index.db")
			buildTestIndexDB(t, s.workspace().snap, dbPath, openTestCAS(t))
			s.status.notice()
			s.status.failBuild()

			s.openIndexAfterBuild(context.Background(), dbPath, tt.waitErr, tt.stderr, tt.statsErrors)

			idx := s.idx.Load()
			if idx == nil {
				t.Fatal("no index was opened")
			}
			requireCASMember(t, casDir(s.workspace().root), dbPath)
			t.Cleanup(func() {
				if err := idx.db.Close(); err != nil {
					t.Errorf("db.Close: %v", err)
				}
			})
			if forgotten := s.status.notice() && s.status.failBuild(); tt.waitErr == nil && !forgotten {
				t.Error("the notices of an earlier attempt were not forgotten")
			}
			got := logs.String()
			if !strings.Contains(got, tt.wantLog) {
				t.Errorf("log = %q, want it to contain %q", got, tt.wantLog)
			}
			for _, not := range tt.wantNotLog {
				if strings.Contains(got, not) {
					t.Errorf("log = %q, want no %q", got, not)
				}
			}
		})
	}
}

func TestTryWarmOpen_MatchingFingerprintOpensDirectly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	if idx, ok := s.tryWarmOpen(root); ok || idx != nil {
		t.Fatalf("tryWarmOpen() before any build = (%v, %v), want (nil, false)", idx, ok)
	}

	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)

	// Registration must succeed before the database is served.
	members := filepath.Join(casDir(root), ".members")
	if err := os.WriteFile(members, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if idx, ok := s.tryWarmOpen(root); ok || idx != nil {
		t.Fatal("tryWarmOpen served an index it could not register")
	}
	// A failed rebuild may leave the same database on disk.
	s.openIndexAfterBuild(t.Context(), dbPath, errors.New("build failed"), "", 0)
	if s.idx.Load() != nil {
		t.Fatal("a failed rebuild exposed an unregistered index")
	}
	if err := os.Remove(members); err != nil {
		t.Fatal(err)
	}

	idx, ok := s.tryWarmOpen(root)
	if !ok || idx == nil {
		t.Fatal("tryWarmOpen() after a matching-fingerprint build = not ok, want ok")
	}
	// A database left by an earlier session may have no membership marker.
	requireCASMember(t, casDir(root), dbPath)
	if err := idx.db.Close(); err != nil {
		t.Errorf("db.Close: %v", err)
	}
}

// TestTryWarmOpen_OpensRegardlessOfFingerprint verifies that a database
// recorded under a different toolchain fingerprint is still opened
// directly: tryWarmOpen no longer gates on the fingerprint (revalidateIndex
// is what catches this and triggers a rebuild, see indexer_test.go's
// TestRevalidateIndex_* below).
func TestTryWarmOpen_OpensRegardlessOfFingerprint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root

	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.PutBuildFingerprint("not-the-running-toolchain"); err != nil {
		t.Fatalf("PutBuildFingerprint: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	idx, ok := s.tryWarmOpen(root)
	if !ok || idx == nil {
		t.Fatal("tryWarmOpen() with a mismatched fingerprint = not ok, want ok")
	}
	if err := idx.db.Close(); err != nil {
		t.Errorf("db.Close: %v", err)
	}
}

func TestTryWarmOpen_LockedSharedIndexClonesIntoPrivateIndex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	sharedDBPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(sharedDBPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, sharedDBPath, cas)
	registerCASMember(t, sharedDBPath, casDir(root))

	held, err := store.Open(sharedDBPath)
	if err != nil {
		t.Fatalf("store.Open (simulated first session): %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })

	idx, ok := s.tryWarmOpen(root)
	if !ok || idx == nil {
		t.Fatal("tryWarmOpen(shared locked) = not ok, want ok via a cloned private index")
	}
	t.Cleanup(func() { _ = idx.db.Close() })

	if !s.usePrivateIndex.Load() {
		t.Error("usePrivateIndex not set after cloning the locked shared index")
	}
	privatePath := s.dbPath(root)
	if privatePath == sharedDBPath {
		t.Fatalf("dbPath() after tryWarmOpen(locked) = %s, want the private path", privatePath)
	}
	if _, err := os.Stat(privatePath); err != nil {
		t.Fatalf("cloned private index file missing: %v", err)
	}
	requireCASMember(t, casDir(root), privatePath)

	if !declarationIndexed(t, idx.resolver, filepath.Join(root, "greet", "greet.go"), "Hello") {
		t.Fatal("the cloned index lacks Hello, want it to resolve exactly as the shared index would")
	}
}

// TestTryWarmOpen_CloneFailureFallsBackToPrivateBuild verifies that a clone
// failure (e.g. an unwritable destination) does not wedge the session: it
// falls back to today's behavior — usePrivateIndex sticky, tryWarmOpen
// reporting ok=false so the caller (buildIndexLocked) runs a full private
// build instead.
func TestTryWarmOpen_CloneFailureFallsBackToPrivateBuild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	sharedDBPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(sharedDBPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, sharedDBPath, cas)

	held, err := store.Open(sharedDBPath)
	if err != nil {
		t.Fatalf("store.Open (simulated first session): %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })

	orig := cloneSharedIndex
	cloneSharedIndex = func(string, string) error { return errors.New("simulated clone failure") }
	t.Cleanup(func() { cloneSharedIndex = orig })

	idx, ok := s.tryWarmOpen(root)
	if ok || idx != nil {
		t.Fatalf("tryWarmOpen(clone failure) = (%v, %v), want (nil, false)", idx, ok)
	}
	if !s.usePrivateIndex.Load() {
		t.Error("usePrivateIndex not set after a failed clone attempt")
	}
	privatePath := s.dbPath(root)
	if _, err := os.Stat(privatePath); !os.IsNotExist(err) {
		t.Errorf("cloned private index file exists despite clone failure: err = %v, want IsNotExist", err)
	}
}

// gitAddAndCommitAll stages every file under dir and commits it, unlike
// repokey_test.go's gitCommitEmpty (--allow-empty, nothing ever staged):
// the sibling-seeding tests below need a real, non-empty tree checked out
// identically into both a git worktree pair's roots.
func gitAddAndCommitAll(t *testing.T, dir string) {
	t.Helper()
	runGitCmd(t, dir, exec.Command("git", "add", "-A"))
	runGitCmd(t, dir, exec.Command("git", "-c", "user.email=test@golance.test", "-c", "user.name=test", "commit", "-q", "-m", "init"))
}

// gitRepoWithModuleWorktree creates a git repository containing a minimal
// committed Go module (populateTempModule) plus a second linked worktree of
// it — a byte-identical sibling checkout of the same repository (both
// resolve to the same repoKey/casDir, both RelativeIndexPaths=true; see
// repokey_test.go's TestRepoKey_WorktreesShareOneCASButNotIndexDB) — for
// tests exercising trySeedFromSibling against a REAL relative-path root
// rather than testdata/module's incidental nesting inside golance's own
// repository.
func gitRepoWithModuleWorktree(t *testing.T) (mainRoot, otherRoot string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	mainRoot = filepath.Join(base, "main")
	if err := os.MkdirAll(mainRoot, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", mainRoot, err)
	}
	populateTempModule(t, mainRoot)
	gitInit(t, mainRoot)
	gitAddAndCommitAll(t, mainRoot)
	otherRoot = gitWorktreeAddOther(t, mainRoot)
	return mainRoot, otherRoot
}

func requireCASMember(t *testing.T, dir, path string) {
	t.Helper()
	members, err := store.CASMembers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(members, path) {
		t.Errorf("CASMembers(%s) = %v, want it to include %s", dir, members, path)
	}
}

// registerCASMember replicates the registration performed by the indexer.
func registerCASMember(t *testing.T, dbPath, casDirPath string) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dbPath, err)
	}
	if err := db.PutCASDir(casDirPath); err != nil {
		t.Fatalf("PutCASDir: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
}

// coldCheckoutBesideIndexed returns a server over a worktree with no index of
// its own, whose sibling worktree has one: its shared one, or else one private
// to a session.
func coldCheckoutBesideIndexed(t *testing.T, private bool) (s *Server, root string) {
	t.Helper()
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
	sibling := indexDBFile(mainRoot)
	if private {
		sibling = privateDBPath(indexDBFile(mainRoot), "some-other-session")
	}
	buildTestIndexDB(t, mainSnap, sibling, mainCAS)
	registerCASMember(t, sibling, casDir(mainRoot))

	otherSnap, err := graph.Load(graph.Options{Dir: otherRoot}, "./...")
	if err != nil {
		t.Fatalf("graph.Load(other): %v", err)
	}
	return newWorkspaceOnlyServerAt(t, otherRoot, otherSnap), otherRoot
}

// A checkout with no index of its own starts from its sibling worktree's.
func TestTryWarmOpen_ColdStartSeedsFromSiblingCheckout(t *testing.T) {
	s, root := coldCheckoutBesideIndexed(t, false)

	idx, ok := s.tryWarmOpen(root)
	if !ok || idx == nil {
		t.Fatal("tryWarmOpen did not seed from the sibling")
	}
	t.Cleanup(func() { _ = idx.db.Close() })
	if !idx.seeded {
		t.Error("idx.seeded = false, want true")
	}
	if _, err := os.Stat(indexDBFile(root)); err != nil {
		t.Fatalf("no index at the checkout's own path: %v", err)
	}
	requireCASMember(t, casDir(root), indexDBFile(root))
	if !declarationIndexed(t, idx.resolver, filepath.Join(root, "greet", "greet.go"), "Hello") {
		t.Fatal("the seeded index lacks Hello, want it to resolve exactly as the sibling's own index would")
	}
}

// An index private to a session is never seeded from, and a failed clone leaves
// nothing behind, so that a full build follows.
func TestTryWarmOpen_ColdStartNotSeeded(t *testing.T) {
	for _, tt := range []struct {
		name                string
		private, cloneFails bool
	}{
		{name: "private sibling index", private: true},
		{name: "clone fails", cloneFails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, root := coldCheckoutBesideIndexed(t, tt.private)
			if tt.cloneFails {
				orig := cloneSharedIndex
				cloneSharedIndex = func(string, string) error { return errors.New("simulated seed clone failure") }
				t.Cleanup(func() { cloneSharedIndex = orig })
			}

			if idx, ok := s.tryWarmOpen(root); ok || idx != nil {
				t.Fatalf("tryWarmOpen = (%v, %v), want (nil, false)", idx, ok)
			}
			if _, err := os.Stat(indexDBFile(root)); !os.IsNotExist(err) {
				t.Errorf("an index was left behind: err = %v", err)
			}
		})
	}
}

// TestTryWarmOpen_ColdStartNoSeedingForNonRepoRoot verifies that a cold
// start never seeds for a root whose index would store absolute paths
// (RelativeIndexPaths false): a sibling's relative-path database, cloned
// here, would resolve every file to the WRONG checkout's own filesystem
// location.
func TestTryWarmOpen_ColdStartNoSeedingForNonRepoRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	populateTempModule(t, root)
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	if RelativeIndexPaths(root) {
		t.Fatal("test root is unexpectedly inside a git repository; RelativeIndexPaths(root) = true, want false")
	}
	s := newWorkspaceOnlyServerAt(t, root, snap)

	// Register a sibling anyway, to prove it is never even considered.
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	siblingPath := filepath.Join(t.TempDir(), "sibling.db")
	buildTestIndexDB(t, snap, siblingPath, cas)
	registerCASMember(t, siblingPath, casDir(root))

	idx, ok := s.tryWarmOpen(root)
	if ok || idx != nil {
		t.Fatalf("tryWarmOpen(non-repo root, sibling registered) = (%v, %v), want (nil, false)", idx, ok)
	}
}

// TestTryWarmOpen_ColdStartSeedCloneFailureFallsThrough verifies that a
// seed clone failure does not wedge the cold start: it reports ok=false,
// leaving nothing behind at this root's own dbPath, so the caller
// (buildIndex) falls through to today's ordinary full build.
func TestTryWarmOpen_ColdStartSeedCloneFailureFallsThrough(t *testing.T) {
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

	orig := cloneSharedIndex
	cloneSharedIndex = func(string, string) error { return errors.New("simulated seed clone failure") }
	t.Cleanup(func() { cloneSharedIndex = orig })

	idx, ok := s.tryWarmOpen(otherRoot)
	if ok || idx != nil {
		t.Fatalf("tryWarmOpen(seed clone failure) = (%v, %v), want (nil, false)", idx, ok)
	}
	if _, err := os.Stat(indexDBFile(otherRoot)); !os.IsNotExist(err) {
		t.Errorf("seeded index file exists despite clone failure: err = %v, want IsNotExist", err)
	}
}

// TestChooseIndexRevalidateAction_SeededUsesHigherThreshold verifies that a
// seeded index (see trySeedFromSibling) gets indexSeededRepairThreshold's
// higher ceiling instead of indexRepairThreshold's ordinary one: a freshly
// seeded index's staleness is a branch diff, often exceeding the everyday
// same-branch threshold, and falling back to a full rebuild in that case
// would waste the seed's own head start.
func TestChooseIndexRevalidateAction_SeededUsesHigherThreshold(t *testing.T) {
	below := make([]string, indexSeededRepairThreshold)
	for i := range below {
		below[i] = fmt.Sprintf("pkg%d", i)
	}
	above := make([]string, indexSeededRepairThreshold+1)
	for i := range above {
		above[i] = fmt.Sprintf("pkg%d", i)
	}

	if got := chooseIndexRevalidateAction(below, false, true); got != indexRevalidateRepair {
		t.Errorf("chooseIndexRevalidateAction(%d stale, seeded) = %v, want indexRevalidateRepair at exactly indexSeededRepairThreshold=%d", len(below), got, indexSeededRepairThreshold)
	}
	if got := chooseIndexRevalidateAction(above, false, true); got != indexRevalidateRebuild {
		t.Errorf("chooseIndexRevalidateAction(%d stale, seeded) = %v, want indexRevalidateRebuild once the stale count exceeds indexSeededRepairThreshold=%d", len(above), got, indexSeededRepairThreshold)
	}
	if got := chooseIndexRevalidateAction(below, false, false); got != indexRevalidateRebuild {
		t.Errorf("chooseIndexRevalidateAction(%d stale, unseeded) = %v, want indexRevalidateRebuild: unseeded keeps indexRepairThreshold=%d, unaffected by the seeded ceiling", len(below), got, indexRepairThreshold)
	}
}

// TestRevalidateIndex_UnchangedKeepsWarmOpenHandle verifies that when
// nothing has changed since the database was built, revalidateIndex leaves
// the warm-opened *indexState installed (same pointer identity — no
// close-and-rebuild churn) rather than launching a rebuild.
func TestRevalidateIndex_UnchangedKeepsWarmOpenHandle(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)

	idx, ok := s.tryWarmOpen(root)
	if !ok {
		t.Fatal("tryWarmOpen() = not ok, want ok")
	}
	s.idx.Store(idx)
	t.Cleanup(func() { _ = idx.db.Close() })

	s.revalidateIndex(context.Background(), root)

	got := s.idx.Load()
	if got != idx {
		t.Errorf("s.idx after revalidateIndex = %p, want the original warm-opened %p (unchanged should not rebuild)", got, idx)
	}
}

// The check after initialize and the one a watched change starts both call
// revalidateIndex; s.idxMu lets only one of them close, build and install the
// index at a time.
func TestRevalidateIndex_SerializedAgainstConcurrentCaller(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	dbPath := s.dbPath(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	// An empty database is stale as a whole, so every caller has to rebuild.
	s.openIndexAfterBuild(context.Background(), dbPath, nil, "", 0)
	t.Cleanup(s.dropIndexLocked)

	// A build marks itself as running, and notes one already marked.
	dir := t.TempDir()
	builds := filepath.Join(dir, "builds")
	original := indexerCommand
	t.Cleanup(func() { indexerCommand = original })
	indexerCommand = func(ctx context.Context, _ string) *exec.Cmd {
		const script = `if mkdir "$0"; then echo alone >>"$1"; rmdir "$0"; else echo overlapping >>"$1"; fi`
		return exec.CommandContext(ctx, "sh", "-c", script, filepath.Join(dir, "running"), builds) //nolint:gosec // a fixed script; the arguments are test temp paths
	}

	var callers sync.WaitGroup
	for range 2 {
		callers.Go(func() { s.revalidateIndex(context.Background(), root) })
	}
	callers.Wait()

	got, err := os.ReadFile(builds)
	if err != nil {
		t.Fatalf("read the builds: %v", err)
	}
	if string(got) != "alone\nalone\n" {
		t.Errorf("builds = %q, want two, one after the other", got)
	}
}

// Canceling the session's context has to end an indexer in flight, which only
// a command made with exec.CommandContext does.
func TestSpawnIndexer_BoundToContext(t *testing.T) {
	cmd := spawnIndexer(context.Background(), "golance-indexer-test-placeholder")
	if cmd.Cancel == nil {
		t.Fatal("the command has no Cancel func, so it was not made with exec.CommandContext")
	}
}

// TestIndexStatsMessage verifies indexStatsMessage's parsing of the
// indexer subprocess's final "STATS ..." stdout line (see cmd/golance's
// indexer entry point), including that it rejects anything else
// relayIndexOutput might read off the same stream.
func TestIndexStatsMessage(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		wantMsg  string
		wantErrs int
		wantOK   bool
	}{
		{
			name:     "typical build",
			line:     "STATS processed=3 skipped=40 errors=0 typechecked=1",
			wantMsg:  "1 type-checked, 2 resolved from cache, 40 unchanged, 0 error(s)",
			wantErrs: 0,
			wantOK:   true,
		},
		{
			name:     "CAS-hit-only build",
			line:     "STATS processed=1 skipped=2 errors=0 typechecked=0",
			wantMsg:  "0 type-checked, 1 resolved from cache, 2 unchanged, 0 error(s)",
			wantErrs: 0,
			wantOK:   true,
		},
		{
			name:     "build with package errors",
			line:     "STATS processed=5 skipped=10 errors=2 typechecked=5",
			wantMsg:  "5 type-checked, 0 resolved from cache, 10 unchanged, 2 error(s)",
			wantErrs: 2,
			wantOK:   true,
		},
		{
			name:   "progress line",
			line:   "PROGRESS 2 3",
			wantOK: false,
		},
		{
			name:   "empty line",
			line:   "",
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, errs, ok := indexStatsMessage(tt.line)
			if ok != tt.wantOK {
				t.Fatalf("indexStatsMessage(%q) ok = %v, want %v", tt.line, ok, tt.wantOK)
			}
			if ok && msg != tt.wantMsg {
				t.Errorf("indexStatsMessage(%q) msg = %q, want %q", tt.line, msg, tt.wantMsg)
			}
			if ok && errs != tt.wantErrs {
				t.Errorf("indexStatsMessage(%q) errs = %d, want %d", tt.line, errs, tt.wantErrs)
			}
		})
	}
}

// newNotifyCaptureServer builds a workspace-only Server exactly like
// newWorkspaceOnlyServer, wired over an rpc.Server whose outbound
// notifications land in the returned buffer instead of nowhere — for
// asserting on exactly which $/progress or window/* notifications a call
// sends. Mirrors TestResolverOrWarn_UsesLogMessageNotShowMessage's own
// pattern: Serve is run to completion over an already-closed pipe first, so
// its later Notify calls have a clean happens-before edge into out with
// nothing left concurrent.
func newNotifyCaptureServer(t *testing.T) (*Server, *bytes.Buffer) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "module"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}

	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	s.setWorkspace(root, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	return s, &out
}

// The progress of a build is left open for the caller, which ends it once the
// index is installed: ended when the indexer's output closes, a client would
// ask an index that is not there yet.
func TestRelayIndexOutput_LeavesTheProgressOpen(t *testing.T) {
	s, out := newNotifyCaptureServer(t)

	r := strings.NewReader("PROGRESS 1 2\nPROGRESS 2 2\nSTATS processed=2 skipped=0 errors=0 typechecked=2\n")
	statsErrors, progress, summary := s.relayIndexOutput(r, func([]byte) {})
	if statsErrors != 0 || progress == nil || summary == "" {
		t.Fatalf("relayIndexOutput() = (%d, %v, %q), want (0, non-nil, non-empty)", statsErrors, progress, summary)
	}
	if strings.Contains(out.String(), summary) {
		t.Errorf("relayIndexOutput() ended the progress: %q", out.String())
	}
}

// The count of packages with errors is read from the indexer's STATS line, past
// lines longer than a scanner takes by default. A line past the limit ends the
// reading, and the log says that this is why.
func TestRelayIndexOutput_StatsErrors(t *testing.T) {
	const stats = "STATS processed=2 skipped=0 errors=4 typechecked=2\n"
	for _, tt := range []struct {
		name    string
		output  string
		want    int
		wantLog string
	}{
		{name: "STATS line", output: "PROGRESS 1 2\nPROGRESS 2 2\n" + stats, want: 4},
		{name: "no STATS line", output: "PROGRESS 1 2\n"},
		{name: "long line", output: strings.Repeat("x", 100*1024) + "\nPROGRESS 1 2\n" + stats, want: 4},
		{name: "line past the limit", output: "PROGRESS 1 2\n" + strings.Repeat("x", 2<<20) + "\n" + stats, wantLog: "progress line exceeded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, logs := newWorkspaceOnlyServerWithLogBuffer(t)
			if got, _, _ := s.relayIndexOutput(strings.NewReader(tt.output), func([]byte) {}); got != tt.want {
				t.Errorf("relayIndexOutput() = %d, want %d", got, tt.want)
			}
			if got := logs.String(); !strings.Contains(got, tt.wantLog) {
				t.Errorf("log = %q, want it to contain %q", got, tt.wantLog)
			}
		})
	}
}

// TestCompareIndex_MismatchedFingerprint verifies that a stale
// database (here, a mismatched toolchain fingerprint) is reported via
// compareIndex's wholeDBStale return — the whole-database short
// circuit revalidateIndex uses to route straight to a full rebuild (not
// exercised directly here: buildIndex launches a real subprocess, which is
// out of scope for a unit test — see the e2e suite for full-process
// coverage) rather than a per-package targeted repair, since ReindexPackages never
// writes a build fingerprint (see index.CompareStale's own doc).
func TestCompareIndex_MismatchedFingerprint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, dbPath, cas)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.PutBuildFingerprint("not-the-running-toolchain"); err != nil {
		t.Fatalf("PutBuildFingerprint: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	idx, ok := s.tryWarmOpen(root)
	if !ok {
		t.Fatal("tryWarmOpen() = not ok, want ok")
	}
	s.idx.Store(idx)
	t.Cleanup(func() { _ = idx.db.Close() })

	pkgs, wholeDBStale, _ := s.compareIndex(context.Background())
	if !wholeDBStale {
		t.Error("compareIndex() wholeDBStale = false, want true for a mismatched toolchain fingerprint")
	}
	if len(pkgs) != 0 {
		t.Errorf("compareIndex() pkgs = %v, want empty when wholeDBStale", pkgs)
	}
}

// TestRevalidateIndex_TargetedRepairFixesMissingPackageWithoutFullRebuild
// verifies GAP 1/D3's repair path end to end: a package that was never
// built into the warm-opened database (its UnitPointer missing entirely —
// the same state a worktree's self-healed snapshot exposes for a package
// its earlier, wrong snapshot never even listed) is fixed in place, and
// s.idx's own pointer identity is left unchanged — proof this went through
// repairIndexPackagesLocked, not a close-and-rebuild.
func TestRevalidateIndex_TargetedRepairFixesMissingPackageWithoutFullRebuild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writeTempFile(t, dir, "go.mod", "module example.com/repairtest\n\ngo 1.26\n")
	aDir := filepath.Join(dir, "pkga")
	if err := os.MkdirAll(aDir, 0o750); err != nil {
		t.Fatalf("mkdir pkga: %v", err)
	}
	writeTempFile(t, aDir, "pkga.go", "package pkga\n\n// V returns 1.\nfunc V() int { return 1 }\n")

	snapBeforeB, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load (before pkgb exists): %v", err)
	}

	dbPath := indexDBFile(dir)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(dir))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	// Builds a database that has never even heard of pkgb — the same state
	// a stale/superseded snapshot (GAP 1) leaves behind, distinct from a
	// package whose content merely changed.
	buildTestIndexDB(t, snapBeforeB, dbPath, cas)

	bDir := filepath.Join(dir, "pkgb")
	if err := os.MkdirAll(bDir, 0o750); err != nil {
		t.Fatalf("mkdir pkgb: %v", err)
	}
	writeTempFile(t, bDir, "pkgb.go", "package pkgb\n\n// W returns 2.\nfunc W() int { return 2 }\n")
	fullSnap, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load (with pkgb): %v", err)
	}
	if _, ok := fullSnap.Packages["example.com/repairtest/pkgb"]; !ok {
		t.Fatal("pkgb missing from fullSnap; test setup is wrong")
	}

	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	s.setWorkspace(dir, fullSnap)
	stopWorkspaceEngineOnCleanup(t, s)

	idx, ok := s.tryWarmOpen(dir)
	if !ok {
		t.Fatal("tryWarmOpen() = not ok, want ok")
	}
	s.idx.Store(idx)
	t.Cleanup(func() { _ = idx.db.Close() })

	s.revalidateIndex(context.Background(), dir)

	got := s.idx.Load()
	if got != idx {
		t.Errorf("s.idx after revalidateIndex = %p, want the original warm-opened %p (a targeted repair must not close-and-rebuild)", got, idx)
	}
	if _, err := got.db.GetUnit(context.Background(), store.Hash("example.com/repairtest/pkgb")); err != nil {
		t.Fatalf("GetUnit(pkgb) after revalidateIndex: %v (want its facts repaired in place)", err)
	}
	if !declarationIndexed(t, idx.resolver, filepath.Join(dir, "pkgb", "pkgb.go"), "W") {
		t.Fatal("pkgb's W is not indexed after the repair, want its facts queryable exactly like a normally-built package")
	}
}

// TestRepairIndexPackagesLocked_ReportsFailureViaLogMessage is a regression
// test for Finding H2: revalidateIndex's cold-start self-heal repair pass
// used to leave the only trace of a package it failed to repair in the
// server's own log file (s.reindex's internal s.logger.Printf) -- nothing a
// client, or a user who never opens that log, could ever see. pkgb starts
// out stale exactly like TestRevalidateIndex_TargetedRepairFixesMissingPackageWithoutFullRebuild
// (a UnitPointer missing entirely from the warm-opened database), but its
// own source file is removed from disk before the repair runs, forcing
// index.ReindexPackages to fail for a real reason (a read error, not a type error —
// a type error records a diagnostic and still counts as success), so the
// repair must now report that failure to the client via window/logMessage.
func TestRepairIndexPackagesLocked_ReportsFailureViaLogMessage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writeTempFile(t, dir, "go.mod", "module example.com/repairfailtest\n\ngo 1.26\n")
	aDir := filepath.Join(dir, "pkga")
	if err := os.MkdirAll(aDir, 0o750); err != nil {
		t.Fatalf("mkdir pkga: %v", err)
	}
	writeTempFile(t, aDir, "pkga.go", "package pkga\n\n// V returns 1.\nfunc V() int { return 1 }\n")

	snapBeforeB, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load (before pkgb exists): %v", err)
	}

	dbPath := indexDBFile(dir)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(dir))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snapBeforeB, dbPath, cas)

	bDir := filepath.Join(dir, "pkgb")
	if err := os.MkdirAll(bDir, 0o750); err != nil {
		t.Fatalf("mkdir pkgb: %v", err)
	}
	pkgbFile := writeTempFile(t, bDir, "pkgb.go", "package pkgb\n\n// W returns 2.\nfunc W() int { return 2 }\n")
	fullSnap, err := graph.Load(graph.Options{Dir: dir}, "./...")
	if err != nil {
		t.Fatalf("graph.Load (with pkgb): %v", err)
	}
	if _, ok := fullSnap.Packages["example.com/repairfailtest/pkgb"]; !ok {
		t.Fatal("pkgb missing from fullSnap; test setup is wrong")
	}

	// pkgb is still known to fullSnap (compareIndex flags it exactly
	// as the successful-repair test above does, from the snapshot/database
	// mismatch alone), but its own file is now gone from disk -- forcing the
	// repair itself to fail for real instead of merely recording a
	// type-check diagnostic.
	if err := os.Remove(pkgbFile); err != nil {
		t.Fatalf("remove pkgb.go: %v", err)
	}

	var out bytes.Buffer
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	serveOpen(t, rpcServer, &out)

	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	s.setWorkspace(dir, fullSnap)
	stopWorkspaceEngineOnCleanup(t, s)

	idx, ok := s.tryWarmOpen(dir)
	if !ok {
		t.Fatal("tryWarmOpen() = not ok, want ok")
	}
	s.idx.Store(idx)
	t.Cleanup(func() { _ = idx.db.Close() })

	s.revalidateIndex(context.Background(), dir)

	written := out.String()
	if !strings.Contains(written, protocol.MethodWindowLogMessage) {
		t.Errorf("revalidateIndex did not send %s for the failed repair: %q", protocol.MethodWindowLogMessage, written)
	}
	if !strings.Contains(written, "pkgb") {
		t.Errorf("revalidateIndex's failure notice did not name the failed package (pkgb): %q", written)
	}
}

// TestRevalidateIndex_LargeStaleSetFallsBackToFullRebuild verifies
// chooseIndexRevalidateAction's threshold gate: once the stale set exceeds
// indexRepairThreshold, revalidateIndex must choose a full rebuild rather
// than a targeted repair, even though the whole database is not stale.
// Asserted at the decision level (chooseIndexRevalidateAction), not by
// driving revalidateIndex's actual rebuild branch end to end: that
// launches a real indexer subprocess via os.Executable(), which in a `go
// test` binary is the test binary itself — not cmd/golance's indexer mode
// — so letting it run here would at best hang and at worst recursively
// re-execute this very test suite. workspace.go's workspaceReadyRefreshes
// documents the same "test the decision, not the dispatch" split for an
// analogous reason.
func TestRevalidateIndex_LargeStaleSetFallsBackToFullRebuild(t *testing.T) {
	old := indexRepairThreshold
	indexRepairThreshold = 1
	t.Cleanup(func() { indexRepairThreshold = old })

	pkgs := []string{"a", "b"}
	if got := chooseIndexRevalidateAction(pkgs, false, false); got != indexRevalidateRebuild {
		t.Errorf("chooseIndexRevalidateAction(%d stale, wholeDBStale=false) = %v, want indexRevalidateRebuild once the stale count exceeds indexRepairThreshold=%d", len(pkgs), got, indexRepairThreshold)
	}
	if got := chooseIndexRevalidateAction(pkgs[:1], false, false); got != indexRevalidateRepair {
		t.Errorf("chooseIndexRevalidateAction(%d stale, wholeDBStale=false) = %v, want indexRevalidateRepair at exactly indexRepairThreshold=%d", 1, got, indexRepairThreshold)
	}
}

// TestOpenIndexAfterBuild_LockedSharedIndexFallsBackToPrivateIndex is a
// regression test for the multi-editor scenario: a second live session
// finding the shared per-root index locked must not simply go without
// cross-reference features for the rest of the session. It simulates a
// first session already holding the shared database's lock, verifies
// openIndexAfterBuild reports locked=true for it (never installing s.idx),
// then drives the same recovery buildIndexLocked performs — switchToPrivateIndex
// followed by a build against the now-private dbPath — entirely in-process
// (via index.Build, not a real indexer subprocess: see buildTestIndexDB),
// and asserts the resulting index is fully usable.
func TestOpenIndexAfterBuild_LockedSharedIndexFallsBackToPrivateIndex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	sharedDBPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(sharedDBPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	// Simulate a first live session already holding the shared database's
	// exclusive lock (see store.Open's doc).
	held, err := store.Open(sharedDBPath)
	if err != nil {
		t.Fatalf("store.Open (simulated first session): %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })

	locked := s.openIndexAfterBuild(context.Background(), sharedDBPath, nil, "", 0)
	if !locked {
		t.Fatal("openIndexAfterBuild(shared, locked by another session) locked = false, want true")
	}
	if idx := s.idx.Load(); idx != nil {
		t.Fatal("s.idx installed from a locked open attempt; want nil")
	}

	s.switchToPrivateIndex()
	if !s.usePrivateIndex.Load() {
		t.Fatal("usePrivateIndex not set after switchToPrivateIndex")
	}

	privateDBPath := s.dbPath(root)
	if privateDBPath == sharedDBPath {
		t.Fatalf("dbPath() after switchToPrivateIndex = %s, want a different, private path", privateDBPath)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, privateDBPath, cas)

	locked = s.openIndexAfterBuild(context.Background(), privateDBPath, nil, "", 0)
	if locked {
		t.Fatal("openIndexAfterBuild(private) locked = true, want false")
	}
	idx := s.idx.Load()
	if idx == nil {
		t.Fatal("s.idx is nil after installing the session-private index")
	}
	t.Cleanup(func() { _ = idx.db.Close() })

	if !declarationIndexed(t, idx.resolver, filepath.Join(root, "greet", "greet.go"), "Hello") {
		t.Fatal("the session-private index lacks Hello, want it to resolve exactly as the shared index would")
	}
}

// TestStop_RemovesPrivateIndexFiles verifies that Stop removes a session's
// own private index database (see privateDBPath) once it has fallen
// back to one, so a crashed-free session never leaks these files.
func TestStop_RemovesPrivateIndexFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root
	snap := s.workspace().snap

	s.switchToPrivateIndex()
	privateDBPath := s.dbPath(root)
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, snap, privateDBPath, cas)

	if s.openIndexAfterBuild(context.Background(), privateDBPath, nil, "", 0) {
		t.Fatal("openIndexAfterBuild(private) locked = true, want false")
	}
	if s.idx.Load() == nil {
		t.Fatal("s.idx is nil after installing the session-private index")
	}
	if _, err := os.Stat(privateDBPath); err != nil {
		t.Fatalf("private index file missing before Stop: %v", err)
	}

	s.Stop()

	if _, err := os.Stat(privateDBPath); !os.IsNotExist(err) {
		t.Fatalf("private index file still exists after Stop: err=%v, want IsNotExist", err)
	}
}

// TestCleanupOrphanedPrivateIndexes verifies that an ownerless private
// index file (its lock immediately acquirable — the signature of a
// crashed session's leftover, see store.TryClaimAbandoned) is removed,
// while the shared index file and a private index file still genuinely
// locked by another live session are both left untouched.
func TestCleanupOrphanedPrivateIndexes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := newWorkspaceOnlyServer(t)
	root := s.workspace().root

	sharedDBPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(sharedDBPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	// The shared file: its name never contains privateIndexInfix, so the
	// cleanup glob must never even consider it, let alone remove it.
	if err := os.WriteFile(sharedDBPath, []byte("shared"), 0o600); err != nil {
		t.Fatalf("write shared decoy file: %v", err)
	}

	// An orphaned private index: created, then its lock released (no
	// process holds it anymore), simulating a crashed prior session.
	orphanPath := privateDBPath(indexDBFile(root), "orphan-session")
	orphanDB, err := store.Open(orphanPath)
	if err != nil {
		t.Fatalf("store.Open (orphan): %v", err)
	}
	if err := orphanDB.Close(); err != nil {
		t.Fatalf("close orphan db: %v", err)
	}

	// A private index still genuinely in use by another live session.
	livePath := privateDBPath(indexDBFile(root), "live-session")
	liveDB, err := store.Open(livePath)
	if err != nil {
		t.Fatalf("store.Open (live): %v", err)
	}
	t.Cleanup(func() { _ = liveDB.Close() })

	s.cleanupOrphanedPrivateIndexes(root)

	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Errorf("orphaned private index not removed: err=%v, want IsNotExist", err)
	}
	if _, err := os.Stat(sharedDBPath); err != nil {
		t.Errorf("shared index file was touched by cleanup (must never be): %v", err)
	}
	if _, err := os.Stat(livePath); err != nil {
		t.Errorf("locked private index (still in use by a live session) was removed: %v", err)
	}
}
