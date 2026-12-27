package xref

import (
	"context"
	"slices"
	"testing"
)

const errorSource = `package a

type E struct{}

func (E) Error() string { return "" }

type W interface {
	error
	Code() int
}

type we struct{}

func (*we) Error() string { return "" }

func (*we) Code() int { return 0 }

type Other interface{ Error() string }

func Use(err error, w W) string {
	return err.Error() + w.Error()
}

type wrapped struct{ error }

type NotOne struct{}

func (NotOne) Error() int { return 0 }
`

// TestErrorImplementations checks the queries on the predeclared error, which
// no package declares, as gopls v0.24.0 answers them on this fixture.
func TestErrorImplementations(t *testing.T) {
	r, root := newFixtureResolver(t, map[string]string{"go.mod": "module example.com/e\n\ngo 1.26\n", "a/a.go": errorSource})

	tests := []struct {
		label  string
		method bool
		want   []string
	}{
		{"its method", true, []string{"a/a.go:14", "a/a.go:18", "a/a.go:5"}},
		{"the type", false, []string{"a/a.go:12", "a/a.go:18", "a/a.go:24", "a/a.go:3", "a/a.go:7"}},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			locs, err := r.ErrorImplementations(context.Background(), tt.method)
			if err != nil {
				t.Fatalf("ErrorImplementations: %v", err)
			}
			if got := inFixture(root, locs); !slices.Equal(got, tt.want) {
				t.Errorf("ErrorImplementations = %v, want %v", got, tt.want)
			}
		})
	}
}
