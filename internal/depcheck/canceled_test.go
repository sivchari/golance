package depcheck

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// waitedContext closes waited when something first waits on it.
type waitedContext struct {
	context.Context
	waited chan struct{}
	once   *sync.Once
}

func (c waitedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waited) })
	return c.Context.Done()
}

// TestProvider_CanceledOwner has a check joined by a caller whose own context
// lives on: the cancellation of the caller that started the check must not
// reach it, as an error or as an import it did without.
func TestProvider_CanceledOwner(t *testing.T) {
	const x, y = "example.com/x", "example.com/y"
	root := t.TempDir()
	meta := make(cycleMetadataSource)
	for pkg, src := range map[string]string{
		x: "package x\n\nconst C = 1\n",
		y: "package y\n\nimport \"example.com/x\"\n\nconst C = x.C\n",
	} {
		file := filepath.Join(root, filepath.Base(pkg)+".go")
		if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		meta[pkg] = struct {
			file    string
			imports []string
		}{file: file}
	}

	for name, c := range map[string]struct {
		request func(*Provider, context.Context, string) (*CheckedPackage, error)
		joined  string
	}{
		"declarations": {(*Provider).Package, x},
		"an import":    {(*Provider).Package, y},
		"bodies":       {(*Provider).PackageWithBodies, x},
	} {
		t.Run(name, func(t *testing.T) {
			arrived, release := make(chan struct{}, 2), make(chan struct{})
			p := NewProvider(meta, Options{ReadFile: func(path string) ([]byte, error) {
				if path == meta[x].file {
					arrived <- struct{}{}
					<-release
				}
				return os.ReadFile(filepath.Clean(path))
			}})

			ctx, cancel := context.WithCancel(context.Background())
			owner := make(chan error, 1)
			go func() {
				_, err := c.request(p, ctx, x)
				owner <- err
			}()
			<-arrived

			waiter := waitedContext{Context: context.Background(), waited: make(chan struct{}), once: new(sync.Once)}
			var (
				cp  *CheckedPackage
				err error
			)
			done := make(chan struct{})
			go func() {
				defer close(done)
				cp, err = c.request(p, waiter, c.joined)
			}()
			<-waiter.waited
			cancel()
			close(release)

			if got := <-owner; !errors.Is(got, context.Canceled) {
				t.Errorf("the canceled caller got %v, want context.Canceled", got)
			}
			<-done
			if err != nil {
				t.Fatalf("the caller that joined got %v", err)
			}
			if cp.Incomplete() {
				t.Errorf("the caller that joined got an incomplete package: %s", cp.FirstError())
			}
		})
	}
}
