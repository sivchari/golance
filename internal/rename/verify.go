package rename

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
)

// Verify type-checks the program again with edits applied, and returns a
// *RefusalError if that brings a new error, changes what an identifier of either
// name denotes, or changes which methods satisfy which interface. edits may
// include those of files the analysis did not read, which are ignored.
func (a *Analysis) Verify(ctx context.Context, edits map[string][]Edit) error {
	edited := make(map[string][]byte)
	for file, es := range edits {
		if data, ok := a.Content[file]; ok {
			edited[file] = apply(data, es)
		}
	}
	src := *a.src
	src.ReadFile = func(path string) ([]byte, error) {
		if data, ok := edited[path]; ok {
			return data, nil
		}
		return a.src.ReadFile(path)
	}
	ws := a.ws.withContent(&src, edited)
	prog, err := load(ctx, &src, ws, a.paths, &a.sel)
	if err != nil {
		return err
	}
	// Units dropped before must not return. prog is remembered by ws, so it
	// is copied rather than cut.
	kept := make(map[string]bool, len(a.prog.units))
	for _, u := range a.prog.units {
		kept[u.id()] = true
	}
	prog = prog.restricted(func(u *unit) bool { return kept[u.id()] })

	if err := a.newError(prog); err != nil {
		return err
	}
	x := newIndex(prog)
	if err := a.changedMeaning(x); err != nil {
		return err
	}
	if !a.member || a.quietly {
		return nil
	}
	return a.changedRequirement(x)
}

// restricted returns p with only the units keep holds for.
func (p *program) restricted(keep func(*unit) bool) *program {
	out := &program{src: p.src, ws: p.ws, sel: p.sel, fset: p.fset, paths: p.paths, base: p.base, test: p.test, own: p.own}
	for _, u := range p.units {
		if keep(u) {
			out.units = append(out.units, u)
		}
	}
	return out
}

// withContent returns w with the files in edited replaced.
func (w *workspace) withContent(src *Source, edited map[string][]byte) *workspace {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := &workspace{
		src: src, dirs: w.dirs, open: w.open, seed: w.seed,
		packages: make(map[string]*dirPackage, len(w.packages)), byDir: make(map[string]*dirPackage, len(w.byDir)),
		importers: w.importers, parses: w.parses, checked: make(map[string]*program),
	}
	// A package not read yet is read through src, which has the edits.
	for _, p := range w.packages {
		copied := *p
		copied.files = slices.Clone(p.files)
		for i, f := range copied.files {
			if data, ok := edited[f.path]; ok {
				file := *f
				file.data = data
				copied.files[i] = &file
			}
		}
		out.add(&copied)
	}
	return out
}

func (u *unit) id() string {
	id := fmt.Sprintf("%s\x00%d\x00%s", u.path, u.kind, u.files[0].path)
	if u.variant {
		id += "\x00" + configKey(u.config)
	}
	return id
}

// apply returns data with edits, which are in order, applied.
func apply(data []byte, edits []Edit) []byte {
	var out bytes.Buffer
	last := 0
	for _, e := range edits {
		if e.Start < last || e.End > len(data) {
			continue
		}
		out.Write(data[last:e.Start])
		out.WriteString(e.NewText)
		last = e.End
	}
	out.Write(data[last:])
	return out.Bytes()
}

