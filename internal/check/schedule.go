package check

import (
	"context"
	"go/types"
	"runtime/debug"
	"time"

	"github.com/sivchari/golance/internal/typecheck"
)

// Invalidate rechecks dir's unit(s), starting at once. An edit arriving while
// a unit's recheck runs supersedes it: the running one is canceled, and one
// trailing recheck of the newest content follows however many edits arrived
// meanwhile, so at most one background recheck per unit runs at a time. A
// recheck of content a request (Get) is already checking joins that check.
// This never cancels a check a request is waiting on; see Get's doc.
//
// dir's base unit is always scheduled. Its external test unit (see
// GraphSource.PackageForFile) is scheduled too, but only if Engine has
// resolved one for dir before (via Get or SetFocus) — a directory's external
// test unit is the exception, not the rule, so probing for one in every
// directory on every edit would cost every directory that never will have
// one. A brand-new external test file still resolves promptly: it goes
// through didOpen/Get, which records it before any Invalidate needs to know.
func (e *Engine) Invalidate(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	keys := []unitKey{{dir: dir, variant: variantBase}}
	if extKey := (unitKey{dir: dir, variant: variantExternalTest}); e.unitKnownLocked(extKey) {
		keys = append(keys, extKey)
	}
	keys = append(keys, e.excludedKeysLocked(dir)...)
	for _, key := range keys {
		// An external test also sees its base package, test files included,
		// which its content hash does not cover: neither the cache nor a
		// check already running may answer for it.
		if key.variant == variantExternalTest {
			e.forgetLocked(key)
		}
		e.scheduleLocked(key, true)
	}
}

// InvalidateDependency drops the cached CheckedPackage for each of dirs (every
// variant, see unitKey) that Engine already knows about (see
// unitKnownLocked), and schedules a recheck of those. Unlike Invalidate's,
// these rechecks wait until editing pauses (see dependencyQuiet), so their
// work does not delay the diagnostics of the file being typed in.
//
// A dir Engine has never resolved — never Get's or SetFocus'd, i.e. never
// opened — is left alone: it has nothing cached that a stale dependency could
// have left stale. This exists for Server.reindex's reverse-dependency
// closure of a saved package, which can span an arbitrary number of packages
// the user never opened, none of which should be checked on every save of a
// widely imported one.
func (e *Engine) InvalidateDependency(dirs []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, dir := range dirs {
		for _, key := range e.unitKeysLocked(dir) {
			if !e.unitKnownLocked(key) {
				continue
			}
			delete(e.cache, key)
			e.dropPreviousLocked(key.dir)
			e.scheduleLocked(key, false)
		}
	}
}

// Forget drops the cached CheckedPackage for each of dirs (every variant)
// without rechecking it, for a change to a dependency of packages nothing is
// showing: the next request checks them again. What a check of one of them
// already running produces is not cached either.
func (e *Engine) Forget(dirs []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, dir := range dirs {
		for _, key := range e.unitKeysLocked(dir) {
			if e.unitKnownLocked(key) {
				e.forgetLocked(key)
			}
		}
	}
}

// unitKeysLocked returns the keys a unit of dir can have: the two every
// directory may have and those of the excluded files Engine has resolved.
// Callers must hold e.mu.
func (e *Engine) unitKeysLocked(dir string) []unitKey {
	return append(e.excludedKeysLocked(dir), unitKey{dir: dir, variant: variantBase}, unitKey{dir: dir, variant: variantExternalTest})
}

// excludedKeysLocked returns the excluded-file units Engine has resolved for
// dir. Callers must hold e.mu.
func (e *Engine) excludedKeysLocked(dir string) []unitKey {
	var keys []unitKey
	for key := range e.dirs {
		if key.dir == dir && key.variant == variantExcluded {
			keys = append(keys, key)
		}
	}
	return keys
}

// ForgetAll is Forget for every package Engine knows about.
func (e *Engine) ForgetAll() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for key := range e.dirs {
		e.forgetLocked(key)
	}
	for key := range e.cache {
		e.forgetLocked(key)
	}
}

// forgetLocked is Forget for one unit. Callers must hold e.mu.
func (e *Engine) forgetLocked(key unitKey) {
	e.dropPreviousLocked(key.dir)
	delete(e.cache, key)
	delete(e.fileFlights, key)
	st := e.jobStateLocked(key)
	st.depSeq++
	st.depInvalGen = st.gen
	// Rejects the commit of every check started so far.
	st.doneGen = st.gen + 1
}

// unitKnownLocked reports whether Engine has ever resolved or cached key.
// Callers must hold e.mu.
func (e *Engine) unitKnownLocked(key unitKey) bool {
	if _, ok := e.dirs[key]; ok {
		return true
	}
	_, ok := e.cache[key]
	return ok
}

