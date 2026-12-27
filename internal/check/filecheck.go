package check

import (
	"context"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

// A file check type-checks a unit against every declaration in it but only the
// function bodies of the files asked about. Where the time of a large unit
// goes is its bodies, and what is known about a file that way is what the
// check of the whole unit knows about it: a body sees of another one only the
// declarations around it.

// fileFlight is one file check, running or done. A done one is kept to answer
// for the same content until the unit's own check commits. waiters and
// canceled are guarded by Engine.mu.
type fileFlight struct {
	hash   string
	keep   string
	depSeq uint64

	ctx      context.Context
	cancel   context.CancelFunc
	waiters  int
	canceled bool

	done chan struct{}
	cp   *CheckedPackage
	err  error
}

// joinFileCheck returns the check of src with the bodies of keep, starting it
// if there is none, and counts the caller as waiting for it until it calls
// leaveFileCheck.
func (e *Engine) joinFileCheck(key unitKey, pi pkgInfo, src *unitSource, keep []string) *fileFlight {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.joinFileCheckLocked(key, pi, src, keep)
}

// joinFileCheckLocked is joinFileCheck for a caller holding e.mu.
func (e *Engine) joinFileCheckLocked(key unitKey, pi pkgInfo, src *unitSource, keep []string) *fileFlight {
	names := strings.Join(keep, "\x00")
	st := e.jobStateLocked(key)
	fl := e.fileFlights[key]
	if fl == nil || fl.canceled || fl.hash != src.hash || fl.keep != names || fl.depSeq != st.depSeq {
		ctx, cancel := context.WithCancel(e.ctx)
		fl = &fileFlight{hash: src.hash, keep: names, depSeq: st.depSeq, ctx: ctx, cancel: cancel, done: make(chan struct{})}
		e.fileFlights[key] = fl
		e.pendingWG.Add(1)
		go e.runFileCheck(key, pi, src, slices.Clone(keep), fl)
	}
	fl.waiters++
	return fl
}

// leaveFileCheck stops counting the caller as waiting for fl. Once no one
// does, fl is dropped if it is still running, or if the unit's check has
// committed for its content.
func (e *Engine) leaveFileCheck(key unitKey, fl *fileFlight) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fl.waiters--
	if fl.waiters > 0 {
		return
	}
	select {
	case <-fl.done:
		if entry, ok := e.cache[key]; !ok || entry.pkg.contentHash != fl.hash {
			return
		}
	default:
	}
	e.dropFileCheckLocked(key, fl)
}

// dropFileCheckLocked cancels fl and forgets it. Callers must hold e.mu.
func (e *Engine) dropFileCheckLocked(key unitKey, fl *fileFlight) {
	fl.canceled = true
	fl.cancel()
	if e.fileFlights[key] == fl {
		delete(e.fileFlights, key)
	}
}

func (e *Engine) runFileCheck(key unitKey, pi pkgInfo, src *unitSource, keep []string, fl *fileFlight) {
	defer e.pendingWG.Done()
	defer func() {
		if r := recover(); r != nil {
			fl.cp, fl.err = nil, fmt.Errorf("check: panic during check of %s in %s: %v", strings.Join(keep, ", "), key.dir, r)
			// Nothing may be waiting to report it to.
			e.opts.Logf("%v\n%s", fl.err, debug.Stack())
		}
		fl.cancel()
		close(fl.done)
	}()
	fl.cp, fl.err = e.checkFiles(fl.ctx, key, pi, src, keep)
}

// checkFiles type-checks src with the function bodies of the files in keep
// only. The package it returns holds every file as parsed, with type
// information for the bodies of keep alone.
func (e *Engine) checkFiles(ctx context.Context, key unitKey, pi pkgInfo, src *unitSource, keep []string) (*CheckedPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cp := e.unitPackage(key, src, true)
	cp.pkgPath, cp.fileOnly = pi.pkgPath, true
	files := cp.files
	problems := e.importProblems(key.dir, pi.pkgPath, files)
	imp := e.newImporter(ctx)
	stripped := keepBodies(cp.fset, files, keep)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.typeCheck(ctx, key, cp, stripped, imp, problems, src.goVersion)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A file's scope is recorded under the node that was checked.
	for i, f := range stripped {
		if f != files[i] {
			if scope, ok := cp.info.Scopes[f]; ok {
				cp.info.Scopes[files[i]] = scope
				delete(cp.info.Scopes, f)
			}
		}
	}
	e.fileChecks.Add(1)
	return cp, nil
}

// Checks returns how many checks of whole units and of single files have run
// to completion.
func (e *Engine) Checks() (units, files int64) {
	return e.unitChecks.Load(), e.fileChecks.Load()
}

// request is what GetFile and GetRanked know about the unit of the file asked
// about.
type request struct {
	key unitKey
	pi  pkgInfo
	src *unitSource
	// kind is what CountAnswer counts the request as.
	kind string
}

