package graph

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// cacheVersion guards against loading a diskCache written by an older
// golance build whose Package shape is missing a field a newer one now
// relies on — in particular Package.Name, added for unimported-completion
// candidates: LoadCache from an old cache would otherwise silently succeed
// with every package's Name empty (a zero-value JSON field is
// indistinguishable from "actually blank"), leaving unimported completion
// quietly broken until something else happens to trigger a full reload
// (see Stale, which only watches go.mod/go.sum/go.work — a Name-less cache
// is not "stale" by that definition). Bump this whenever diskCache's shape
// changes in a way an old cache cannot satisfy.
//
// v3: Load now requests test variants (Config.Tests, see Load's doc), so an
// old cache's Packages map is missing every test-only dependency (e.g.
// "testing", "testify") entirely, and every Package.TestImports is
// zero-valued rather than genuinely empty — the same
// indistinguishable-from-blank problem Package.Name had, now for the whole
// graph completeness fix this version exists to deliver.
//
// v4: CacheFile is now keyed by RepoKey(root) rather than root itself, so
// every worktree of one git repository shares a single cache file (see
// CacheFile's doc), and every stored Package.Dir/GoFiles/ExportFile that
// falls under the SAVING worktree's own root is written relative to it
// (relPath) and rejoined onto the LOADING (current) root at LoadCache time
// (absPath) — see toDiskPackages/fromDiskPackages. A pre-v4 cache's paths
// are plain absolute strings for whichever single worktree wrote them and
// would resolve to nonsense joined onto a different root, so it cannot be
// reused here even though the JSON shape is otherwise compatible.
//
// v5: Package.ExportFile is gone (see internal/depexport's package doc for
// what replaced `go list -export` entirely); a pre-v5 cache's Packages map
// still carries populated ExportFile strings that would silently decode
// into a JSON field nothing reads anymore. Harmless on its own, but bumped
// anyway so an old, ExportFile-shaped cache is never treated as
// interchangeable with a new one purely by coincidence of an unrelated
// field being ignored.
//
// v6: LoadCache now additionally rejects a cache whose ModuleDigest (see
// its own doc) does not match the LOADING root's current go.mod/go.sum/
// go.work/go.work.sum content, or whose BuildFlagsFP does not match a
// freshly recomputed buildFlagsFingerprint for the current process — not
// just the ones diskCache happens to remember (see LoadCache and
// moduleContentDigest's own docs for why Stale's mtime check alone is not
// enough for a cache SHARED across worktrees on possibly different
// branches). A pre-v6 cache's ModuleDigest unmarshals to "", which cannot
// coincidentally equal a real digest, so LoadCache would already reject it
// on that check alone; bumping the version anyway makes that one guaranteed
// reload explicit rather than incidental, per this const's own "bump
// whenever diskCache's shape changes" policy above.
//
// v7: Package gained TestGoFiles and IgnoredFiles, the go command's decision
// on which files of a directory are part of its package; an older cache
// would report every package as having no in-package tests.
//
// v8: Package gained Errors, without which an import cycle and a package
// whose files are all excluded could not be told apart from other failures.
//
// v9: the toolchain of the load is recorded, without which a cache was served
// with the standard library of a toolchain no longer in use.
//
// v10: internal packages only a generated test main imports are no longer part
// of the graph, which an older cache still holds.
const cacheVersion = 10

