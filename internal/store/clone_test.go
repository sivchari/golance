package store

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestClonePath_CopiesReadableContent verifies that a clone of a bbolt
// database, taken while the source is still open (simulating a live
// writer's exclusive lock), holds what was written to the source, and that
// the writer's own handle stays writable.
func TestClonePath_CopiesReadableContent(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "shared.db")
	src, err := Open(srcPath)
	if err != nil {
		t.Fatalf("Open(src): %v", err)
	}
	t.Cleanup(func() { _ = src.Close() })

	const pkgHash = 42
	want := UnitPointer{BlobKey: 1, ContentHash: 2, ExportHash: 3, Files: []FileStat{}}
	if err := src.PutUnit(&UnitEntry{PkgHash: pkgHash, Pointer: want}); err != nil {
		t.Fatalf("PutUnit: %v", err)
	}

	dstPath := filepath.Join(t.TempDir(), "clone.db")
	if err := ClonePath(srcPath, dstPath); err != nil {
		t.Fatalf("ClonePath: %v", err)
	}
	if err := src.PutBuildFingerprint("still-writable-after-clone"); err != nil {
		t.Errorf("src no longer writable after ClonePath: %v", err)
	}

	dst, err := OpenReadOnlyTimeout(dstPath, openTimeout)
	if err != nil {
		t.Fatalf("OpenReadOnlyTimeout(clone): %v", err)
	}
	defer func() { _ = dst.Close() }()

	got, err := dst.GetUnit(context.Background(), pkgHash)
	if err != nil {
		t.Fatalf("GetUnit(clone): %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GetUnit(clone) = %+v, want %+v", got, want)
	}
}

// TestClonePath_MissingSourceErrors verifies that cloning a nonexistent
// source reports an error and never leaves a partial dst file behind.
func TestClonePath_MissingSourceErrors(t *testing.T) {
	srcPath := filepath.Join(t.TempDir(), "does-not-exist.db")
	dstPath := filepath.Join(t.TempDir(), "clone.db")

	if err := ClonePath(srcPath, dstPath); err == nil {
		t.Fatal("ClonePath(missing src) = nil error, want non-nil")
	}
	if _, err := os.Stat(dstPath); !os.IsNotExist(err) {
		t.Errorf("ClonePath(missing src) left dst behind: err = %v, want IsNotExist", err)
	}
}

// TestReplaceByCopy_FailedCopyLeavesDestination covers a copy cut short, which
// must not leave a part of the source where a database is read from.
func TestReplaceByCopy_FailedCopyLeavesDestination(t *testing.T) {
	for name, before := range map[string]map[string]string{
		"no destination":       {},
		"existing destination": {"clone.db": "old"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range before {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatalf("write %s: %v", file, err)
				}
			}
			cut := errors.New("cut short")
			err := replaceByCopy("unused", filepath.Join(dir, "clone.db"), func(_, tmp string) error {
				if err := os.WriteFile(tmp, []byte("half"), 0o600); err != nil {
					return err
				}
				return cut
			})
			if !errors.Is(err, cut) {
				t.Fatalf("replaceByCopy = %v, want %v", err, cut)
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read %s: %v", dir, err)
			}
			after := map[string]string{}
			for _, e := range entries {
				content, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					t.Fatalf("read %s: %v", e.Name(), err)
				}
				after[e.Name()] = string(content)
			}
			if !maps.Equal(after, before) {
				t.Errorf("directory holds %q after a failed copy, want %q", after, before)
			}
		})
	}
}
