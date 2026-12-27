package server

import (
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
)

func TestUnimportedLookup_Relevance(t *testing.T) {
	const gomod = "module example.com/app/v3\n\nrequire (\n\texample.com/direct v1.2.0\n\texample.com/newer/v2 v2.0.0\n\texample.com/far v0.1.0 // indirect\n)\n"
	ws := &workspace{snap: &graph.Snapshot{Packages: map[string]*graph.Package{
		"example.com/app/v3/pkg": {ImportPath: "example.com/app/v3/pkg", Root: true},
	}}}
	tests := []struct {
		name  string
		gomod string
		path  string
		want  float64
	}{
		{name: "standard library", gomod: gomod, path: "errors", want: 7},
		{name: "of the workspace", gomod: gomod, path: "example.com/app/v3/pkg", want: 6.003},
		{name: "required directly though unused", gomod: gomod, path: "example.com/direct/errgroup", want: 5},
		{name: "a later major version", gomod: gomod, path: "example.com/newer/v2", want: 5.002},
		{name: "required indirectly though used", gomod: gomod, path: "example.com/far/errdef", want: 4},
		{name: "not required", gomod: gomod, path: "example.com/other", want: 4},
		{name: "used, without a go.mod", path: "example.com/far/errdef", want: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &unimportedLookup{
				ws:    ws,
				std:   &stdIndex{has: map[string]bool{"errors": true}},
				used:  map[string]bool{"example.com/far/errdef": true},
				gomod: func() []byte { return []byte(tt.gomod) },
			}
			if got := l.relevance(tt.path); got != tt.want {
				t.Errorf("relevance(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func TestUnimportedLookup_TakenNames(t *testing.T) {
	ws := &workspace{
		snap:         &graph.Snapshot{Packages: map[string]*graph.Package{}},
		pkgNameIndex: map[string][]string{"log": {"example.com/log"}, "logger": {"example.com/logger"}},
	}
	l := &unimportedLookup{ws: ws, cp: &check.CheckedPackage{}, taken: func(name string) bool { return name == "log" }}
	got, _ := l.packagesStartingWith("log")
	if len(got) != 1 || got[0].Name != "logger" {
		t.Errorf("packages = %+v, want logger alone", got)
	}
}

// Parsing a go.mod costs more than the rest of a request, so one is parsed
// again only once it has changed.
func TestRequirementsMemo_Read(t *testing.T) {
	var memo requirementsMemo
	content := "module example.com/a\n"
	gomod := func() []byte { return []byte(content) }

	first := memo.read(gomod)
	if again := memo.read(gomod); again != first {
		t.Errorf("the same go.mod was parsed again")
	}
	content = "module example.com/b\n"
	if changed := memo.read(gomod); changed.module != "example.com/b" {
		t.Errorf("module = %q, want the changed one", changed.module)
	}
}