// diskCache is the on-disk JSON envelope for a persisted Snapshot. Patterns
// and BuildFlags are folded into the cache key: LoadCache refuses to serve
// a cache built for a different pattern set or BuildFlags, since either
// changes what packages.Load would compute.
//
// TODO(v0.1): //go:embed footprint tracking (gopls-lazy graph.go's
// embedFiles/embedPrefixes) is not ported; a non-Go file change under an
// embed pattern will not invalidate the cache.
type diskCache struct {
	Version    int      `json:"version"`
	Patterns   []string `json:"patterns"`
	BuildFlags []string `json:"buildFlags,omitempty"`
	// BuildFlagsFP is snap.BuildFlagsFingerprint() as computed by the Load
	// call that produced the saved Snapshot (see buildFlagsFingerprint) —
	// round-tripped so a cache hit still carries it, rather than silently
	// reverting to "" (the empty value a cache written before this field
	// existed unmarshals into, self-healing on that cache's next real Load).
	BuildFlagsFP string              `json:"buildFlagsFP,omitempty"`
	Toolchain    Toolchain           `json:"toolchain"`
	Packages     map[string]*Package `json:"packages"`
	// LoadedAt is when the go command that produced Packages started (see
	// Package.Excluded).
	LoadedAt time.Time `json:"loadedAt"`
	// ModuleFiles records, keyed by path RELATIVE to the saving worktree's
	// own root (mirroring Packages' own relPath treatment — see
	// cacheVersion's v4 note), which of moduleFiles(root) existed when this
	// cache was saved — see Stale's doc for why this is needed to detect one
	// of those files being deleted, not just modified. Absent (a cache
	// written before this field existed) is treated as "none existed": such
	// a cache simply cannot detect a deletion that happened before its own
	// next rebuild, rather than producing a false positive.
	ModuleFiles map[string]bool `json:"moduleFiles,omitempty"`
	// ModuleDigest is moduleContentDigest(root) as computed by the
	// SaveCache call that produced this cache, over the SAVING worktree's
	// own go.mod/go.sum/go.work/go.work.sum bytes — checked by LoadCache
	// against the LOADING worktree's own current digest before a shared
	// cache (see CacheFile) is ever trusted, closing the gap Stale's
	// mtime-only check leaves for two worktrees on different branches with
	// unrelated module content (see moduleContentDigest's own doc).
	ModuleDigest string `json:"moduleDigest,omitempty"`
	// ConfigKey is the saved Snapshot's Options.ConfigKey, "" for the default
	// configuration.
	ConfigKey string `json:"configKey,omitempty"`
}

// RepoKey returns the identity graph's cache uses to decide whether root's
// on-disk graph cache (see CacheFile) is shared with other worktrees:
// the absolute, symlink-resolved path of `git rev-parse --git-common-dir`
// run in root, when root is inside a git repository — every worktree of the
// same repository shares this one key, since --git-common-dir always
// resolves to the same directory regardless of which worktree it is run
// from — or root itself, with shared=false, otherwise (a plain non-git
// workspace, which keeps its own private cache exactly as golance behaved
// before worktree sharing existed; there is nothing to share, and no
// benefit to paying the relative-path bookkeeping for it).
//
// Mirrors internal/server's own (private) repoKey 1:1 — that package wraps
// this one rather than keeping an independent implementation, so the CAS,
// facts index, and graph cache can never disagree about which worktrees
// share what.
//
// A git invocation failure falls back to the same (root, false) a genuine
// non-git directory does either way — sharing is only ever a speedup, never
// a correctness requirement, so RepoKey itself never needs to distinguish
// the two to return a safe answer. It still tells them apart internally: an
// *exec.ExitError means git itself ran and reported failure (overwhelmingly
// "fatal: not a git repository", the expected, silent, non-git-directory
// case), while any other error means git could not even be started (e.g.
// not on PATH) or was killed — a transient or environmental problem that
// silently drops this root's session out of worktree sharing until
// something changes, which is worth one log line (rate-limited to once per
// process, since the cause is almost always static for a process's whole
// lifetime — a missing binary or broken PATH does not change between
// calls) rather than being indistinguishable from the routine case.
//
// Git is asked once per root: starting it takes seconds on a loaded machine,
// too long for the requests that need the answer, and an answer that changed
// under a running server would change what its index's paths mean. A git that
// could not be started is asked again.
func RepoKey(root string) (key string, shared bool) {
	if a, ok := repoKeys.Load(root); ok {
		if a, ok := a.(repoKeyAnswer); ok {
			return a.key, a.shared
		}
	}
	cmd := exec.Command("git", "rev-parse", "--git-common-dir")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			warnRepoKeyFailure(root, err)
			return root, false
		}
	}
	key, shared = commonDirKey(root, string(out), err == nil)
	repoKeys.Store(root, repoKeyAnswer{key, shared})
	return key, shared
}

