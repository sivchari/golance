package tmplfeat

import (
	"bytes"
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Hover returns the hover text of the symbol at offset and its range.
func (f *File) Hover(offset int) (string, Range, bool) {
	s, ok := f.SymbolAt(offset)
	if !ok {
		return "", Range{}, false
	}
	var value string
	switch s.Kind {
	case KindFunction:
		value = "function: " + s.Name
	case KindVariable:
		value = "variable: " + s.Name
	case KindNil:
		value = "constant nil"
	case KindField:
		value = s.Name + ": field or method"
	case KindTemplate:
		value = "template " + s.Name + "\n(add definition)"
	case KindTemplateDef:
		value = "template " + s.Name + " defined"
	case KindNumber:
		value = "number"
	case KindString:
		value = "string"
	case KindBool:
		value = "boolean"
	}
	return value, s.Range, true
}

// Location is a range of one file of a set.
type Location struct {
	Path  string
	Range Range
}

// Set is the template files of a workspace, by path. Templates refer to each
// other, so names resolve across all of them.
type Set map[string]*File

func (set Set) find(match func(Symbol) bool) []Location {
	var out []Location
	for _, path := range slices.Sorted(maps.Keys(set)) {
		for _, s := range set[path].symbols {
			if match(s) {
				out = append(out, Location{Path: path, Range: s.Range})
			}
		}
	}
	return slices.Compact(out)
}

// Definition returns the definitions, of variables and templates, of the name
// at offset of path.
func (set Set) Definition(path string, offset int) []Location {
	s, ok := set.named(path, offset)
	if !ok {
		return nil
	}
	return set.find(func(other Symbol) bool { return other.Def && other.Name == s.Name })
}

// References returns the uses of the name at offset of path, and its
// definitions if includeDecl.
func (set Set) References(path string, offset int, includeDecl bool) []Location {
	s, ok := set.named(path, offset)
	if !ok {
		return nil
	}
	return set.find(func(other Symbol) bool { return other.Name == s.Name && (includeDecl || !other.Def) })
}

func (set Set) named(path string, offset int) (Symbol, bool) {
	f, ok := set[path]
	if !ok {
		return Symbol{}, false
	}
	s, ok := f.SymbolAt(offset)
	return s, ok && s.Name != ""
}

// HighlightKind says how a highlighted range uses the name, numbered as in the
// LSP specification.
type HighlightKind uint8

// The highlight kinds.
const (
	HighlightText  HighlightKind = 1
	HighlightRead  HighlightKind = 2
	HighlightWrite HighlightKind = 3
)

// Highlight is one occurrence in the file of the name under the cursor.
type Highlight struct {
	Range Range
	Kind  HighlightKind
}

var word = regexp.MustCompile(`[$]?\w+`)

// Highlight returns the occurrences of the name at offset: of the symbol
// there, else, as for a keyword or an unparsable file, of the word in any
// action.
func (f *File) Highlight(offset int) []Highlight {
	var out []Highlight
	if s, ok := f.SymbolAt(offset); ok && s.Name != "" {
		for _, other := range f.symbols {
			if other.Name != s.Name {
				continue
			}
			kind := HighlightRead
			if other.Def {
				kind = HighlightWrite
			}
			out = append(out, Highlight{Range: other.Range, Kind: kind})
		}
		return out
	}
	under := f.wordAt(offset)
	if under == "" {
		return nil
	}
	for _, a := range f.actions {
		for _, m := range word.FindAllIndex(f.src[a.Start:a.End], -1) {
			r := Range{Start: a.Start + m[0], End: a.Start + m[1]}
			if string(f.src[r.Start:r.End]) == under {
				out = append(out, Highlight{Range: r, Kind: HighlightText})
			}
		}
	}
	return out
}

// wordAt returns the word of an action that offset is in or before.
func (f *File) wordAt(offset int) string {
	for _, a := range f.actions {
		if offset < a.Start || offset >= a.End {
			continue
		}
		for _, m := range word.FindAllIndex(f.src[a.Start:a.End], -1) {
			if a.Start+m[0] <= offset && offset < a.Start+m[1] {
				return string(f.src[a.Start+m[0] : a.Start+m[1]])
			}
		}
	}
	return ""
}

// ItemKind is what a completion item is.
type ItemKind uint8

// The completion item kinds.
const (
	ItemField ItemKind = iota + 1
	ItemVariable
	ItemBuiltin
	ItemFunction
	ItemKeyword
)

// Item is one completion.
type Item struct {
	Label, Detail string
	Kind          ItemKind
}

var (
	keywords = []string{"if", "with", "else", "block", "range", "template", "end}}", "end"} //nolint:goconst // a keyword list reads best as literals
	builtins = []string{
		"and", "call", "html", "index", "slice", "js", "len", "not", "or", "urlquery",
		"printf", "println", "print", "eq", "ne", "le", "lt", "ge", "gt",
	}
	lastWord = regexp.MustCompile(`[.$]?\w*$`)
)

// Complete returns what can follow the word before offset in an action of
// path. Nothing is offered until something is typed.
func (set Set) Complete(path string, offset int) []Item {
	f, ok := set[path]
	if !ok {
		return nil
	}
	start, ok := f.actionBefore(offset)
	if !ok {
		return nil
	}
	typed := f.src[start:offset]
	at := lastWord.FindIndex(typed)
	pattern := string(typed[at[0]:])
	if pattern == "" {
		return nil
	}
	names := set.names()
	var out []Item
	offer := func(choices []string, shown func(string) string, kind ItemKind, detail string) {
		for _, c := range choices {
			if matches(shown(c), pattern) {
				out = append(out, Item{Label: c, Kind: kind, Detail: detail})
			}
		}
	}
	same := func(s string) string { return s }
	switch pattern[0] {
	case '$':
		offer(names[KindVariable], same, ItemVariable, "Variable")
	case '.':
		offer(names[KindField], func(s string) string { return "." + s }, ItemField, "Method/member")
	default:
		offer(builtins, same, ItemBuiltin, "Function")
		offer(slices.DeleteFunc(names[KindFunction], func(s string) bool { return slices.Contains(builtins, s) }), same, ItemFunction, "Function")
		// Keywords start an action or follow a pipe.
		if before := bytes.TrimSpace(typed[:at[0]]); len(before) == 0 || before[len(before)-1] == '|' {
			offer(keywords, same, ItemKeyword, "keyword")
		}
	}
	return out
}

// actionBefore returns where the content of the action holding offset starts,
// an unclosed one included.
func (f *File) actionBefore(offset int) (int, bool) {
	if offset < 0 || offset > len(f.src) {
		return 0, false
	}
	for _, a := range f.actions {
		if start := a.Start + len(leftDelim); start <= offset && offset <= a.End-len(rightDelim) {
			return start, true
		}
	}
	for _, at := range slices.Backward(f.unmatched) {
		start := at + len(leftDelim)
		if start > offset {
			continue
		}
		between := f.src[start:offset]
		return start, !bytes.Contains(between, leftDelim) && !bytes.Contains(between, rightDelim)
	}
	return 0, false
}

// names returns the set's variable, field and function names, sorted.
func (set Set) names() map[Kind][]string {
	found := make(map[Kind]map[string]bool)
	for _, f := range set {
		for _, s := range f.symbols {
			if s.Name == "" || (s.Kind == KindVariable && s.Name == "dot") {
				continue
			}
			if found[s.Kind] == nil {
				found[s.Kind] = make(map[string]bool)
			}
			found[s.Kind][s.Name] = true
		}
	}
	out := make(map[Kind][]string, len(found))
	for kind, names := range found {
		out[kind] = slices.SortedFunc(maps.Keys(names), cmp.Compare[string])
	}
	return out
}

// matches reports whether pattern's characters occur in choice in order,
// starting with the first, ignoring case.
func matches(choice, pattern string) bool {
	choice, pattern = strings.ToLower(choice), strings.ToLower(pattern)
	if choice == "" || choice[0] != pattern[0] {
		return false
	}
	for i := 1; i < len(pattern); i++ {
		at := strings.IndexByte(choice[1:], pattern[i])
		if at < 0 {
			return false
		}
		choice = choice[1+at:]
	}
	return true
}
