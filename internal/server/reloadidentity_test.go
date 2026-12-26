package server

import (
	"testing"

	"github.com/sivchari/golance/internal/check"
)

// A reload that changes no export data keeps every dependency one package.
// cluster-api showed it as "cannot use mgr (variable of interface type
// controllerruntime.Manager) as manager.Manager value" when another session
// held the index: a check ran before the index opened, and the reload that
// follows a warm start invalidated nothing.
func TestWorkspaceReload_KeepsOneIdentityPerDependency(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/identity\n\ngo 1.26\n")
	// net/http's export data names net/url without this package importing
	// it, so url is only a placeholder once one is checked.
	first := writeModuleFile(t, root, "one/one.go", "package one\n\nimport \"net/http\"\n\nvar Request *http.Request\n")
	second := writeModuleFile(t, root, "two/two.go", `package two

import (
	"net/http"
	"net/url"
)

func URL(r *http.Request) *url.URL { return r.URL }
`)
	s := newTestServerAtRoot(t, root)
	ws := s.workspace()
	diagnose := func(file string) []check.Diag {
		t.Helper()
		cp, err := s.workspace().engine.Get(t.Context(), file)
		if err != nil {
			t.Fatalf("Get(%s): %v", file, err)
		}
		return check.Diagnostics(cp, s.overlay)
	}

	if diags := diagnose(first); len(diags) != 0 {
		t.Fatalf("diagnostics of one = %+v, want none", diags)
	}
	s.setWorkspace(root, ws.snap) // as revalidateGraph does after a warm start
	if diags := diagnose(second); len(diags) != 0 {
		t.Errorf("diagnostics of two after the reload = %+v, want none", diags)
	}
}