type repoKeyAnswer struct {
	key    string
	shared bool
}

// repoKeys holds the repoKeyAnswer of each root RepoKey has asked git about.
var repoKeys sync.Map

// commonDirKey is RepoKey's answer for what git printed for root, ok false if
// it reported that root is no repository.
func commonDirKey(root, out string, ok bool) (key string, shared bool) {
	if !ok {
		return root, false
	}
	dir := strings.TrimSpace(out)
	if dir == "" {
		return root, false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return root, false
	}
	// Resolve symlinks so every worktree's key lands on the same string
	// regardless of which absolute form its own root happened to be given
	// in — see internal/server's identical repoKey for the macOS
	// /var -> /private/var example this guards against.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return abs, true
}

// repoKeyWarnOnce rate-limits warnRepoKeyFailure to a single log line per
// process (see RepoKey's own doc for why once is enough).
var repoKeyWarnOnce sync.Once

// warnRepoKeyFailure logs that RepoKey could not even run git for root —
// as opposed to git running and reporting root is not a repository — so a
// worktree/CAS/graph-cache sharing speedup silently lost to an environment
// problem (missing git binary, broken PATH, a killed subprocess) is
// diagnosable instead of looking identical to an ordinary non-git
// workspace.
func warnRepoKeyFailure(root string, err error) {
	repoKeyWarnOnce.Do(func() {
		log.Printf("graph: git rev-parse --git-common-dir could not run for %s (not a \"fatal: not a git repository\" exit): %v; treating it as a private, unshared workspace", root, err)
	})
}

// SharedKey returns the identity of the cache entries root shares with other
// worktrees: its repository (see RepoKey) and, for a root below the
// worktree's top directory, where in the worktree it is. Two modules of one
// repository therefore keep separate entries, while the same module of two
// worktrees shares them.
func SharedKey(root string) string {
	key, shared := RepoKey(root)
	if !shared {
		return key
	}
	if prefix := worktreePrefix(root); prefix != "" {
		return key + "\x00" + prefix
	}
	return key
}

