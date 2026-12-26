package server

import (
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// TestDocumentLinkTarget_DependencyVersion links a dependency to the page of
// the version in use, as gopls does.
func TestDocumentLinkTarget_DependencyVersion(t *testing.T) {
	ws := &workspace{
		root: "/proj",
		snap: &graph.Snapshot{Packages: map[string]*graph.Package{
			"example.com/dep/v2/sub": {
				ImportPath: "example.com/dep/v2/sub",
				Dir:        "/gopath/pkg/mod/example.com/dep/v2@v2.1.0/sub",
			},
		}},
	}

	target, ok := documentLinkTarget(ws, "example.com/dep/v2/sub")
	const want = "https://pkg.go.dev/example.com/dep/v2@v2.1.0/sub"
	if !ok || string(target) != want {
		t.Errorf("documentLinkTarget() = %q, %t, want %q", target, ok, want)
	}
}
