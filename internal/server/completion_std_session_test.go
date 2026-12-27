package server

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go.lsp.dev/protocol"
)

// Modules of one Go environment read the standard library once between them,
// and again, still once, when the environment changes.
func TestStdIndexOf_SharedByModulesOfOneEnvironment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, map[string]string{
		"go.mod":      "module example.com/root\n\ngo 1.26\n",
		"r/r.go":      "package r\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n",
		"test/go.mod": "module example.com/root/test\n\ngo 1.26\n",
		"test/x/x.go": "package x\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n",
	})
	// Prebuilt for both environments, so that no index is still being written
	// when the temporary HOME is removed.
	for _, dir := range []string{root, filepath.Join(root, "test")} {
		prebuildIndex(t, dir)
		prebuildIndex(t, dir, "-tags=other")
	}
	c := newSessionClient(t)
	c.call(protocol.MethodInitialize, fmt.Sprintf(`{"capabilities":{},"workspaceFolders":%s}`, folderList(t, []string{root, filepath.Join(root, "test")})))
	c.notify(protocol.MethodInitialized, `{}`)

	// readings returns what each of the two sessions completes from, nil
	// until both are loaded.
	readings := func() []*sourceTree {
		var out []*sourceTree
		for _, s := range c.s.sessions() {
			ws := s.workspace()
			if ws == nil {
				return nil
			}
			index, ok := s.stdIndexOf(t.Context(), ws, time.Now().Add(time.Minute))
			if !ok {
				return nil
			}
			out = append(out, index)
		}
		if len(out) != 2 {
			return nil
		}
		return out
	}

	var first []*sourceTree
	awaitLoaded(t, "both modules", func() bool { first = readings(); return first != nil })
	if first[0] != first[1] {
		t.Errorf("each module read the standard library itself: %+v, %+v", first[0].key, first[1].key)
	}
	if first[0].dirs["fmt"] == "" {
		t.Fatal("the reading lacks fmt")
	}

	c.notify(protocol.MethodWorkspaceDidChangeConfiguration, `{"settings":{"gopls":{"buildFlags":["-tags=other"]}}}`)
	awaitLoaded(t, "one reading for the new tags", func() bool {
		now := readings()
		return len(now) == 2 && now[0] != first[0] && now[0] == now[1] && now[0].key.tags == "other"
	})
}
