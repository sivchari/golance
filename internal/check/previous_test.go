package check

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/overlay"
)

// Content taken back to what was checked just before is answered with that
// check, unless a dependency changed in between.
func TestEngine_Get_RevertedContent(t *testing.T) {
	tests := []struct {
		name    string
		between func(e *Engine, dir string)
		checks  int64
	}{
		{"nothing in between", func(*Engine, string) {}, 2},
		{"a dependency changed", func(e *Engine, dir string) {
			e.InvalidateDependency([]string{dir})
			e.Wait()
		}, 4},
		{"the unit was forgotten", func(e *Engine, dir string) { e.Forget([]string{dir}) }, 3},
		{"the file was closed", func(e *Engine, dir string) { e.DropPrevious(dir) }, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ov := overlay.New()
			e, root := newTestEngine(t, ov, Options{})
			path := filepath.Join(root, "basic", "basic.go")
			get := func(version int) *CheckedPackage {
				t.Helper()
				setText(ov, path, undefinedText(version))
				cp, err := e.Get(context.Background(), path)
				if err != nil {
					t.Fatalf("Get: %v", err)
				}
				return cp
			}
			first := get(1)
			get(2)
			tt.between(e, filepath.Dir(path))
			again := get(1)

			if units, _ := e.Checks(); units != tt.checks {
				t.Errorf("type-checked %d times, want %d", units, tt.checks)
			}
			if reused := again.Package() == first.Package(); reused != (tt.checks == 2) {
				t.Errorf("answered with the first check = %v, want %v", reused, tt.checks == 2)
			}
		})
	}
}

// A background recheck of reverted content publishes what the earlier check
// found.
func TestEngine_Invalidate_RevertedContentIsPublished(t *testing.T) {
	var out published
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{OnResult: out.record})
	path := filepath.Join(root, "basic", "basic.go")
	for _, version := range []int{1, 2, 1} {
		setText(ov, path, undefinedText(version))
		e.Invalidate(filepath.Dir(path))
		e.Wait()
	}

	if units, _ := e.Checks(); units != 2 {
		t.Errorf("type-checked %d times, want 2", units)
	}
	want := []string{
		"example.com/checkmod/basic: undefined: v1",
		"example.com/checkmod/basic: undefined: v2",
		"example.com/checkmod/basic: undefined: v1",
	}
	if got := summaries(out.all()); !slices.Equal(got, want) {
		t.Errorf("published %q, want %q", got, want)
	}
}
