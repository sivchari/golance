package xref

import (
	"context"
	"testing"
)

// TestReferences_MethodWithoutExportData covers methods that export data does
// not carry, on an unexported type or interface or in a _test.go file: their
// call sites, direct and through an interface, come from facts.
func TestReferences_MethodWithoutExportData(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		query string // file declaring Get first
		want  []string
	}{
		{
			name: "unexported receiver",
			files: map[string]string{
				"repo/repo.go": `package repo

type item struct{}

func (item) Get() int { return 0 }

func CallDirect() int { return item{}.Get() }
`,
			},
			query: "repo/repo.go",
			want:  []string{"repo/repo.go:7"},
		},
		{
			name: "unexported receiver behind an exported interface",
			files: map[string]string{
				"iface/iface.go": `package iface

type Fetcher interface {
	Get() int
}
`,
				"repo/repo.go": `package repo

import "example.com/m/iface"

type item struct{}

func (item) Get() int { return 0 }

func NewRepo() iface.Fetcher { return item{} }

func CallDirect() int { return item{}.Get() }
`,
				"use/use.go": `package use

import "example.com/m/iface"

func CallInterface(f iface.Fetcher) int { return f.Get() }
`,
			},
			query: "repo/repo.go",
			want:  []string{"repo/repo.go:11", "use/use.go:5"},
		},
		{
			name: "unexported interface",
			files: map[string]string{
				"repo/repo.go": `package repo

type fetcher interface {
	Get() int
}

type Impl struct{}

func (Impl) Get() int { return 0 }

func CallInterface(f fetcher) int { return f.Get() }

func CallConcrete() int { return Impl{}.Get() }
`,
			},
			query: "repo/repo.go",
			want:  []string{"repo/repo.go:11", "repo/repo.go:13"},
		},
		{
			name: "declared in a test file",
			files: map[string]string{
				"mock/mock.go": "package mock\n\ntype Real struct{}\n",
				"mock/mock_test.go": `package mock

type fake struct{}

func (fake) Get() int { return 0 }
`,
				"mock/other_test.go": `package mock

func useFake() int { return fake{}.Get() }
`,
			},
			query: "mock/mock_test.go",
			want:  []string{"mock/other_test.go:3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.files["go.mod"] = "module example.com/m\n\ngo 1.23\n"
			root := writeFixture(t, tt.files)
			r, _ := newResolverForDir(t, root)

			path, line, col := at(t, root, tt.query, "Get", 0)
			locs, err := r.References(context.Background(), path, line, col, false)
			if err != nil {
				t.Fatalf("References: %v", err)
			}
			assertStrings(t, locationStrings(root, locs), tt.want)
		})
	}
}
