package filestat_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sivchari/golance/internal/filestat"
)

func goFile(name string) bool { return strings.HasSuffix(name, ".go") }

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// size is what a Stat says of path: its size, or -1 if it says it is missing.
func size(t *testing.T, c *filestat.Cache, path string) int64 {
	t.Helper()
	info, err := c.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		return -1
	}
	return info.Size()
}

// A Stat is answered from memory only for what the client reports changes of.
func TestCache_Remembers(t *testing.T) {
	tests := []struct {
		name string
		// path returns the file to stat, having made what leads to it.
		path       func(t *testing.T, root string) string
		unwatched  bool
		remembered bool
	}{
		{name: "a watched file", path: func(_ *testing.T, root string) string { return filepath.Join(root, "a.go") }, remembered: true},
		{name: "a missing watched file", path: func(_ *testing.T, root string) string { return filepath.Join(root, "missing.go") }, remembered: true},
		{name: "before the client watches", path: func(_ *testing.T, root string) string { return filepath.Join(root, "a.go") }, unwatched: true},
		{name: "a file the patterns miss", path: func(_ *testing.T, root string) string { return filepath.Join(root, "a.txt") }},
		{name: "a file outside the workspace", path: func(t *testing.T, _ string) string { return filepath.Join(t.TempDir(), "a.go") }},
		{name: "through a symlinked directory", path: func(t *testing.T, root string) string {
			t.Helper()
			link := filepath.Join(root, "link")
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			return filepath.Join(link, "a.go")
		}},
		{name: "a symlinked file", path: func(t *testing.T, root string) string {
			t.Helper()
			target := filepath.Join(t.TempDir(), "target.go")
			write(t, target, "a")
			link := filepath.Join(root, "linked.go")
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			return link
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "a.go"), "a")
			write(t, filepath.Join(root, "a.txt"), "a")
			path := tt.path(t, root)
			if !strings.Contains(path, "missing") {
				write(t, path, "a")
			}
			c := filestat.New(goFile, filestat.WithRecheck(time.Hour))
			c.AddRoot(root)
			if !tt.unwatched {
				c.Watch()
			}
			before := size(t, c, path)
			write(t, path, "changed")
			after := size(t, c, path)
			if remembered := before == after; remembered != tt.remembered {
				t.Errorf("sizes %d then %d: remembered = %v, want %v", before, after, remembered, tt.remembered)
			}
			c.Forget()
			if got := size(t, c, path); got != int64(len("changed")) {
				t.Errorf("size after Forget = %d, want %d", got, len("changed"))
			}
		})
	}
}

// A removed workspace folder is no longer watched.
func TestCache_RemoveRoot(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.go")
	write(t, path, "a")
	c := filestat.New(goFile, filestat.WithRecheck(time.Hour))
	c.AddRoot(root)
	c.Watch()
	size(t, c, path)
	c.RemoveRoot(root)
	write(t, path, "changed")
	if got := size(t, c, path); got != int64(len("changed")) {
		t.Errorf("size = %d, want %d", got, len("changed"))
	}
}

// What the client never reported is found behind the first answer given after
// a while, and reported.
func TestCache_Recheck(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, dir string)
		want   []filestat.Change
	}{
		{
			name:   "a changed file",
			change: func(t *testing.T, dir string) { write(t, filepath.Join(dir, "a.go"), "changed") },
			want:   []filestat.Change{{Path: "a.go", Kind: filestat.Changed}},
		},
		{
			name:   "a new file",
			change: func(t *testing.T, dir string) { write(t, filepath.Join(dir, "b.go"), "b") },
			want:   []filestat.Change{{Path: "b.go", Kind: filestat.Created}},
		},
		{
			name: "a removed file",
			change: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, "a.go")); err != nil {
					t.Fatalf("remove: %v", err)
				}
			},
			want: []filestat.Change{{Path: "a.go", Kind: filestat.Removed}},
		},
		{name: "nothing", change: func(*testing.T, string) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "a.go")
				write(t, path, "a")

				var mu sync.Mutex
				var got []filestat.Change
				c := filestat.New(goFile, filestat.WithRecheck(time.Second), filestat.OnChange(func(changes []filestat.Change) {
					mu.Lock()
					defer mu.Unlock()
					got = append(got, changes...)
				}))
				c.AddRoot(dir)
				c.Watch()
				statAll(t, c, dir, path)
				tt.change(t, dir)

				statAll(t, c, dir, path)
				synctest.Wait()
				if len(got) != 0 {
					t.Fatalf("changes before the interval passed: %v", got)
				}

				time.Sleep(2 * time.Second)
				info, err := c.Stat(path)
				if err != nil || info.Size() != 1 {
					t.Fatalf("first answer after the interval = %v, %v; want the remembered one", info, err)
				}
				statAll(t, c, dir, path)
				synctest.Wait()

				mu.Lock()
				defer mu.Unlock()
				var want []filestat.Change
				for _, w := range tt.want {
					w.Path = filepath.Join(dir, w.Path)
					want = append(want, w)
				}
				if !slices.Equal(distinct(got), want) {
					t.Fatalf("changes = %v, want %v", got, want)
				}
				if len(want) == 0 {
					return
				}
				wantDisk(t, c, path)
			})
		})
	}
}

func statAll(t *testing.T, c *filestat.Cache, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := c.Stat(p); err != nil && !os.IsNotExist(err) {
			t.Fatalf("Stat(%s): %v", p, err)
		}
	}
}

// wantDisk fails unless c answers of path as the file system does.
func wantDisk(t *testing.T, c *filestat.Cache, path string) {
	t.Helper()
	now, err := c.Stat(path)
	disk, diskErr := os.Stat(path)
	if (err == nil) != (diskErr == nil) || err == nil && now.Size() != disk.Size() {
		t.Errorf("answer after the check = %v, %v; want the disk's %v, %v", now, err, disk, diskErr)
	}
}

// distinct drops the changes a directory and a file both found.
func distinct(changes []filestat.Change) []filestat.Change {
	var out []filestat.Change
	for _, c := range changes {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}
