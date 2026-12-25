package rename

import "context"

// Reference is an identifier denoting what a queried one does.
type Reference struct {
	File   string
	Offset int // in bytes
	Length int
	// Declaration reports whether the identifier declares the queried
	// object, under the queried file's configuration.
	Declaration bool
}

// References returns every identifier denoting what the one at seed does,
// under the current build configuration and under those of the excluded
// files, which an index of the current one knows nothing about. A package that
// does not type-check there contributes what still resolves.
//
// It returns ErrNoIdentifier or a *RefusalError for a seed it cannot follow:
// one naming nothing, a builtin or something outside the workspace.
func References(ctx context.Context, src *Source, seed Position) ([]Reference, error) {
	a := &Analysis{src: src, ws: scan(src)}
	p, name, err := a.identifier(seed)
	if err != nil {
		return nil, err
	}
	a.old = name
	seeds := []Position{seed}
	if err := a.selectScope(ctx, seeds, map[string]bool{p.path: true}); err != nil {
		return nil, err
	}
	// A use names what it uses, unlike what a rename has to check.
	a.sel.all = false
	a.sel.only = a.sel.only || len(a.sel.files) > 0
	prog, err := load(ctx, a.src, a.ws, a.paths, a.sel)
	if err != nil {
		return nil, err
	}
	x := newIndex(prog)
	refs := seedRefs(x, seeds, name)
	if len(refs) == 0 {
		return nil, ErrNoIdentifier
	}
	couplings := x.identityLinks(name)
	keys := make(map[objectKey]bool)
	var follow func(k objectKey)
	follow = func(k objectKey) {
		if keys[k] {
			return
		}
		keys[k] = true
		for _, e := range couplings[k] {
			follow(e.to)
		}
	}
	for i := range refs {
		follow(refs[i].key)
	}

	type at struct {
		file   string
		offset int
	}
	seen := make(map[at]bool)
	var out []Reference
	for _, u := range prog.units {
		x.refs(u, []string{name}, func(r ref) {
			offset := prog.fset.PositionFor(r.ident.Pos(), false).Offset
			if !keys[r.key] || seen[at{r.file, offset}] {
				return
			}
			declaration := r.declares != nil && x.key(r.declares) == r.key
			// The declarations of other configurations are not asked for.
			if declaration && r.key != refs[0].key {
				return
			}
			seen[at{r.file, offset}] = true
			out = append(out, Reference{File: r.file, Offset: offset, Length: len(name), Declaration: declaration})
		})
	}
	return out, nil
}
