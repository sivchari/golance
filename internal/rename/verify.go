package rename

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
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
	prog = prog.restricted(func(u *unit) bool { return a.before.units[u.id()] })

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

// baseline is what Verify compares the edited program with, in values that
// keep nothing of the analyzed one alive: a program is most of what a rename
// holds, and only one is held at a time.
type baseline struct {
	units  map[string]bool // those analyzed, by id
	errors map[string]int  // how often each is reported, by unit and errorIdentity
	// meanings is what every identifier of either name denotes.
	meanings map[occurrence]resolution
	// requirements is how each requirement on a method of either name is met.
	// It is nil unless the rename can change that.
	requirements map[[2]objectKey]requirement
}

// requirement names the type that has to satisfy an interface.
type requirement struct{ typ, iface string }

// release records what Verify compares and lets the analyzed program go.
func (a *Analysis) release() error {
	before := baseline{
		units:    make(map[string]bool, len(a.prog.units)),
		errors:   make(map[string]int),
		meanings: resolutions(a.index, []string{a.old, a.next}),
	}
	identify := a.errorIdentity(a.prog.fset)
	for _, u := range a.prog.units {
		id := u.id()
		before.units[id] = true
		for _, e := range u.errs {
			before.errors[id+identify(e)]++
		}
	}
	if a.member && !a.quietly {
		var err error
		if before.requirements, err = a.requirements(a.index); err != nil {
			return err
		}
	}
	a.before = before
	a.prog, a.index, a.ws.last = nil, nil, nil
	return nil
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
		importers: w.importers, parses: w.parses,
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

// errorIdentity returns what tells the errors of a program apart: their line,
// and their message with both names read as one, so that an unused variable
// stays the same error under its new name.
func (a *Analysis) errorIdentity(fset *token.FileSet) func(types.Error) string {
	names := regexp.MustCompile(`\b` + regexp.QuoteMeta(a.next) + `\b`)
	return func(e types.Error) string {
		pos := fset.PositionFor(e.Pos, false)
		return fmt.Sprintf("%s:%d: %s", pos.Filename, pos.Line, names.ReplaceAllLiteralString(e.Msg, a.old))
	}
}

// newError returns a *RefusalError for an error the edited program has and the
// analyzed one did not.
func (a *Analysis) newError(edited *program) error {
	identify := a.errorIdentity(edited.fset)
	had := maps.Clone(a.before.errors)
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
			k := u.id() + identify(e)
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
	before, after := a.before.meanings, resolutions(edited, []string{a.old, a.next})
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

// requirements returns how x's program meets each requirement on a method of
// either name.
func (a *Analysis) requirements(x *index) (map[[2]objectKey]requirement, error) {
	constraints, err := x.constraints([]string{a.old, a.next})
	if err != nil {
		return nil, err
	}
	out := make(map[[2]objectKey]requirement, len(constraints))
	for i := range constraints {
		c := &constraints[i]
		// An external method keeps its name, and so its key.
		out[[2]objectKey{c.iface, c.method}] = requirement{types.TypeString(c.rhs, nil), interfaceName(c.required)}
	}
	return out, nil
}

// changedRequirement returns a *RefusalError if an interface requirement would be
// met by another method than before.
func (a *Analysis) changedRequirement(edited *index) error {
	after, err := a.requirements(edited)
	if err != nil {
		return err
	}
	before := a.before.requirements
	for _, sides := range [2][2]map[[2]objectKey]requirement{{before, after}, {after, before}} {
		for k, r := range sides[0] {
			if _, ok := sides[1][k]; !ok && k[0].source() {
				return refusef("renaming %q to %q would change which method of %s satisfies interface %s",
					a.old, a.next, r.typ, r.iface)
			}
		}
	}
	return nil
}