// scheduleLocked requests a background recheck of key: edited says that
// key's own files changed, as opposed to something it depends on. Callers
// must hold e.mu.
func (e *Engine) scheduleLocked(key unitKey, edited bool) {
	if e.ctx.Err() != nil || e.retired.Load() {
		return
	}
	st := e.jobStateLocked(key)
	st.invalGen = st.gen
	st.pending = true
	if edited {
		e.markEditedLocked(st)
	} else {
		st.depSeq++
		st.depInvalGen = st.gen
	}
	if st.cancel != nil {
		st.cancel()
	}
	if !st.running {
		st.running = true
		e.pendingWG.Add(1)
		go e.runBackground(key)
	}
}

// markEditedLocked records that st owes the result of an edit. Callers must
// hold e.mu.
func (e *Engine) markEditedLocked(st *dirState) {
	if st.edited {
		return
	}
	if e.edited == 0 {
		e.idle = make(chan struct{})
	}
	st.edited = true
	e.edited++
}

// settleEditedLocked records that st no longer owes the result of an edit,
// releasing the dependency rechecks once no unit does. Callers must hold
// e.mu.
func (e *Engine) settleEditedLocked(st *dirState) {
	if !st.edited {
		return
	}
	st.edited = false
	e.edited--
	if e.edited == 0 {
		e.settled = time.Now()
		close(e.idle)
	}
}

// runBackground is key's background worker: it rechecks key until no request
// for one is pending, then exits. At most one runs per unit (dirState.running).
func (e *Engine) runBackground(key unitKey) {
	defer e.pendingWG.Done()
	var own *flight // the flight this worker last waited on, while it may still run
	for {
		e.mu.Lock()
		st := e.jobStateLocked(key)
		if !st.pending || e.ctx.Err() != nil || e.retired.Load() {
			st.running = false
			e.settleEditedLocked(st)
			if own != nil && own.waiters == 0 {
				own.cancelLocked()
			}
			e.mu.Unlock()
			return
		}
		st.pending = false
		edited := st.edited
		ctx, finish := e.startJobLocked(context.Background(), key)
		e.mu.Unlock()

		e.attempt(ctx, key, edited, &own)
		finish()
	}
}

// attempt runs one background recheck of key, retrying once if it fails for a
// reason other than ctx being canceled: nothing waits on a background recheck
// to notice a failure, so without this a momentary read error (a read racing
// a git checkout or an editor's atomic save) would leave the client's
// diagnostics frozen. A second failure is left to the next independent
// trigger rather than retried in a loop.
func (e *Engine) attempt(ctx context.Context, key unitKey, edited bool, own **flight) {
	// As in runFlight, for what panics on the way to a flight.
	defer func() {
		if r := recover(); r != nil {
			e.opts.Logf("check: panic during recheck of %s: %v\n%s", key.dir, r, debug.Stack())
		}
	}()
	if !edited {
		release, ok := e.awaitEdited(ctx)
		if !ok {
			return
		}
		defer release()
	}
	if err := e.recheck(ctx, key, own); err != nil && ctx.Err() == nil {
		_ = e.recheck(ctx, key, own)
	}
	if ctx.Err() != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if st := e.jobStateLocked(key); !st.pending {
		e.settleEditedLocked(st)
	}
}

// dependencyQuiet is how long after the last edited unit's recheck a
// dependency recheck waits. A type check cannot be stopped, so one started
// between two keystrokes takes cores and memory from the check of the second.
const dependencyQuiet = 200 * time.Millisecond

// awaitEdited blocks until no edited unit's recheck has been outstanding for
// dependencyQuiet and one of the dependency recheck slots is free. ok is false
// if ctx is canceled first; otherwise the caller must call release.
func (e *Engine) awaitEdited(ctx context.Context) (release func(), ok bool) {
	release = func() { <-e.depSlots }
	for {
		e.mu.Lock()
		idle := e.idle
		e.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return nil, false
		}
		e.mu.Lock()
		quiet := time.Until(e.settled.Add(dependencyQuiet))
		e.mu.Unlock()
		if quiet > 0 {
			select {
			case <-time.After(quiet):
			case <-ctx.Done():
				return nil, false
			}
			continue
		}
		select {
		case e.depSlots <- struct{}{}:
		case <-ctx.Done():
			return nil, false
		}
		e.mu.Lock()
		busy := e.edited > 0
		e.mu.Unlock()
		if !busy {
			return release, true
		}
		release()
	}
}

// recheck brings key's published result up to its current content, joining or
// starting a flight and waiting for it or for ctx.
func (e *Engine) recheck(ctx context.Context, key unitKey, own **flight) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pi, err := e.unitInfo(key)
	if err != nil {
		return err
	}
	src, err := e.readUnit(pi, key.dir)
	if err != nil {
		return err
	}
	e.supersede(ctx, key, src.hash, *own)
	// Before waiting out the superseded flight, which may not stop at once.
	e.publishEdited(ctx, key, pi, src)
	e.await(ctx, *own)

	fl := e.backgroundFlight(ctx, key, src.hash)
	if fl == nil {
		return ctx.Err()
	}
	*own = fl
	select {
	case <-fl.done:
	case <-ctx.Done():
		// Left in *own: whether it is canceled depends on the content the
		// next attempt finds.
		return ctx.Err()
	}
	*own = nil
	if fl.err != nil {
		return fl.err
	}
	e.rerunIfUnpublished(key, fl.cp.gen)
	return nil
}

