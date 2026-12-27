package xref

import (
	"context"
	"errors"
	"testing"
)

// TestResolveAt_Miss pins that a position with nothing to resolve is a miss
// matching ErrNoSymbolAt, which internal/server answers from the file's syntax
// instead of logging, and that a dependency's file, which is never indexed, is
// one without its facts being looked up.
func TestResolveAt_Miss(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/nosymbolmod\n\ngo 1.23\n")
	writeTestFile(t, dir, "app/app.go", `package app

import "fmt"

func F() int { return len(fmt.Sprintf("x")) }
`)
	r, snap := newResolverForDir(t, dir)
	fmtPkg, ok := snap.Package("fmt")
	if !ok || len(fmtPkg.GoFiles) == 0 {
		t.Fatal("fmt package not found in loaded snapshot")
	}

	for _, file := range []string{goFile(t, snap, "example.com/nosymbolmod/app", "app.go"), fmtPkg.GoFiles[0]} {
		if _, err := r.resolveAt(context.Background(), file, 1, 1); !errors.Is(err, ErrNoSymbolAt) {
			t.Errorf("resolveAt(%s) error = %v, want it to wrap ErrNoSymbolAt", file, err)
		}
	}
	// An empty answer without an error would keep the caller from falling back.
	if _, err := r.Definition(context.Background(), fmtPkg.GoFiles[0], 1, 1); err == nil {
		t.Error("Definition succeeded for a position in a dependency file, want an error")
	}
}
