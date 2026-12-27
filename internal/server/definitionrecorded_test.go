package server

import (
	"os"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
)

// noSources knows no package, so a provider over it checks nothing.
type noSources struct{}

func (noSources) Package(string) (dir string, goFiles, imports []string, ok bool) {
	return "", nil, nil, false
}

// Definition of a dependency's symbol takes the position the export data the
// package was checked against records, without waiting for a check of the
// dependency from source.
func TestDefinition_DependencyNeedsNoSourceCheck(t *testing.T) {
	const content = "package a\n\nimport \"strings\"\n\nfunc F(b *strings.Builder) {\n\tb.WriteString(strings.ToUpper(\"a\"))\n}\n"
	s, paths := newIndexedServerOver(t, map[string]string{"go.mod": "module example.com/def\n\ngo 1.26\n", "a/a.go": content})
	s.workspace().depProvider = depcheck.NewProvider(noSources{}, depcheck.Options{})

	for _, symbol := range []string{"Builder", "WriteString", "ToUpper"} {
		t.Run(symbol, func(t *testing.T) {
			locs := definitionAtFile(t, s, paths["a/a.go"], positionIn(content, strings.Index(content, symbol)))
			if len(locs) != 1 {
				t.Fatalf("locations = %v, want one", locs)
			}
			text, err := os.ReadFile(locs[0].URI.FsPath())
			if err != nil {
				t.Fatalf("read the target: %v", err)
			}
			start, end := locs[0].Range.Start, locs[0].Range.End
			line := strings.Split(string(text), "\n")[start.Line]
			if got := line[start.Character:end.Character]; got != symbol {
				t.Errorf("target = %q on %q, want %q", got, line, symbol)
			}
		})
	}
}