// supersede records that key's content is at hash and cancels the checks of it
// that answer nothing any more and that no request is waiting on: any of other
// content, and own, the worker's previous flight, if it is one. It does nothing
// once ctx is canceled: hash may no longer be the current content's.
func (e *Engine) supersede(ctx context.Context, key unitKey, hash string, own *flight) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Under e.mu, which Invalidate holds while canceling ctx.
	if ctx.Err() != nil {
		return
	}
	st := e.jobStateLocked(key)
	if st.seen != hash {
		st.seen = hash
		st.seq++
	}
	if fl := e.fileFlights[key]; fl != nil && fl.waiters == 0 && fl.hash != hash {
		e.dropFileCheckLocked(key, fl)
	}
	// Those replaced by a newer flight included, which e.flights no longer
	// holds.
	for _, fl := range st.checking {
		if fl.waiters == 0 && fl.hash != hash {
			fl.cancelLocked()
		}
	}
	if own != nil && own.waiters == 0 && (own.hash != hash || own.depSeq != st.depSeq) {
		own.cancelLocked()
	}
}

// await waits out own, the worker's previous flight, if it was canceled, to
// keep one background check per unit running. The wait ends with ctx, so that
// a newer edit is not held up by it.
func (e *Engine) await(ctx context.Context, own *flight) {
	if own == nil {
		return
	}
	e.mu.Lock()
	canceled := own.canceled
	e.mu.Unlock()
	if !canceled {
		return
	}
	select {
	case <-own.done:
	case <-ctx.Done():
	}
}

// backgroundFlight returns the flight a background recheck of key at hash
// should wait on, or nil if a check started since the latest invalidation has
// already completed for hash. It is nil too once ctx is canceled: hash may no
// longer be the current content's, and a check of it would take the place of
// the current content's.
func (e *Engine) backgroundFlight(ctx context.Context, key unitKey, hash string) *flight {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Under e.mu, which Invalidate holds while canceling ctx.
	if ctx.Err() != nil {
		return nil
	}
	if fl := e.joinableLocked(key, hash); fl != nil {
		return fl
	}
	if e.committedLocked(key, hash) {
		return nil
	}
	return e.startFlightLocked(key, hash)
}

// committedLocked reports whether a check of key at hash started since the
// latest invalidation has completed and still holds. Callers must hold e.mu.
func (e *Engine) committedLocked(key unitKey, hash string) bool {
	entry, ok := e.cache[key]
	return ok && entry.pkg.contentHash == hash && entry.pkg.gen > e.jobStateLocked(key).invalGen && !e.expired(entry.pkg)
}

// rerunIfUnpublished requests another recheck of key if the one at gen, begun
// before the latest invalidation, published nothing: it found the content
// superseded while the edit that superseded it was since undone.
func (e *Engine) rerunIfUnpublished(key unitKey, gen uint64) {
	if e.opts.OnResult == nil {
		return
	}
	e.mu.Lock()
	st := e.jobStateLocked(key)
	e.mu.Unlock()

	st.pubMu.Lock()
	published := st.pubGen >= gen
	st.pubMu.Unlock()
	if published {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if gen <= st.invalGen {
		st.pending = true
	}
}

// cancelable wraps imp so that a canceled recheck resolves no further
// imports, keeping imp a typecheck.Rebaser if it is one.
func cancelable(ctx context.Context, imp types.ImporterFrom) types.ImporterFrom {
	c := cancelImporter{ctx: ctx, base: imp}
	if r, ok := imp.(typecheck.Rebaser); ok {
		return cancelRebaser{cancelImporter: c, rebaser: r}
	}
	return c
}

// cancelRebaser is a cancelImporter over a typecheck.Rebaser.
type cancelRebaser struct {
	cancelImporter
	rebaser typecheck.Rebaser
}

// With implements typecheck.Rebaser.
func (c cancelRebaser) With(pkg *types.Package) types.ImporterFrom {
	return cancelImporter{ctx: c.ctx, base: c.rebaser.With(pkg)}
}

// cancelImporter stops a canceled recheck from resolving further imports,
// which is where most of a check's time can go: go/types itself cannot be
// interrupted, but finishes quickly once its remaining imports fail.
type cancelImporter struct {
	ctx  context.Context
	base types.ImporterFrom
}

// Import implements types.Importer.
func (c cancelImporter) Import(path string) (*types.Package, error) {
	return c.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (c cancelImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	return c.base.ImportFrom(path, dir, mode)
}