// worktreePrefix returns root's slash-separated path below the top directory
// of its worktree, "" for the top directory itself.
func worktreePrefix(root string) string {
	for dir := filepath.Clean(root); ; {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			rel, err := filepath.Rel(dir, root)
			if err != nil || rel == "." {
				return ""
			}
			return filepath.ToSlash(rel)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Shared reports whether root's graph cache (see CacheFile) is shared with
// other worktrees of the same git repository.
func Shared(root string) bool {
	_, shared := RepoKey(root)
	return shared
}

// cacheBaseDir resolves the directory CacheFile builds golance's own cache
// path under. A package-level var, not a plain function call, so a test can
// replace it directly (see graph_test.go's withTestCacheDir) instead of
// going through an environment variable: os.UserCacheDir() ignores
// XDG_CACHE_HOME on darwin (it always returns $HOME/Library/Caches there),
// so an env-var-only seam would silently fail to isolate CacheFile on that
// platform, leaving a test reading and writing the developer's real
// ~/Library/Caches/golance directory instead of its own t.TempDir().
var cacheBaseDir = defaultCacheBaseDir

func defaultCacheBaseDir() string {
	if base, err := os.UserCacheDir(); err == nil {
		return base
	}
	return filepath.Join(os.Getenv("HOME"), ".cache")
}

// CacheFile returns the on-disk cache path for a workspace root, under
// cacheBaseDir(). Keyed by SharedKey(root), not root itself: every worktree of
// the same git repository resolves to the same path for the same directory, so a graph cache one
// worktree already paid to build (see loadMode's doc for that cost on a
// large monorepo) is directly available to a brand-new sibling worktree
// instead of that worktree needing its own cold `go list`. A non-git root's
// RepoKey is root itself (shared=false), so this collapses back to
// golance's pre-sharing, private-per-root behavior for that case — the same
// function, no special casing needed.
func CacheFile(root string) string {
	key := SharedKey(root)
	h := sha256.Sum256([]byte(key))
	return filepath.Join(cacheBaseDir(), "golance", fmt.Sprintf("graph-%x.json", h[:8]))
}

// LoadCache reads a Snapshot previously persisted by SaveCache, rejoined
// onto root: every stored package path that SaveCache made relative to
// ITS OWN (possibly different) worktree root is joined back onto root here
// (see fromDiskPackages/absPath), so a cache another worktree of the same
// repository saved loads correctly for this one. ok is false when there is
// no cache file, it is corrupt, it was built for different patterns or
// BuildFlags than requested, its ModuleDigest does not match root's current
// go.mod/go.sum/go.work/go.work.sum content (see moduleContentDigest), its
// toolchain is no longer the one in use (see Toolchain), or its BuildFlagsFP
// does not match a freshly recomputed fingerprint for the CURRENT process
// environment. The latter two checks are what let a caller
// (see internal/server's loadWorkspaceAsync) trust a SHARED cache (see
// CacheFile/Shared) immediately, without waiting for the background
// revalidateGraph pass Shared/Stale alone would otherwise be the only
// defense against serving a different worktree's (or a differently
// configured environment's) contaminated snapshot for.
func LoadCache(root string, patterns, buildFlags []string) (snap *Snapshot, ok bool) {
	return LoadCacheFor(Options{Dir: root, BuildFlags: buildFlags}, patterns)
}

// LoadCacheFor is LoadCache for a configuration that may also set Env or
// DirectoryFilters: it serves only a cache saved under the same ones.
func LoadCacheFor(opts Options, patterns []string) (snap *Snapshot, ok bool) {
	root := opts.Dir
	data, err := os.ReadFile(filepath.Clean(CacheFile(root)))
	if err != nil {
		return nil, false
	}
	var saved diskCache
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, false
	}
	if saved.Version != cacheVersion || !equalStrings(saved.Patterns, patterns) || !equalStrings(saved.BuildFlags, opts.BuildFlags) || saved.ConfigKey != opts.ConfigKey() {
		return nil, false
	}
	if saved.ModuleDigest != moduleContentDigest(root) {
		return nil, false
	}
	env := opts.environ()
	if saved.BuildFlagsFP != opts.fingerprint(env) || !saved.Toolchain.current(root, env) {
		return nil, false
	}
	snap = newSnapshot(fromDiskPackages(saved.Packages, root), root)
	snap.buildFlagsFP, snap.toolchain = saved.BuildFlagsFP, saved.Toolchain
	snap.setLoadOptions(&opts)
	snap.setBuildConfig(newBuildConfig(opts.BuildFlags, opts.environ(), saved.LoadedAt))
	return snap, true
}

// SaveCache persists snap to disk for a later LoadCache call, from this or
// any other worktree of the same repository (see CacheFile). Every package
// path under root is stored relative to it (see toDiskPackages); a
// dependency path outside root (GOROOT, module cache — already stable
// across worktrees) is stored exactly as-is.
//
// Because CacheFile is shared across every worktree of a repository (see
// its own doc), two SaveCache calls for different worktrees — e.g. the
// interactive server's background revalidateGraph and a concurrently
// running indexer subprocess — can race to write it at once. Each call
// stages its write in its OWN uniquely-named temp file (os.CreateTemp, not
// a fixed "<file>.tmp" name) before renaming it into place, so the two
// renames never collide: whichever finishes last simply wins, and the
// other's rename still succeeds against a temp file only it ever touched,
// instead of failing with ENOENT because a sibling caller already renamed
// (and thereby removed) the shared fixed name out from under it.
func SaveCache(root string, patterns, buildFlags []string, snap *Snapshot) error {
	modules := snap.modules
	if modules == nil || modules.root != root {
		modules = readModuleState(root)
	}
	saved := diskCache{
		Version:      cacheVersion,
		Patterns:     patterns,
		BuildFlags:   buildFlags,
		BuildFlagsFP: snap.BuildFlagsFingerprint(),
		Toolchain:    snap.toolchain,
		Packages:     toDiskPackages(snap.Packages, root),
		LoadedAt:     snap.loadedAt(),
		ModuleFiles:  modules.existed,
		ModuleDigest: modules.digest,
		ConfigKey:    snap.ConfigKey(),
	}
	b, err := json.Marshal(saved)
	if err != nil {
		return fmt.Errorf("graph: marshal cache: %w", err)
	}
	file := CacheFile(root)
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("graph: create cache dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(file)+".tmp-*")
	if err != nil {
		return fmt.Errorf("graph: create cache temp file: %w", err)
	}
	tmpPath := tmp.Name()
	_, writeErr := tmp.Write(b)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if writeErr != nil {
			return fmt.Errorf("graph: write cache: %w", writeErr)
		}
		return fmt.Errorf("graph: close cache temp file: %w", closeErr)
	}
	if err := os.Rename(tmpPath, file); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("graph: rename cache: %w", err)
	}
	return nil
}

