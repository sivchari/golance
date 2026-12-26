package main

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestLocations_Shapes(t *testing.T) {
	root := resolvePath(t.TempDir())
	inside := fileURI(root + "/a b.go")
	tests := []struct {
		name, raw string
		want      []string
	}{
		{name: "null", raw: `null`},
		{name: "single", raw: `{"uri":"` + inside + `","range":{"start":{"line":1,"character":2}}}`, want: []string{"a b.go:2:3"}},
		{
			name: "links and duplicates sorted",
			raw: `[{"targetUri":"file:///elsewhere/x.go","targetSelectionRange":{"start":{"line":9,"character":0}}},
				{"uri":"` + inside + `","range":{"start":{"line":0,"character":0}}},
				{"uri":"` + inside + `","range":{"start":{"line":0,"character":0}}}]`,
			want: []string{"/elsewhere/x.go:10:1", "a b.go:1:1"},
		},
		{name: "highlights use the queried document", raw: `[{"range":{"start":{"line":4,"character":5}}}]`, want: []string{"d.go:5:6"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := locations(json.RawMessage(tt.raw), root, root+"/d.go")
			if !slices.Equal(got, tt.want) {
				t.Errorf("locations() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHasHover_Shapes(t *testing.T) {
	tests := map[string]bool{
		`null`:                                false,
		`{"contents":""}`:                     false,
		`{"contents":[]}`:                     false,
		`{"contents":{"value":""}}`:           false,
		`{"contents":{"kind":"markdown"}}`:    true,
		`{"contents":{"value":"var x int"}}`:  true,
		`{"contents":"var x int"}`:            true,
		`{"contents":["var x int", "a doc"]}`: true,
	}
	for raw, want := range tests {
		if got := hasHover(json.RawMessage(raw)); got != want {
			t.Errorf("hasHover(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestCompletionRank_FiltersAndSorts(t *testing.T) {
	items := completionItems(json.RawMessage(`{"items":[
		{"label":"zeta","sortText":"00000"},
		{"label":"Handler","sortText":"00002"},
		{"label":"handle(ctx)","sortText":"00001","filterText":"handle"},
		{"label":"ha","sortText":"00003"}]}`))
	tests := []struct {
		name string
		want int
	}{
		{name: "handle", want: 0},
		{name: "Handler", want: 1},
		{name: "ha", want: 2},
		{name: "zeta", want: -1}, // filtered out by the typed prefix
		{name: "absent", want: -1},
	}
	for _, tt := range tests {
		if got := completionRank(items, "ha", tt.name); got != tt.want {
			t.Errorf("completionRank(%q) = %d, want %d", tt.name, got, tt.want)
		}
	}
	if got := completionItems(json.RawMessage(`[{"label":"a"}]`)); len(got) != 1 {
		t.Errorf("bare list decoded to %v", got)
	}
}

func TestListLen_ListsAndTokens(t *testing.T) {
	for raw, want := range map[string]int{`null`: 0, `[]`: 0, `[1,2]`: 2, `{"data":[0,0,1,0,0,1,0,1,0,0]}`: 2, `"x"`: 0} {
		if got := listLen(json.RawMessage(raw)); got != want {
			t.Errorf("listLen(%s) = %d, want %d", raw, got, want)
		}
	}
}

func TestShortVersion_GoplsBuildInfo(t *testing.T) {
	for in, want := range map[string]string{
		`{"GoVersion":"go1.27.4","Version":"v0.24.0"}`: "v0.24.0",
		"0.7.24": "0.7.24",
		"":       "",
	} {
		if got := shortVersion(in); got != want {
			t.Errorf("shortVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
