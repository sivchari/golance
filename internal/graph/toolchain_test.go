package graph

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/faketoolchain"
)

// toolchainModule writes a module of one package and isolates the cache.
func toolchainModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for name, text := range map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"m.go":   "package m\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return root
}

func loadAndSave(t *testing.T, root string) *Snapshot {
	t.Helper()
	snap, err := Load(Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := SaveCache(root, []string{"./..."}, nil, snap); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	return snap
}

func served(root string) bool {
	_, ok := LoadCacheFor(context.Background(), Options{Dir: root}, []string{"./..."})
	return ok
}

func TestLoadCache_ServesOnlyTheToolchainItWasLoadedWith(t *testing.T) {
	// Each case changes the toolchain after a load was saved.
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, old, other faketoolchain.Toolchain, choose func(faketoolchain.Toolchain))
		shim   bool
	}{
		{name: "upgraded in place", change: func(t *testing.T, old, _ faketoolchain.Toolchain, _ func(faketoolchain.Toolchain)) {
			old.Upgrade(t, "go1.99.1")
		}},
		{name: "another one on PATH", change: func(t *testing.T, _, other faketoolchain.Toolchain, _ func(faketoolchain.Toolchain)) {
			other.Use(t)
		}},
		{name: "another one chosen by a shim", shim: true, change: func(_ *testing.T, _, other faketoolchain.Toolchain, choose func(faketoolchain.Toolchain)) {
			choose(other)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, other := faketoolchain.New(t, "go1.99.0"), faketoolchain.New(t, "go1.100.0")
			root := toolchainModule(t)
			var choose func(faketoolchain.Toolchain)
			if tc.shim {
				choose = faketoolchain.Shim(t, old)
			} else {
				old.Use(t)
			}
			before := loadAndSave(t, root)
			if !served(root) {
				t.Fatal("the cache of an unchanged toolchain is not served")
			}

			tc.change(t, old, other, choose)

			if served(root) {
				t.Error("the cache of another toolchain is served")
			}
			// What is derived from a load is keyed by this.
			after, err := Load(Options{Dir: root}, "./...")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if before.BuildFingerprint() == after.BuildFingerprint() {
				t.Error("both toolchains have the same fingerprint")
			}
		})
	}
}