// toDiskPackages returns a copy of pkgs whose Dir/GoFiles are made relative
// to root wherever they fall under it (relPath) — the transform SaveCache
// applies before marshaling, so the JSON on disk never embeds an absolute
// path specific to this one worktree for anything worktree-local. pkgs
// itself is never mutated: it may be the live snap.Packages map,
// concurrently read by other request handlers.
func toDiskPackages(pkgs map[string]*Package, root string) map[string]*Package {
	out := make(map[string]*Package, len(pkgs))
	for path, pkg := range pkgs {
		cp := *pkg
		cp.Dir = relPath(root, pkg.Dir)
		cp.GoFiles = relFiles(root, pkg.GoFiles)
		cp.TestGoFiles = relFiles(root, pkg.TestGoFiles)
		cp.IgnoredFiles = relFiles(root, pkg.IgnoredFiles)
		cp.Errors = replaceInAll(pkg.Errors, root, rootInMessage)
		out[path] = &cp
	}
	return out
}

// fromDiskPackages reverses toDiskPackages, joining every stored path back
// onto root (absPath) — the transform LoadCache applies right after
// unmarshaling, so every consumer of the resulting Snapshot keeps seeing
// real absolute paths exactly as a freshly-Loaded one would, regardless of
// which worktree originally saved this cache.
func fromDiskPackages(pkgs map[string]*Package, root string) map[string]*Package {
	out := make(map[string]*Package, len(pkgs))
	for path, pkg := range pkgs {
		cp := *pkg
		cp.Dir = absPath(root, pkg.Dir)
		cp.GoFiles = absFiles(root, pkg.GoFiles)
		cp.TestGoFiles = absFiles(root, pkg.TestGoFiles)
		cp.IgnoredFiles = absFiles(root, pkg.IgnoredFiles)
		cp.Errors = replaceInAll(pkg.Errors, rootInMessage, root)
		out[path] = &cp
	}
	return out
}

// rootInMessage stands for the workspace root in a stored error message,
// which another worktree reads under its own.
const rootInMessage = "${workspace}"

// replaceInAll returns msgs with every old replaced by replacement.
func replaceInAll(msgs []string, old, replacement string) []string {
	if len(msgs) == 0 || old == "" {
		return msgs
	}
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = strings.ReplaceAll(m, old, replacement)
	}
	return out
}

// relPath returns path relative to root when path falls under it, or path
// itself unchanged otherwise (e.g. a GOROOT or module-cache dependency,
// already stable across worktrees — see toDiskPackages' doc) — mirroring
// internal/index and internal/xref's own identical relPath helpers, kept as
// graph's own small copy rather than a shared dependency since none of
// these packages otherwise depend on each other.
func relPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return path
	}
	return rel
}

// absPath reverses relPath: it joins stored back onto root, unless stored
// is already absolute (a dependency path relPath left untouched, or a
// pre-relativization on-disk value).
func absPath(root, stored string) string {
	if filepath.IsAbs(stored) {
		return stored
	}
	return filepath.Join(root, stored)
}

