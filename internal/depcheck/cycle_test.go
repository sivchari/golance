package depcheck

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// cycleMetadataSource holds packages of one file each that import each other
// in circles.
type cycleMetadataSource map[string]struct {
	file    string
	imports []string
}

func (m cycleMetadataSource) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	p, ok := m[pkgPath]
	if !ok {
		return "", nil, nil, false
	}
	return filepath.Dir(p.file), []string{p.file}, p.imports, true
}

// TestProvider_Package_ImportCycle covers code with an import cycle, which an
// edit produces easily: checking it ends, with a result marked incomplete.
func TestProvider_Package_ImportCycle(t *testing.T) {
	root := t.TempDir()
	meta := make(cycleMetadataSource)
	add := func(pkg, imported string) {
		file := filepath.Join(root, pkg+".go")
		src := "package " + pkg + "\n\nimport _ \"example.com/" + imported + "\"\n"
		if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		meta["example.com/"+pkg] = struct {
			file    string
			imports []string
		}{file: file, imports: []string{"example.com/" + imported}}
	}
	add("self", "self")
	add("a", "b")
	add("b", "a")
	p := NewProvider(meta, Options{})

	for _, pkgPath := range []string{"example.com/self", "example.com/a"} {
		done := make(chan error, 1)
		var cp *CheckedPackage
		go func() {
			var err error
			cp, err = p.Package(context.Background(), pkgPath)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Package(%s): %v", pkgPath, err)
			}
			if !cp.Incomplete() {
				t.Errorf("Package(%s) is not marked incomplete", pkgPath)
			}
		case <-time.After(time.Minute):
			t.Fatalf("Package(%s) did not return", pkgPath)
		}
	}
}

// gatedMetadataSource holds the first check of each package, which asks for
// its metadata, until release is closed.
type gatedMetadataSource struct {
	cycleMetadataSource
	arrived chan string
	release chan struct{}
}

func (m gatedMetadataSource) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	m.arrived <- pkgPath
	<-m.release
	return m.cycleMetadataSource.Package(pkgPath)
}

// TestProvider_Package_ImportCycleFromBothEnds covers two checks entering one
// cycle at once, each at the other's import: neither may wait for the other
// while the other waits for it.
func TestProvider_Package_ImportCycleFromBothEnds(t *testing.T) {
	root := t.TempDir()
	meta := make(cycleMetadataSource)
	for pkg, imported := range map[string]string{"a": "b", "b": "a"} {
		file := filepath.Join(root, pkg+".go")
		src := "package " + pkg + "\n\nimport _ \"example.com/" + imported + "\"\n"
		if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		meta["example.com/"+pkg] = struct {
			file    string
			imports []string
		}{file: file, imports: []string{"example.com/" + imported}}
	}
	gated := gatedMetadataSource{cycleMetadataSource: meta, arrived: make(chan string, 16), release: make(chan struct{})}
	p := NewProvider(gated, Options{})

	paths := []string{"example.com/a", "example.com/b"}
	done := make(chan error, len(paths))
	for _, pkgPath := range paths {
		go func() {
			_, err := p.Package(context.Background(), pkgPath)
			done <- err
		}()
	}
	// Both checks are under way before either resolves its import.
	for range paths {
		<-gated.arrived
	}
	close(gated.release)
	for range paths {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Package: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("two checks of one import cycle wait for each other")
		}
	}
}
