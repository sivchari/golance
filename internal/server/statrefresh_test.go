package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/store"
)

func TestRevalidateIndex_RecordsTheStatsOfTouchedFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	file := filepath.Join(root, "a.go")
	for path, content := range map[string]string{
		filepath.Join(root, "go.mod"): "module example.com/touched\n\ngo 1.26\n",
		file:                          "package touched\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	s, idx := newWarmServer(t, root)
	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, then, then); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	s.revalidateIndex(context.Background(), root)

	unit, err := idx.db.GetUnit(context.Background(), store.Hash("example.com/touched"))
	if err != nil {
		t.Fatalf("GetUnit: %v", err)
	}
	if len(unit.Files) != 1 || unit.Files[0].ModTimeNanos != then.UnixNano() {
		t.Errorf("recorded files = %+v, want the stat of the touched file", unit.Files)
	}
}
