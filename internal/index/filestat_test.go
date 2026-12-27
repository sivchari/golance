package index

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTempFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestFilesStatMatch changes one recorded property of a file at a time, so
// that a property statFiles fails to record is noticed.
func TestFilesStatMatch(t *testing.T) {
	tests := []struct {
		name string
		// change alters the recorded file at a and returns the package's
		// files afterwards.
		change func(a string) ([]string, error)
		want   bool
	}{
		{"untouched", func(a string) ([]string, error) {
			return []string{a}, nil
		}, true},
		{"size only", func(a string) ([]string, error) {
			fi, err := os.Stat(a)
			if err != nil {
				return nil, err
			}
			return []string{a}, errors.Join(os.WriteFile(a, []byte("package a\n\nvar X = 1\n"), 0o600), os.Chtimes(a, fi.ModTime(), fi.ModTime()))
		}, false},
		{"mtime only", func(a string) ([]string, error) {
			future := time.Now().Add(time.Hour)
			return []string{a}, os.Chtimes(a, future, future)
		}, false},
		{"file added", func(a string) ([]string, error) {
			b := filepath.Join(filepath.Dir(a), "b.go")
			return []string{a, b}, os.WriteFile(b, []byte("package a\n"), 0o600)
		}, false},
		{"every file removed from the package", func(string) ([]string, error) {
			return nil, nil
		}, false},
		{"renamed", func(a string) ([]string, error) {
			b := filepath.Join(filepath.Dir(a), "renamed.go")
			return []string{b}, os.Rename(a, b)
		}, false},
		{"file gone", func(a string) ([]string, error) {
			return []string{a}, os.Remove(a)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := writeTempFile(t, t.TempDir(), "a.go", []byte("package a\n"))
			stored, err := statFiles([]string{a}, "", false)
			if err != nil {
				t.Fatalf("statFiles: %v", err)
			}
			files, err := tt.change(a)
			if err != nil {
				t.Fatalf("change: %v", err)
			}
			if got := filesStatMatch(files, stored, "", false); got != tt.want {
				t.Errorf("filesStatMatch() = %v, want %v", got, tt.want)
			}
		})
	}
}
