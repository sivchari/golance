package tmplfeat

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const page = `<h1>{{.Page.Title}}</h1>
{{define "row"}}<td>{{.Name}}</td>{{end}}
{{range $i, $v := .Items}}
  {{template "row" $v}} {{$i}} {{printf "%d" $v.Name | html}}
{{end}}
{{if and .A (eq .B 1 true nil)}}{{myfunc}}{{end}}
{{block "foot" .}}{{end}}
{{template "missing"}}
`

// at returns the offset of marker in text plus skip.
func at(t *testing.T, text, marker string, skip int) int {
	t.Helper()
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatalf("%q not found", marker)
	}
	return i + skip
}

func TestSymbols(t *testing.T) {
	f := Parse([]byte(page))
	if d, ok := f.Diagnostic(); ok {
		t.Fatalf("diagnostic = %+v", d)
	}
	var got []string
	for _, s := range f.Symbols() {
		def := ""
		if s.Def {
			def = " def"
		}
		got = append(got, fmt.Sprintf("%s %d%s", page[s.Range.Start:s.Range.End], s.Kind, def))
	}
	want := []string{
		"Page 1", "Title 1", "row 5 def", "Name 1", "$i 2 def", "$v 2 def", "Items 1",
		"row 4", "$v 2", "$i 2", "printf 3", `"%d" 9`, "$v 2", "Name 1", "html 3",
		"and 3", "A 1", "eq 3", "B 1", "1 8", "true 7", "nil 6", "myfunc 3",
		"foot 5 def", "foot 4", ". 2", "missing 4",
	}
	if !slices.Equal(got, want) {
		t.Errorf("symbols:\n%q\nwant:\n%q", got, want)
	}
}

func TestDiagnostic_ParseErrors(t *testing.T) {
	tests := []struct{ name, text, line, message string }{
		{"missing value", "a\n{{if}}\nb\n", "{{if}}", "missing value for if"},
		{"missing end", "{{if .}}\ntext\n", "text", "unexpected EOF"},
		{"stray end", "x\n{{end}}", "{{end}}", "unexpected {{end}}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := Parse([]byte(tt.text))
			d, ok := f.Diagnostic()
			if !ok || d.Message != tt.message || tt.text[d.Range.Start:d.Range.End] != tt.line {
				t.Errorf("diagnostic = %+v %t, want %q on %q", d, ok, tt.message, tt.line)
			}
			if len(f.Symbols()) != 0 {
				t.Error("symbols of an unparsable file")
			}
		})
	}
}

// Neither an unknown function nor an action still being typed is an error.
func TestParse_Tolerated(t *testing.T) {
	tests := []struct {
		name, text string
		actions    int
	}{
		{"unknown function", "{{shout .}}", 1},
		{"unclosed action at the end", "{{.A}} {{", 1},
		{"unclosed action before another", "{{ .B {{.A}}", 1},
		{"delimiters in a string", `{{"}} {{"}}`, 1},
		{"delimiters in a comment", "{{/* }} \" */}}", 1},
		{"empty", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := Parse([]byte(tt.text))
			if d, ok := f.Diagnostic(); ok {
				t.Errorf("diagnostic = %+v", d)
			}
			if got := len(f.Actions()); got != tt.actions {
				t.Errorf("actions = %d, want %d", got, tt.actions)
			}
		})
	}
}

func TestHover(t *testing.T) {
	f := Parse([]byte(page))
	tests := []struct{ marker, want string }{
		{"printf", "function: printf"},
		{"$v.Name", "variable: $v"},
		{"nil", "constant nil"},
		{"Title", "Title: field or method"},
		{`row" $v`, "template row\n(add definition)"},
		{`row"}}<td>`, "template row defined"},
		{"1 true", "number"},
		{`"%d"`, "string"},
		{"true", "boolean"},
	}
	for _, tt := range tests {
		t.Run(tt.marker, func(t *testing.T) {
			got, _, ok := f.Hover(at(t, page, tt.marker, 0))
			if !ok || got != tt.want {
				t.Errorf("Hover = %q %t, want %q", got, ok, tt.want)
			}
		})
	}
	for _, marker := range []string{"<h1>", "range"} {
		if got, _, ok := f.Hover(at(t, page, marker, 1)); ok {
			t.Errorf("Hover on %s = %q, want none", marker, got)
		}
	}
}

const other = `{{define "cell"}}x{{end}}{{template "row" .}}`

func locations(_ Set, texts map[string]string, locs []Location) []string {
	var out []string
	for _, l := range locs {
		out = append(out, fmt.Sprintf("%s %s@%d", l.Path, texts[l.Path][l.Range.Start:l.Range.End], l.Range.Start))
	}
	return out
}

func TestSet_DefinitionAndReferencesAcrossFiles(t *testing.T) {
	texts := map[string]string{"a": page, "b": other}
	set := Set{"a": Parse([]byte(page)), "b": Parse([]byte(other))}
	def := at(t, page, `row"}}<td>`, 0)
	use := at(t, page, `row" $v`, 0)
	otherUse := at(t, other, `row`, 0)

	if got, want := locations(set, texts, set.Definition("b", otherUse)), []string{fmt.Sprintf("a row@%d", def)}; !slices.Equal(got, want) {
		t.Errorf("Definition = %q, want %q", got, want)
	}
	want := []string{fmt.Sprintf("a row@%d", use), fmt.Sprintf("b row@%d", otherUse)}
	if got := locations(set, texts, set.References("a", use, false)); !slices.Equal(got, want) {
		t.Errorf("References = %q, want %q", got, want)
	}
	if got := len(set.References("a", use, true)); got != 3 {
		t.Errorf("References with declaration = %d, want 3", got)
	}
	if got := set.Definition("a", at(t, page, `"%d"`, 1)); got != nil {
		t.Errorf("Definition of a literal = %v", got)
	}
}

func TestHighlight(t *testing.T) {
	f := Parse([]byte(page))
	tests := []struct {
		marker string
		want   []HighlightKind
	}{
		{"$v.Name", []HighlightKind{HighlightWrite, HighlightRead, HighlightRead}},
		{"range", []HighlightKind{HighlightText}},
		{"end}}\n{{if", []HighlightKind{HighlightText, HighlightText, HighlightText, HighlightText}},
		{"<h1>", nil},
	}
	for _, tt := range tests {
		t.Run(tt.marker, func(t *testing.T) {
			var got []HighlightKind
			for _, h := range f.Highlight(at(t, page, tt.marker, 0)) {
				got = append(got, h.Kind)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Highlight = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSet_Complete(t *testing.T) {
	tests := []struct {
		name, typed string
		want        []string
	}{
		{"nothing typed", "{{", nil},
		{"after a space", "{{if ", nil},
		{"outside an action", "text", nil},
		{"field", "{{.Ti", []string{"Title"}},
		{"later field", "{{.Page.Na", []string{"Name"}},
		{"variable", "{{$", []string{"$i", "$v"}},
		{"builtin and keyword", "{{ra", []string{"range"}},
		{"file function", "{{myf", []string{"myfunc"}},
		{"exact builtin", "{{len", []string{"len"}},
		{"no keyword for an argument", "{{print wi", nil},
		{"keyword after a pipe", "{{. | wi", []string{"with"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := Set{"a": Parse([]byte(page)), "b": Parse([]byte(tt.typed))}
			var got []string
			for _, item := range set.Complete("b", len(tt.typed)) {
				got = append(got, item.Label)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Complete(%q) = %q, want %q", tt.typed, got, tt.want)
			}
		})
	}
}
