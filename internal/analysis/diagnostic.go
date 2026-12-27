package analysis

import (
	"cmp"
	"go/token"
	"net/url"
	"slices"

	goanalysis "golang.org/x/tools/go/analysis"

	"github.com/sivchari/golance/internal/overlay"
)

// Position is a 0-based line and UTF-16 column, the coordinates LSP uses.
type Position struct {
	Line, Col uint32
}

// TextEdit replaces the bytes [Start, End) of File with NewText.
type TextEdit struct {
	File       string
	Start, End int
	NewText    string
}

// Fix is one suggested way to resolve a diagnostic.
type Fix struct {
	Title string
	Edits []TextEdit
}

// Related is a secondary location explaining a diagnostic.
type Related struct {
	File       string
	Start, End Position
	Message    string
}

// Diagnostic is one analyzer finding. It holds no reference to the syntax or
// types it came from, so keeping it does not keep a package alive.
type Diagnostic struct {
	File       string
	Start, End Position
	Analyzer   string
	// Code is the analyzer's category for the finding, "default" if none.
	Code     string
	CodeURL  string
	Message  string
	Severity Severity
	Tags     []Tag
	Fixes    []Fix
	Related  []Related
}

// converter turns analyzer diagnostics of one package into Diagnostics,
// reading each file once.
type converter struct {
	fset     *token.FileSet
	readFile func(string) ([]byte, error)
	// files are the package's own source files by name: the only ones a fix
	// may edit.
	files map[string]*token.File
	texts map[string][]byte
}

func newConverter(pkg *Package) *converter {
	c := &converter{
		fset:     pkg.Fset,
		readFile: pkg.ReadFile,
		files:    make(map[string]*token.File, len(pkg.Files)),
		texts:    make(map[string][]byte, len(pkg.Files)),
	}
	for _, f := range pkg.Files {
		if tf := pkg.Fset.File(f.FileStart); tf != nil {
			c.files[tf.Name()] = tf
		}
	}
	return c
}

func (c *converter) text(file string) ([]byte, bool) {
	if text, ok := c.texts[file]; ok {
		return text, text != nil
	}
	text, err := c.readFile(file)
	if err != nil {
		text = nil
	}
	c.texts[file] = text
	return text, text != nil
}

// locate returns the file of [pos, end) and its byte offsets. An invalid or
// earlier end collapses the range to pos.
func (c *converter) locate(pos, end token.Pos) (file string, start, stop int, ok bool) {
	if !pos.IsValid() {
		return "", 0, 0, false
	}
	tf := c.fset.File(pos)
	if tf == nil {
		return "", 0, 0, false
	}
	start = tf.Offset(pos)
	stop = start
	if end.IsValid() && end > pos && int(end) <= tf.Base()+tf.Size() {
		stop = tf.Offset(end)
	}
	return tf.Name(), start, stop, true
}

func (c *converter) span(pos, end token.Pos) (file string, from, to Position, ok bool) {
	file, start, stop, ok := c.locate(pos, end)
	if !ok {
		return "", from, to, false
	}
	text, ok := c.text(file)
	if !ok {
		return "", from, to, false
	}
	a, okA := overlay.UTF16PositionForByteOffset(text, start)
	b, okB := overlay.UTF16PositionForByteOffset(text, stop)
	if !okA || !okB {
		return "", from, to, false
	}
	return file, Position{a.Line, a.Character}, Position{b.Line, b.Character}, true
}

// convert returns d, reported by a, as a Diagnostic. ok is false if d does
// not point into a readable file.
func (c *converter) convert(a *Analyzer, d *goanalysis.Diagnostic) (Diagnostic, bool) {
	file, from, to, ok := c.span(d.Pos, d.End)
	if !ok {
		return Diagnostic{}, false
	}
	out := Diagnostic{
		File:     file,
		Start:    from,
		End:      to,
		Analyzer: a.Name(),
		Code:     cmp.Or(d.Category, "default"),
		CodeURL:  codeURL(a.Pass.URL, d),
		Message:  d.Message,
		Severity: a.Severity,
		Tags:     slices.Clone(a.Tags),
	}
	for i := range d.SuggestedFixes {
		if fix, ok := c.fix(&d.SuggestedFixes[i]); ok {
			out.Fixes = append(out.Fixes, fix)
		}
	}
	if onlyDeletions(out.Fixes) {
		out.Tags = append(out.Tags, TagUnnecessary)
	}
	for _, r := range d.Related {
		if f, s, e, ok := c.span(r.Pos, r.End); ok {
			out.Related = append(out.Related, Related{File: f, Start: s, End: e, Message: r.Message})
		}
	}
	return out, true
}

// fix converts f, rejecting one that edits outside the package's files or
// whose edits overlap: applying part of it would corrupt the source.
func (c *converter) fix(f *goanalysis.SuggestedFix) (Fix, bool) {
	out := Fix{Title: f.Message, Edits: make([]TextEdit, 0, len(f.TextEdits))}
	for _, e := range f.TextEdits {
		end := e.End
		if !end.IsValid() {
			end = e.Pos
		}
		file, start, stop, ok := c.locate(e.Pos, end)
		if !ok || c.files[file] == nil || end < e.Pos || (end > e.Pos && stop == start) {
			return Fix{}, false
		}
		out.Edits = append(out.Edits, TextEdit{File: file, Start: start, End: stop, NewText: string(e.NewText)})
	}
	slices.SortStableFunc(out.Edits, func(a, b TextEdit) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
	})
	for i := 1; i < len(out.Edits); i++ {
		if out.Edits[i].File == out.Edits[i-1].File && out.Edits[i].Start < out.Edits[i-1].End {
			return Fix{}, false
		}
	}
	return out, len(out.Edits) > 0
}

// onlyDeletions reports whether every fix only removes text, which is what
// marks the flagged code as unnecessary.
func onlyDeletions(fixes []Fix) bool {
	for _, f := range fixes {
		for _, e := range f.Edits {
			if e.NewText != "" || e.Start == e.End {
				return false
			}
		}
	}
	return len(fixes) > 0
}

// codeURL resolves d's documentation link against the analyzer's.
func codeURL(analyzerURL string, d *goanalysis.Diagnostic) string {
	ref := d.URL
	if ref == "" && d.Category != "" {
		ref = "#" + d.Category
	}
	if ref == "" {
		return analyzerURL
	}
	base, err := url.Parse(analyzerURL)
	if err != nil {
		return analyzerURL
	}
	u, err := base.Parse(ref)
	if err != nil {
		return analyzerURL
	}
	return u.String()
}

func sortDiagnostics(diags []Diagnostic) {
	slices.SortStableFunc(diags, func(a, b Diagnostic) int {
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Start.Line, b.Start.Line),
			cmp.Compare(a.Start.Col, b.Start.Col),
			cmp.Compare(a.Analyzer, b.Analyzer),
			cmp.Compare(a.Message, b.Message),
		)
	})
}
