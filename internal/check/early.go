package check

import (
	"bytes"
	"context"
	"go/ast"
	"go/token"
	"slices"
	"time"
)

const (
	// defaultEarlyBytes is the Limits.EarlyBytes used when the field is left
	// zero.
	defaultEarlyBytes = 96 << 10
	// maxEarlyFiles bounds how many edited files are published ahead of
	// their unit: an edit changes one or two, and more, as a branch switch
	// does, leave little to be saved.
	maxEarlyFiles = 2
)

// publishEdited publishes the diagnostics of the files of key's unit that
// were edited since it was last checked, ahead of the check of the whole unit.
//
// They are checked against every declaration of the unit but only their own
// function bodies, which is where the time of a large unit goes, its tests
// included. An error they have is therefore found as the whole unit's check
// finds it, except an initialization cycle that runs through another file's
// function body. What is published for the other files stands.
//
// It publishes nothing if the unit was not checked before, is small, or has
// too many edited files, and nothing that a newer edit or check has overtaken.
func (e *Engine) publishEdited(ctx context.Context, key unitKey, pi pkgInfo, src *unitSource) {
	if e.opts.OnResult == nil || e.retired.Load() || key.variant != variantBase {
		return
	}

	e.mu.Lock()
	entry := e.cache[key]
	st := e.jobStateLocked(key)
	invalGen, depSeq, early := st.invalGen, st.depSeq, st.early
	// The whole unit is about to be had without a check.
	atHand := e.hasPreviousLocked(key, src.hash, depSeq)
	e.mu.Unlock()
	st.pubMu.Lock()
	published := st.pubGen
	st.pubMu.Unlock()
	if atHand || entry == nil || entry.pkg.partial {
		return
	}
	prev := entry.pkg

	edited := e.editedFiles(prev, src, early)
	if len(edited) == 0 {
		return
	}

	// Checked under one lock with joining, as ctx is canceled and the unit's
	// check commits under it. A check of what an outdated recheck read would
	// take the place of the current content's, and a committed unit leaves
	// nothing to check of the file.
	e.mu.Lock()
	if ctx.Err() != nil || e.committedLocked(key, src.hash) {
		e.mu.Unlock()
		return
	}
	// The same check answers requests about the edited file (see GetFile).
	fl := e.joinFileCheckLocked(key, pi, src, edited)
	e.mu.Unlock()
	defer e.leaveFileCheck(key, fl)
	select {
	case <-ctx.Done():
		return
	case <-fl.done:
	}
	if fl.err != nil || fl.cp.partial {
		return
	}
	cp := fl.cp

	e.publishSubset(ctx, st, cp, e.subsetResult(pi.pkgPath, key.dir, cp, edited), unitSeen{published, invalGen, depSeq})
}

// unitSeen is what of a unit's dirState a subset of it was checked against.
type unitSeen struct{ pubGen, invalGen, depSeq uint64 }

// publishSubset publishes result, taken from cp, unless a newer edit or check
// of the unit than seen has overtaken it.
func (e *Engine) publishSubset(ctx context.Context, st *dirState, cp *CheckedPackage, result *Result, seen unitSeen) {
	st.pubMu.Lock()
	defer st.pubMu.Unlock()
	if ctx.Err() != nil || e.outdated(cp) {
		return
	}
	e.mu.Lock()
	// A unit's result published or a change recorded meanwhile speaks for
	// these files. A superseded check that merely committed does not: its
	// result is dropped, as the one of a content no longer open.
	current := seen == unitSeen{st.pubGen, st.invalGen, st.depSeq}
	if current {
		st.early = result.Files
	}
	e.mu.Unlock()
	if current {
		e.opts.OnResult(result)
	}
}

// subsetResult is what cp says about the files in edited alone.
func (e *Engine) subsetResult(pkgPath, dir string, cp *CheckedPackage, edited []string) *Result {
	result := &Result{PkgPath: pkgPath, Dir: dir, Files: edited, BuiltAt: time.Now(), Subset: true, Pending: cp.pending}
	for _, d := range Diagnostics(cp, e.reader) {
		if slices.Contains(edited, d.File) {
			result.Diags = append(result.Diags, d)
		}
	}
	return result
}

// editedFiles returns the files of src to publish ahead of their unit: those
// that differ from what prev was checked against, and those in early, whose
// published diagnostics no longer describe prev. It returns nil if publishing
// them ahead is not worth a check of its own.
func (e *Engine) editedFiles(prev *CheckedPackage, src *unitSource, early []string) []string {
	oc, ok := e.reader.(openChecker)
	if !ok {
		return nil
	}
	var edited []string
	rest := 0
	for _, f := range slices.Concat(src.files, src.clauseless) {
		if was, ok := prev.texts[f.path]; ok && bytes.Equal(was, f.data) && !slices.Contains(early, f.path) {
			rest += len(f.data)
			continue
		}
		if len(edited) == maxEarlyFiles || !oc.IsOpen(f.path) {
			return nil
		}
		edited = append(edited, f.path)
	}
	if rest < e.limits.EarlyBytes {
		return nil
	}
	return edited
}

// keepBodies returns files with the function bodies of every file but those in
// keep left out. The files themselves are shared with other checks and are not
// changed.
func keepBodies(fset *token.FileSet, files []*ast.File, keep []string) []*ast.File {
	out := make([]*ast.File, len(files))
	for i, f := range files {
		if tf := fset.File(f.Package); tf != nil && slices.Contains(keep, tf.Name()) {
			out[i] = f
			continue
		}
		stripped := *f
		stripped.Decls = make([]ast.Decl, len(f.Decls))
		for j, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				bare := *fn
				bare.Body = nil
				decl = &bare
			}
			stripped.Decls[j] = decl
		}
		out[i] = &stripped
	}
	return out
}
