package langfeat_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// robustSource exercises the shapes of syntax completion repairs.
const robustSource = `package sc

import (
	"errors"
	"strings"
)

type shape[T any] struct {
	items []T
	next  *shape[T]
}

func (s *shape[T]) each(yield func(T) bool) {
	for _, v := range s.items {
		if !yield(v) {
			return
		}
	}
}

func robust(ch chan int, m map[string][]int, args ...any) (n int, err error) {
outer:
	for i := 0; i < len(m); i++ {
		switch v := args[0].(type) {
		case int:
			n += v
			continue outer
		default:
			break outer
		}
	}
	select {
	case x, ok := <-ch:
		_, _ = x, ok
	case ch <- 1:
	}
	defer func() { _ = recover() }()
	go strings.ToUpper("a")
	if v, ok := m["k"]; ok && len(v[1:2]) > 0 {
		return v[0], errors.New("x")
	} else if err != nil {
		return 0, err
	}
	s := &shape[int]{items: []int{1, 2}, next: nil}
	for v := range s.each {
		n += v
	}
	var fn func(int) string = func(i int) string { return strings.Repeat("a", i) }
	_ = map[string]shape[string]{"a": {items: []string{fn(n)}}}
	return n, nil
}
`

// TestCompletion_EveryPosition completes at every offset of a source, as
// typed up to there and as part of the whole file, which must neither panic
// nor fail on anything but a file with no package clause yet.
func TestCompletion_EveryPosition(t *testing.T) {
	opts := langfeat.CompletionOptions{Snippets: true, Placeholders: true, Postfix: true}
	check := func(t *testing.T, f completionFixture) {
		t.Helper()
		for offset := range len(f.text) + 1 {
			list, err := langfeat.CompletionWithOptions(context.Background(), f.cp, f.text, f.path, offset, opts)
			if err != nil {
				t.Fatalf("offset %d: %v", offset, err)
			}
			for _, r := range []langfeat.Range{list.Insert, list.Replace} {
				if len(list.Items) > 0 && (r.StartOffset < 0 || r.StartOffset > offset || r.EndOffset < offset || r.EndOffset > len(f.text)) {
					t.Fatalf("offset %d: range %+v does not contain it", offset, r)
				}
			}
		}
	}

	t.Run("whole file", func(t *testing.T) {
		check(t, newCompletionFixture(t, robustSource+cursorMarker))
	})

	t.Run("fixture package", func(t *testing.T) {
		src, err := os.ReadFile(filepath.Join("testdata", "completionmod", "dep", "dep.go"))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		f := newCompletionFixture(t, strings.Replace(string(src), "package dep", "package sc", 1)+cursorMarker)
		check(t, f)
	})

	// The server answers requests concurrently over one checked package.
	t.Run("concurrently", func(t *testing.T) {
		f := newCompletionFixture(t, robustSource+cursorMarker)
		var wg sync.WaitGroup
		for worker := range 4 {
			wg.Go(func() {
				for offset := worker; offset < len(f.text); offset += 4 {
					if _, err := langfeat.CompletionWithOptions(context.Background(), f.cp, f.text, f.path, offset, opts); err != nil {
						t.Errorf("offset %d: %v", offset, err)
						return
					}
				}
			})
		}
		wg.Wait()
	})

	t.Run("while typing", func(t *testing.T) {
		start := strings.Index(robustSource, "func robust")
		for end := start; end < len(robustSource); end += 7 {
			f := newCompletionFixture(t, robustSource[:end]+cursorMarker)
			if _, err := langfeat.CompletionWithOptions(context.Background(), f.cp, f.text, f.path, f.offset, opts); err != nil {
				t.Fatalf("typed up to %q: %v", robustSource[max(0, end-20):end], err)
			}
		}
	})
}