// GetFile is Get for a caller that reads only what is known about filePath:
// its own syntax and types, and the declarations of its package. For a large
// unit whose check is not at hand it returns a file check (see
// CheckedPackage.FileOnly), which is ready long before, and leaves the unit's
// check to complete on its own.
func (e *Engine) GetFile(ctx context.Context, filePath string) (*CheckedPackage, error) {
	return e.getFile(ctx, filePath, nil)
}

// getFile is GetFile, with usable, if set, deciding whether a file check can
// stand in for the unit's and completing the one it is given.
func (e *Engine) getFile(ctx context.Context, filePath string, usable func(request) (finisher, string)) (*CheckedPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pkgPath, dir, goFiles, ok := e.snap.PackageForFile(filePath)
	if !ok {
		return nil, fmt.Errorf("check: %s is not part of a known package", filePath)
	}
	req := request{key: unitKeyFor(pkgPath, dir), pi: pkgInfo{pkgPath: pkgPath, goFiles: goFiles}}
	// A recheck resolving an import needs the unit's check, and waits for it
	// where an import cycle is noticed (see waitUnit).
	if _, inCheck := ctx.Value(callerKey{e}).(*flight); inCheck || req.key.variant != variantBase {
		return e.getUnit(ctx, req.key, req.pi, dir)
	}

	e.mu.Lock()
	e.dirs[req.key] = req.pi
	e.mu.Unlock()
	src, err := e.readUnit(req.pi, dir)
	if err != nil {
		return nil, err
	}
	req.src = src

	req.kind = "file"
	finish := finisher(func(cp *CheckedPackage) (*CheckedPackage, string) { return cp, "" })
	why := ""
	if usable != nil {
		req.kind = "ranked"
	}
	switch {
	case !e.worthFileCheck(src, filePath):
		why = wholeSmallUnit
	case usable != nil:
		finish, why = usable(req)
	}

	whole, cached := e.unitCheck(req.key, src.hash, why == "")
	if cached != nil {
		e.CountAnswer(req.kind, filePath, answeredAtHand)
		return cached, nil
	}
	if why != "" {
		e.CountAnswer(req.kind, filePath, why)
		return e.waitUnit(ctx, req.key, whole)
	}
	return e.firstCheck(ctx, &req, filePath, whole, finish)
}

// finisher completes a file check into what the request needs, or returns why
// it cannot.
type finisher func(*CheckedPackage) (*CheckedPackage, string)

// firstCheck returns whichever answers first: a file check of filePath, which
// finish completes or turns down, or whole, the flight checking req's unit, if
// there is one yet.
func (e *Engine) firstCheck(ctx context.Context, req *request, filePath string, whole *flight, finish finisher) (*CheckedPackage, error) {
	fl := e.joinFileCheck(req.key, req.pi, req.src, []string{filePath})
	defer e.leaveFileCheck(req.key, fl)
	var wholeDone <-chan struct{}
	if whole != nil {
		wholeDone = whole.done
	}
	select {
	case <-ctx.Done():
		e.leaveUnit(req.key, whole)
		e.CountAnswer(req.kind, filePath, answeredCanceled)
		return nil, ctx.Err()
	case <-wholeDone:
		e.CountAnswer(req.kind, filePath, wholeFinishedFirst)
		return e.waitUnit(ctx, req.key, whole)
	case <-fl.done:
	}
	why := wholeFileCheckFailed
	if fl.err == nil && !fl.cp.partial {
		var cp *CheckedPackage
		if cp, why = finish(fl.cp); why == "" {
			e.leaveUnit(req.key, whole)
			e.CountAnswer(req.kind, filePath, answeredByFileCheck)
			return cp, nil
		}
	}
	e.CountAnswer(req.kind, filePath, why)
	e.mu.Lock()
	if whole == nil {
		whole = e.requestFlightLocked(req.key, req.src.hash)
	}
	e.mu.Unlock()
	return e.waitUnit(ctx, req.key, whole)
}

// worthFileCheck reports whether src holds enough beside filePath for a check
// of that file alone to be worth running.
func (e *Engine) worthFileCheck(src *unitSource, filePath string) bool {
	rest, found := 0, false
	for _, f := range src.files {
		if f.path == filePath {
			found = true
			continue
		}
		rest += len(f.data)
	}
	return found && rest >= e.limits.EarlyBytes
}

// unitCheck returns key's cached package if it holds hash. Otherwise it
// returns the flight checking the whole unit at hash that the caller now
// waits on, or nil if fileFirst and the background worker will start it.
func (e *Engine) unitCheck(key unitKey, hash string, fileFirst bool) (*flight, *CheckedPackage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if entry, ok := e.cache[key]; ok && entry.pkg.contentHash == hash && !e.expired(entry.pkg) {
		entry.lastUsed = time.Now()
		return nil, entry.pkg
	}
	if st := e.jobStateLocked(key); fileFirst && (st.running || st.pending) && e.joinableLocked(key, hash) == nil {
		return nil, nil
	}
	return e.requestFlightLocked(key, hash), nil
}
