package check

import (
	"context"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// circle is a workspace of two packages, a and b, importing each other.
type circle map[string]string // package path to its only file

func (c circle) PackageForFile(path string) (pkgPath, dir string, goFiles []string, ok bool) {
	for pkgPath, file := range c {
		if file == path {
			return pkgPath, filepath.Dir(file), []string{file}, true
		}
	}
	return "", "", nil, false
}

func (c circle) PackageDir(pkgPath string) (dir string, goFiles []string, ok bool) {
	file, ok := c[pkgPath]
	return filepath.Dir(file), []string{file}, ok
}

func (circle) IsRoot(string) bool { return true }

type diskReader struct{}

func (diskReader) ReadFile(path string) ([]byte, error) { return os.ReadFile(filepath.Clean(path)) }

type importFunc func(path string) (*types.Package, error)

func (f importFunc) Import(path string) (*types.Package, error) { return f(path) }

func (f importFunc) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return f(path)
}

func writeCircle(t *testing.T) circle {
	t.Helper()
	root := t.TempDir()
	src := make(circle)
	for pkg, imported := range map[string]string{"a": "b", "b": "a"} {
		file := filepath.Join(root, pkg, pkg+".go")
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("package "+pkg+"\n\nimport _ \"m/"+imported+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		src["m/"+pkg] = file
	}
	return src
}

// TestEngine_GetPackage_ImportCycle covers checks that reach an import cycle
// while resolving each import through the engine itself: a check must not wait
// for a check that waits for it, whether one chain went round the cycle or two
// entered it from both ends.
func TestEngine_GetPackage_ImportCycle(t *testing.T) {
	tests := []struct {
		name  string
		roots []string
	}{
		{name: "one chain", roots: []string{"m/a"}},
		{name: "from both ends", roots: []string{"m/a", "m/b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := writeCircle(t)

			// Every root is being checked before any import is resolved.
			arrived := make(chan struct{}, 16)
			release := make(chan struct{})
			var mu sync.Mutex
			var failures []string
			var e *Engine
			e = New(src, diskReader{}, func(ctx context.Context) types.ImporterFrom {
				return importFunc(func(path string) (*types.Package, error) {
					arrived <- struct{}{}
					<-release
					cp, err := e.GetPackage(ctx, path)
					if err != nil {
						mu.Lock()
						defer mu.Unlock()
						failures = append(failures, err.Error())
						return nil, err
					}
					return cp.Package(), nil
				})
			}, Options{})
			t.Cleanup(e.Stop)

			done := make(chan error, len(tt.roots))
			for _, pkgPath := range tt.roots {
				go func() {
					_, err := e.GetPackage(context.Background(), pkgPath)
					done <- err
				}()
			}
			for range tt.roots {
				<-arrived
			}
			close(release)
			for range tt.roots {
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("GetPackage: %v", err)
					}
				case <-time.After(30 * time.Second):
					t.Fatal("GetPackage did not return")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(failures) != 1 || !strings.Contains(failures[0], "import cycle") {
				t.Errorf("failed imports = %q, want the one closing the cycle", failures)
			}
		})
	}
}
