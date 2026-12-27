package symbols

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"runtime"
	"slices"
	"sync"
	"testing"
)

type memoryCache struct {
	mu    sync.Mutex
	blobs map[uint64][]byte
}

func (c *memoryCache) Load(key uint64) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	blob, ok := c.blobs[key]
	return blob, ok
}

func (c *memoryCache) Store(blobs map[uint64][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.Copy(c.blobs, blobs)
}

const keyed = 7

// cachedIndex returns an Index over one keyed package of two files, and the
// paths it read so far.
func cachedIndex(cache Cache, files map[string]string) (x *Index, read func() []string) {
	var (
		mu    sync.Mutex
		paths []string
	)
	x = New(func(path string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, path)
		src, ok := files[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return []byte(src), nil
	}, WithCache(cache))
	x.SetPackages([]Package{{Path: "gopkg.in/yaml.v3", Name: "yaml", Key: keyed, Files: []string{"/d/yaml.go", "/d/node.go"}}})
	return x, func() []string {
		mu.Lock()
		defer mu.Unlock()
		slices.Sort(paths)
		return paths
	}
}

func yamlFiles() map[string]string {
	return map[string]string{"/d/yaml.go": depSrc, "/d/node.go": "package yaml\n\ntype Node struct{ Square int }\n"}
}

func TestIndex_CachedPackageIsNotReadAgain(t *testing.T) {
	cache := &memoryCache{blobs: map[uint64][]byte{}}
	x, _ := cachedIndex(cache, yamlFiles())
	want, err := x.Search(context.Background(), "square", 10)
	if err != nil || len(want) == 0 {
		t.Fatalf("Search = %v, %v, want symbols", want, err)
	}
	again, read := cachedIndex(cache, yamlFiles())
	got, err := again.Search(context.Background(), "square", 10)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("Search from the cache = %v, %v, want %v", got, err, want)
	}
	if paths := read(); len(paths) != 0 {
		t.Errorf("read %v, want nothing", paths)
	}
}

func TestIndex_ChangedFileIsNotTakenFromTheCache(t *testing.T) {
	cache := &memoryCache{blobs: map[uint64][]byte{}}
	x, _ := cachedIndex(cache, yamlFiles())
	names(t, x, "square", 10)
	kept := maps.Clone(cache.blobs)

	files := yamlFiles()
	files["/d/node.go"] = "package yaml\n\nfunc SquareNode() {}\n"
	x.read = func(path string) ([]byte, error) { return []byte(files[path]), nil }
	x.Changed("/d/node.go")
	if got := names(t, x, "squarenode", 10); !slices.Contains(got, "SquareNode") {
		t.Errorf("Search after a change = %v, want SquareNode", got)
	}
	if !maps.EqualFunc(cache.blobs, kept, slices.Equal) {
		t.Error("an edited file reached the cache")
	}
}

// A package with a file that cannot be read is not kept.
func TestIndex_WhatIsNotWholeIsNotCached(t *testing.T) {
	cache := &memoryCache{blobs: map[uint64][]byte{}}
	x, _ := cachedIndex(cache, map[string]string{"/d/yaml.go": depSrc})
	names(t, x, "square", 10)
	if len(cache.blobs) != 0 {
		t.Errorf("cached %d blobs, want none", len(cache.blobs))
	}
}

// canceledSearch returns an Index of many one-file packages after a search
// canceled once the first file had been read, and the packages' files.
func canceledSearch(t *testing.T, opts ...Option) (*Index, []string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	x := New(func(string) ([]byte, error) {
		cancel()
		return []byte(depSrc), nil
	}, opts...)
	// More than one search parses at once, so that some are left.
	files := make([]string, 4*runtime.GOMAXPROCS(0))
	packages := make([]Package, len(files))
	for i := range files {
		files[i] = fmt.Sprintf("/d/p%d/yaml.go", i)
		packages[i] = Package{Path: fmt.Sprintf("example.com/p%d", i), Name: "yaml", Key: uint64(i + 1), Files: files[i : i+1]}
	}
	x.SetPackages(packages)
	if _, err := x.Search(ctx, "squarer", len(files)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Search = %v, want context.Canceled", err)
	}
	return x, files
}

// A file parsed before a search was canceled and changed after it is parsed
// once, not by two goroutines at a time.
func TestIndex_ChangeAfterACanceledSearch(t *testing.T) {
	x, files := canceledSearch(t)
	for _, path := range files {
		x.Changed(path)
	}

	x.mu.Lock()
	x.apply()
	pending := slices.Clone(x.pending)
	x.mu.Unlock()
	slices.Sort(pending)
	if distinct := len(slices.Compact(slices.Clone(pending))); distinct != len(pending) {
		t.Errorf("%d of %d files are to be parsed twice", len(pending)-distinct, len(files))
	}
	if got := names(t, x, "squarer", len(files)); len(got) != len(files) {
		t.Errorf("Search found %d symbols, want %d", len(got), len(files))
	}
}

// A canceled search, as typing a query causes, keeps no package from being
// cached by the next one.
func TestIndex_CanceledSearchStillCachesEveryPackage(t *testing.T) {
	cache := &memoryCache{blobs: map[uint64][]byte{}}
	x, files := canceledSearch(t, WithCache(cache))
	names(t, x, "squarer", 1)
	if len(cache.blobs) != len(files) {
		t.Errorf("cached %d packages, want %d", len(cache.blobs), len(files))
	}
}

func TestIndex_DamagedBlobIsParsedAfresh(t *testing.T) {
	cache := &memoryCache{blobs: map[uint64][]byte{}}
	x, _ := cachedIndex(cache, yamlFiles())
	want := names(t, x, "square", 10)
	whole := cache.blobs[keyed]
	for _, blob := range [][]byte{whole[:len(whole)-3], []byte("not a blob"), {0xff, 0xff, 0xff, 0xff, 0xff}} {
		cache.blobs[keyed] = blob
		again, _ := cachedIndex(cache, yamlFiles())
		if got := names(t, again, "square", 10); !slices.Equal(got, want) {
			t.Errorf("Search with a blob of %d bytes = %v, want %v", len(blob), got, want)
		}
	}
}

// Workspaces using different packages of one module share its blob: each
// parses what the blob lacks and leaves there what the others put.
func TestIndex_PackagesOfOneKeyShareABlob(t *testing.T) {
	cache := &memoryCache{blobs: map[uint64][]byte{}}
	a := Package{Path: "example.com/m/a", Name: "a", Key: keyed, Files: []string{"/m/a/a.go"}}
	b := Package{Path: "example.com/m/b", Name: "b", Key: keyed, Files: []string{"/m/b/b.go"}}
	read := func(packages ...Package) []string {
		var (
			mu    sync.Mutex
			paths []string
		)
		x := New(func(path string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			paths = append(paths, path)
			return []byte("package p\n\nvar Shared int\n"), nil
		}, WithCache(cache))
		x.SetPackages(packages)
		if got := names(t, x, "shared", 10); len(got) != len(packages) {
			t.Fatalf("Search of %d packages = %v", len(packages), got)
		}
		return paths
	}

	read(a)
	if got := read(a, b); !slices.Equal(got, b.Files) {
		t.Errorf("with a kept, read %v, want %v", got, b.Files)
	}
	for _, p := range []Package{a, b} {
		if got := read(p); len(got) != 0 {
			t.Errorf("with both kept, %s alone read %v", p.Path, got)
		}
	}
}