func relFiles(root string, files []string) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = relPath(root, f)
	}
	return out
}

func absFiles(root string, files []string) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = absPath(root, f)
	}
	return out
}

// Stale reports whether the on-disk cache for root should be rebuilt: true
// when there is no cache, when go.mod/go.sum/go.work/go.work.sum is newer
// than the cache file, or when one of those files that existed when the
// cache was saved has since been deleted (e.g. a `git checkout` that drops
// go.work) — a missing file trivially fails os.Stat and carries no ModTime
// to compare, so its removal would otherwise never be observed. Any other
// file change (source, non-Go assets) never makes the graph stale, since it
// cannot change the import graph.
//
// For a SHARED cache (see CacheFile/Shared), this mtime-based check alone
// is not a reliable enough staleness signal on its own — the cache file's
// mtime reflects whenever any worktree of the repository last saved it, and
// two worktrees can be on different branches with identical go.mod/go.sum
// but a genuinely different file set — so callers loading a shared cache
// should always kick a background revalidation (graph.Shared(root)) in
// addition to checking Stale, rather than relying on Stale alone the way a
// private, non-shared cache safely can.
func Stale(root string) bool {
	cacheFile := CacheFile(root)
	fi, err := os.Stat(cacheFile)
	if err != nil {
		return true
	}
	cacheT := fi.ModTime()
	existedAtSave := moduleFilesExistedAtSave(cacheFile)
	for _, f := range moduleFiles(root) {
		s, err := os.Stat(f)
		if err != nil {
			if existedAtSave[relPath(root, f)] {
				return true
			}
			continue
		}
		if !s.ModTime().Before(cacheT) {
			return true
		}
	}
	return false
}

// moduleFilesExistedAtSave returns the ModuleFiles set recorded in
// cacheFile's diskCache, or nil if the cache is missing, corrupt, or was
// written before that field existed (see diskCache.ModuleFiles's doc).
func moduleFilesExistedAtSave(cacheFile string) map[string]bool {
	data, err := os.ReadFile(filepath.Clean(cacheFile))
	if err != nil {
		return nil
	}
	var saved diskCache
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil
	}
	return saved.ModuleFiles
}

// moduleFiles lists the module-structural files whose modification implies
// the dependency graph may have changed: root's own, plus the governing
// go.work and the go.mod/go.sum of every module it uses.
func moduleFiles(root string) []string {
	files := []string{
		filepath.Join(root, goModFile),
		filepath.Join(root, "go.sum"),
		filepath.Join(root, goWorkFile),
		filepath.Join(root, "go.work.sum"),
	}
	work := FindWorkFile(root, os.Getenv("GOWORK"))
	if work == "" {
		return files
	}
	extra := []string{work, work + ".sum"}
	for _, dir := range WorkModuleDirs(work) {
		extra = append(extra, filepath.Join(dir, goModFile), filepath.Join(dir, "go.sum"))
	}
	for _, f := range extra {
		if !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files
}

// moduleContentDigest returns a SHA-256 digest over the actual bytes of
// every moduleFiles(root) file, in that fixed order — unlike Stale's mtime
// comparison, which a DIFFERENT worktree's SaveCache can invalidate simply
// by writing a newer cache file even when the two worktrees' go.mod/go.sum
// are unrelated (see Stale's own doc on why mtime alone is not reliable for
// a cache SHARED across worktrees), this reflects the exact input
// go/packages.Load would resolve the dependency graph from: an exact match
// means Load would see the identical module set, an exact miss means it
// provably would not. A missing file contributes a distinct leading marker
// byte rather than being skipped outright, so "go.work absent" and "go.work
// present but empty" digest differently.
func moduleContentDigest(root string) string {
	h := sha256.New()
	for _, f := range moduleFiles(root) {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			_, _ = h.Write([]byte{0})
			continue
		}
		_, _ = h.Write([]byte{1})
		_, _ = h.Write(b)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