// newError returns a *RefusalError for an error the edited program has and the
// original does not. Errors are told apart by their line and by their message
// with both names read as one, so that an unused variable stays the same
// error under its new name.
func (a *Analysis) newError(edited *program) error {
	names := regexp.MustCompile(`\b` + regexp.QuoteMeta(a.next) + `\b`)
	identify := func(p *program, e types.Error) string {
		pos := p.fset.PositionFor(e.Pos, false)
		return fmt.Sprintf("%s:%d: %s", pos.Filename, pos.Line, names.ReplaceAllLiteralString(e.Msg, a.old))
	}
	had := make(map[string]int)
	for _, u := range a.prog.units {
		for _, e := range u.errs {
			had[u.id()+identify(a.prog, e)]++
		}
	}
	for _, u := range edited.units {
		errs := u.errs
		// A type error among the load errors is that of a package checked
		// again for the unit's platform. A program with one was refused before
		// it was edited, so the rename brought it.
		if rechecked, ok := errors.AsType[types.Error](u.loadErr); ok {
			errs = []types.Error{rechecked}
		} else if u.loadErr != nil {
			return refusef("renaming %q to %q cannot be checked: %v", a.old, a.next, u.loadErr)
		}
		if u.parseErr != nil {
			return refusef("renaming %q to %q would not parse: %v", a.old, a.next, u.parseErr)
		}
		for _, e := range errs {
			k := u.id() + identify(edited, e)
			if had[k] > 0 {
				had[k]--
				continue
			}
			pos := edited.fset.PositionFor(e.Pos, false)
			return refusef("renaming %q to %q would not compile: %s:%d: %s", a.old, a.next, filepath.Base(pos.Filename), pos.Line, e.Msg)
		}
	}
	return nil
}

// resolution is what one identifier of one unit denotes.
type resolution struct {
	key  objectKey
	path string // the embedded fields a selection goes through
}

type occurrence struct {
	unit string
	site
}

func resolutions(x *index, names []string) map[occurrence]resolution {
	out := make(map[occurrence]resolution)
	for _, u := range x.p.units {
		selections := make(map[*ast.Ident]*types.Selection)
		if u.info != nil {
			for sel, s := range u.info.Selections {
				if slices.Contains(names, sel.Sel.Name) {
					selections[sel.Sel] = s
				}
			}
		}
		id := u.id()
		x.refs(u, names, func(r ref) {
			res := resolution{key: r.key}
			if s := selections[r.ident]; s != nil {
				res.path = fmt.Sprint(s.Index()[:len(s.Index())-1])
			}
			out[occurrence{id, site{r.file, r.ord}}] = res
		})
	}
	return out
}

// changedMeaning returns a *RefusalError if an identifier of either name no longer
// denotes what it did: the new name shadows or is shadowed.
func (a *Analysis) changedMeaning(edited *index) error {
	// Each index is written to as it is read, but only by itself.
	var after map[occurrence]resolution
	var wg sync.WaitGroup
	wg.Go(func() { after = resolutions(edited, []string{a.old, a.next}) })
	before := resolutions(a.index, []string{a.old, a.next})
	wg.Wait()
	at := slices.SortedFunc(maps.Keys(before), func(x, y occurrence) int {
		return compareKeys(objectKey{file: x.file, ord: x.ord, name: x.unit}, objectKey{file: y.file, ord: y.ord, name: y.unit})
	})
	for _, o := range at {
		if after[o] != before[o] {
			return refusef("renaming %q to %q would change what an identifier in %s denotes (the new name would shadow it or be shadowed)",
				a.old, a.next, filepath.Base(o.file))
		}
	}
	return nil
}

// changedRequirement returns a *RefusalError if an interface requirement would be
// met by another method than before.
func (a *Analysis) changedRequirement(edited *index) error {
	pairs := func(x *index) (map[[2]objectKey]*constraint, error) {
		constraints, err := x.constraints([]string{a.old, a.next})
		if err != nil {
			return nil, err
		}
		out := make(map[[2]objectKey]*constraint, len(constraints))
		for i := range constraints {
			// An external method keeps its name, and so its key.
			out[[2]objectKey{constraints[i].iface, constraints[i].method}] = &constraints[i]
		}
		return out, nil
	}
	before, err := pairs(a.index)
	if err != nil {
		return err
	}
	after, err := pairs(edited)
	if err != nil {
		return err
	}
	for _, sides := range [2][2]map[[2]objectKey]*constraint{{before, after}, {after, before}} {
		for k, c := range sides[0] {
			if _, ok := sides[1][k]; !ok && k[0].source() {
				return refusef("renaming %q to %q would change which method of %s satisfies interface %s",
					a.old, a.next, types.TypeString(c.rhs, nil), interfaceName(c.required))
			}
		}
	}
	return nil
}
