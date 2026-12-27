package check

import "time"

// previousCheck is the check a newer one of its unit replaced. Content often
// goes back to what it was just before, as by an undo, and is then answered
// with it instead of being checked again. Only the last one replaced is kept,
// so the cost is one package however many are edited.
type previousCheck struct {
	key unitKey
	pkg *CheckedPackage
}

// keepReplacedLocked keeps old, the check of key that the one of hash
// replaces, if it can be served again: it had every dependency and a file of
// it is open. Callers must hold e.mu.
func (e *Engine) keepReplacedLocked(key unitKey, old *CheckedPackage, hash string) {
	if old.contentHash == hash || old.partial || old.pending || len(old.notes) > 0 {
		return
	}
	if oc, ok := e.reader.(openChecker); ok && hasOpenFile(oc, old) {
		e.previous = previousCheck{key: key, pkg: old}
	}
}

// reuse returns the previous check of key as the one numbered gen, if it
// checked hash against the dependencies as they are at depSeq, and nil
// otherwise.
func (e *Engine) reuse(key unitKey, hash string, gen, depSeq uint64) *CheckedPackage {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.hasPreviousLocked(key, hash, depSeq) {
		return nil
	}
	// A copy: requests may still hold the earlier one.
	cp := *e.previous.pkg
	cp.gen, cp.builtAt = gen, time.Now()
	return &cp
}

// hasPreviousLocked reports whether reuse would find a check. Callers must
// hold e.mu.
func (e *Engine) hasPreviousLocked(key unitKey, hash string, depSeq uint64) bool {
	prev := e.previous.pkg
	return prev != nil && e.previous.key == key && prev.contentHash == hash && prev.depSeq == depSeq
}

// DropPrevious forgets the previous check kept of dir's units, for a caller
// whose documents there are all closed.
func (e *Engine) DropPrevious(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropPreviousLocked(dir)
}

func (e *Engine) dropPreviousLocked(dir string) {
	if e.previous.key.dir == dir {
		e.previous = previousCheck{}
	}
}
