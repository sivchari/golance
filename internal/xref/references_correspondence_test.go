package xref

import (
	"context"
	"testing"
)

// TestReferences_CorrespondingMethods checks that an interface method and the
// concrete method implementing it share their call sites, asked from either,
// and that an interface or a type whose Say differs in signature shares none.
func TestReferences_CorrespondingMethods(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod": "module example.com/refcorr\n\ngo 1.23\n",
		"iface/iface.go": `package iface

type Talker interface {
	Say() string
}

type Loud interface {
	Say(volume int) string
}
`,
		"impl/impl.go": `package impl

type Concrete struct{}

func (c Concrete) Say() string { return "hi" }
`,
		"blaster/blaster.go": `package blaster

type Blaster struct{}

func (b Blaster) Say(volume int) string { return "HI" }
`,
		"use/use.go": `package use

import (
	"example.com/refcorr/blaster"
	"example.com/refcorr/iface"
	"example.com/refcorr/impl"
)

func CallTalker(t iface.Talker) string {
	return t.Say()
}

func CallLoud(l iface.Loud) string {
	return l.Say(5)
}

func CallConcrete() string {
	return impl.Concrete{}.Say()
}

func CallBlaster() string {
	return blaster.Blaster{}.Say(5)
}
`,
	})
	r, _ := newResolverForDir(t, root)

	for _, query := range []string{"iface/iface.go", "impl/impl.go"} {
		path, line, col := at(t, root, query, "Say", 0)
		locs, err := r.References(context.Background(), path, line, col, false)
		if err != nil {
			t.Fatalf("References from %s: %v", query, err)
		}
		assertStrings(t, locationStrings(root, locs), []string{"use/use.go:10", "use/use.go:18"})
	}
}

// TestReferences_PromotedCorrespondingMethods covers a concrete type that gets
// Say by embedding: the call through it must be found whether the embedded type
// implements the interface itself or only the embedder does, and the call
// through the interface must be found from the embedded method.
func TestReferences_PromotedCorrespondingMethods(t *testing.T) {
	tests := []struct {
		name    string
		methods string // Talker's methods
		own     string // what Concrete declares itself
		query   string // file whose Say is asked about
	}{
		{name: "from the interface", methods: "Say() string", query: "iface/iface.go"},
		{name: "from the interface only the embedder implements", methods: "Say() string\n\tName() string", own: "func (Concrete) Name() string { return \"\" }\n", query: "iface/iface.go"},
		{name: "from the embedded method", methods: "Say() string", query: "base/base.go"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeFixture(t, map[string]string{
				"go.mod":         "module example.com/refcorrembed\n\ngo 1.23\n",
				"iface/iface.go": "package iface\n\ntype Talker interface {\n\t" + tt.methods + "\n}\n",
				"base/base.go": `package base

type Base struct{}

func (b Base) Say() string { return "hi" }
`,
				"impl/impl.go": `package impl

import "example.com/refcorrembed/base"

type Concrete struct {
	base.Base
}

` + tt.own,
				"use/use.go": `package use

import (
	"example.com/refcorrembed/iface"
	"example.com/refcorrembed/impl"
)

func CallInterface(t iface.Talker) string {
	return t.Say()
}

func CallConcrete() string {
	return impl.Concrete{}.Say()
}
`,
			})
			r, _ := newResolverForDir(t, root)

			path, line, col := at(t, root, tt.query, "Say", 0)
			locs, err := r.References(context.Background(), path, line, col, false)
			if err != nil {
				t.Fatalf("References: %v", err)
			}
			assertStrings(t, locationStrings(root, locs), []string{"use/use.go:13", "use/use.go:9"})
		})
	}
}
