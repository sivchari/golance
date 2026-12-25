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
	// defaultEarlyBytes is the Options.EarlyBytes used when the field is left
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
func (e *Engine) publishEdited(ctx context.Context, key unitKey, pi pkgInfo, src unitSource) {
	if e.opts.OnResult == nil || e.retired.Load() || key.variant != variantBase {
		return
	}

	e.mu.Lock()
	entry := e.cache[key]
	st := e.jobStateLocked(key)
	invalGen, depSeq, early := st.invalGen, st.depSeq, st.early
	e.mu.Unlock()
	st.pubMu.Lock()
	published := st.pubGen
	st.pubMu.Unlock()
	if entry == nil || entry.pkg.partial {
		return
	}
	prev := entry.pkg

	edited := e.editedFiles(prev, src, early)
	if len(edited) == 0 {
		return
	}

	fset, files, texts, parseErrs := e.parseUnit(key, src)
	imp := e.newImporter(ctx)
	_, _, typeErrs := e.checkUnit(key, fset, keepBodies(fset, files, edited), pi.pkgPath, cancelable(ctx, imp))
	if p, ok := imp.(partialImporter); ok && p.Partial() {
		return
	}
	cp := &CheckedPackage{fset: fset, parseErrs: parseErrs, typeErrs: typeErrs, texts: texts}

	result := &Result{PkgPath: pi.pkgPath, Dir: key.dir, Files: edited, BuiltAt: time.Now(), Subset: true}
	for _, d := range Diagnostics(cp, e.reader) {
		if slices.Contains(edited, d.File) {
			result.Diags = append(result.Diags, d)
		}
	}

	st.pubMu.Lock()
	defer st.pubMu.Unlock()
	if ctx.Err() != nil || e.outdated(cp) {
		return
	}
	e.mu.Lock()
	// A unit's result published or a change recorded meanwhile speaks for
	// these files. A superseded check that merely committed does not: its
	// result is dropped, as the one of a content no longer open.
	current := st.pubGen == published && st.invalGen == invalGen && st.depSeq == depSeq
	if current {
		st.early = edited
	}
	e.mu.Unlock()
	if current {
		e.opts.OnResult(result)
	}
}

// editedFiles returns the files of src to publish ahead of their unit: those
// that differ from what prev was checked against, and those in early, whose
// published diagnostics no longer describe prev. It returns nil if publishing
// them ahead is not worth a check of its own.
func (e *Engine) editedFiles(prev *CheckedPackage, src unitSource, early []string) []string {
	oc, ok := e.reader.(openChecker)
	if !ok {
		return nil
	}
	var edited []string
	rest := 0
	for _, f := range src.files {
		if was, ok := prev.texts[f.path]; ok && bytes.Equal(was, f.data) && !slices.Contains(early, f.path) {
			rest += len(f.data)
			continue
		}
		if len(edited) == maxEarlyFiles || !oc.IsOpen(f.path) {
			return nil
		}
		edited = append(edited, f.path)
	}
	if rest < e.opts.EarlyBytes {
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
