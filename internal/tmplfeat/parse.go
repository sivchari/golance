// Package tmplfeat implements the editor features of Go template files as
// gopls offers them. Positions are byte offsets into the file.
package tmplfeat

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"text/template/parse"
)

// Range is the half-open byte range [Start, End) of a file.
type Range struct{ Start, End int }

// File is a parsed template file.
type File struct {
	// src is the content with each unmatched "{{" blanked, so that an action
	// still being typed does not fail the parse.
	src []byte
	// actions are the matched {{...}} pairs.
	actions []Range
	// unmatched are the offsets of the blanked "{{".
	unmatched []int
	err       error
	symbols   []Symbol
}

var (
	leftDelim  = []byte("{{")
	rightDelim = []byte("}}")
)

// Parse parses a template file. Unknown functions are accepted, as the program
// executing the template defines them.
func Parse(text []byte) *File {
	f := &File{src: text}
	f.scanActions()

	trees := make(map[string]*parse.Tree)
	root := parse.New("")
	root.Mode = parse.SkipFuncCheck
	if _, err := root.Parse(string(f.src), "", "", trees); err != nil {
		f.err = err
		return f
	}
	w := walker{src: f.src}
	for name, tree := range trees {
		if tree.Root == nil {
			continue
		}
		w.walk(tree.Root, false)
		if name == "" {
			continue
		}
		if at, ok := literalBefore(f.src, int(tree.Root.Pos)); ok {
			w.add(at, name, KindTemplateDef, true)
		}
	}
	f.symbols = sortSymbols(w.symbols)
	return f
}

// scanActions finds the {{...}} pairs, skipping delimiters inside strings and
// comments, and blanks each "{{" that nothing closes.
func (f *File) scanActions() {
	open := -1
	for i := 0; i < len(f.src); i++ {
		rest := f.src[i:]
		switch {
		case open < 0:
			if bytes.HasPrefix(rest, leftDelim) {
				open = i
				i++
			}
		case rest[0] == '"' || rest[0] == '`' || rest[0] == '\'':
			i += quotedLen(rest) - 1
		case bytes.HasPrefix(rest, []byte("/*")):
			if end := bytes.Index(rest, []byte("*/")); end >= 0 {
				i += end + 1
			}
		case bytes.HasPrefix(rest, rightDelim):
			f.actions = append(f.actions, Range{Start: open, End: i + len(rightDelim)})
			open = -1
			i++
		case bytes.HasPrefix(rest, leftDelim):
			// A second "{{" means the first one is still being typed.
			f.blank(open)
			open = i
			i++
		}
	}
	if open >= 0 {
		f.blank(open)
	}
}

// quotedLen returns the length of the literal starting s, 1 if it is not
// closed.
func quotedLen(s []byte) int {
	quote := s[0]
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == '\\' && quote != '`':
			i++
		case s[i] == quote:
			return i + 1
		}
	}
	return 1
}

func (f *File) blank(at int) {
	if len(f.unmatched) == 0 {
		f.src = slices.Clone(f.src)
	}
	copy(f.src[at:at+len(leftDelim)], "  ")
	f.unmatched = append(f.unmatched, at)
}

// literalBefore returns the content of the last quoted string ending before
// offset, which names the template whose body starts there.
func literalBefore(src []byte, offset int) (Range, bool) {
	head := src[:min(offset, len(src))]
	end := bytes.LastIndexAny(head, "\"`")
	if end < 0 {
		return Range{}, false
	}
	start := bytes.LastIndexByte(head[:end], head[end])
	if start < 0 {
		return Range{}, false
	}
	return Range{Start: start + 1, End: end}, true
}

// Diagnostic is a parse error.
type Diagnostic struct {
	Range   Range
	Message string
}

// parseError matches "template: name:line: message".
var parseError = regexp.MustCompile(`^template:.*?:(\d+): (.*)$`)

// Diagnostic returns the file's parse error, over the line it was found on.
func (f *File) Diagnostic() (Diagnostic, bool) {
	if f.err == nil {
		return Diagnostic{}, false
	}
	line, message := 1, f.err.Error()
	if m := parseError.FindStringSubmatch(message); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			line, message = n, m[2]
		}
	}
	return Diagnostic{Range: lineRange(f.src, line), Message: message}, true
}

// lineRange returns the range of the 1-based line without its newline, the
// last line for a number past the end.
func lineRange(src []byte, line int) Range {
	start := 0
	for n := 1; n < line; n++ {
		next := bytes.IndexByte(src[start:], '\n')
		if next < 0 || start+next+1 == len(src) {
			break
		}
		start += next + 1
	}
	end := len(src)
	if next := bytes.IndexByte(src[start:], '\n'); next >= 0 {
		end = start + next
	}
	return Range{Start: start, End: end}
}

// Actions returns the {{...}} actions, whether or not the file parses.
func (f *File) Actions() []Range { return f.actions }
