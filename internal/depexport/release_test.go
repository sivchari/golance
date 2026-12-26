package depexport

import (
	"context"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
)

// What was kept in memory is gone after DropLocal, and made again when asked
// for.
func TestCache_DropLocal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.26\n",
		"a/a.go": "package a\n\n// T is a value.\ntype T struct{ N int }\n",
	})
	meta := loadDir(t, root)
	c := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
	export := func() int {
		t.Helper()
		closure := c.NewClosure(context.Background())
		awaitPersisting(t, closure)
		data, ok, err := exportOf(closure, "example.com/m/a")
		if err != nil || !ok || len(data) == 0 {
			t.Fatalf("export data = %d bytes, ok=%t err=%v", len(data), ok, err)
		}
		c.localMu.Lock()
		defer c.localMu.Unlock()
		return c.localBytes
	}

	if held := export(); held == 0 {
		t.Fatal("nothing held in memory for a workspace package that was asked for")
	}
	c.DropLocal()
	c.localMu.Lock()
	entries, held := len(c.local), c.localBytes
	c.localMu.Unlock()
	if entries != 0 || held != 0 {
		t.Errorf("after DropLocal: %d entries, %d bytes", entries, held)
	}
	if export() == 0 {
		t.Error("asking again after DropLocal held nothing")
	}
}
