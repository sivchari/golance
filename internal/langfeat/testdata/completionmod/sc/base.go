// Package sc holds the declarations the completion tests complete against.
package sc

import (
	"context"

	"example.com/completionmod/dep"
)

// Inner is embedded in Outer.
type Inner struct {
	Depth int
	leaf  string
}

// Promoted is promoted through embedding.
func (Inner) Promoted() string { return "" }

// PtrPromoted has a pointer receiver.
func (*Inner) PtrPromoted() {}

// Outer embeds Inner and *dep.Config.
type Outer struct {
	Inner
	*dep.Config
	ID    int
	Label string
}

// Server is a struct used by deep completion.
type Server struct {
	options Options
	logger  *Logger
}

// Options configures a Server.
type Options struct {
	address string
	port    int
}

// Logger logs.
type Logger struct{ prefix string }

// Prefix returns the prefix.
func (l *Logger) Prefix() string { return l.prefix }

// Shape is an interface.
type Shape interface {
	Area() float64
}

// Square is a Shape.
type Square struct{ Side float64 }

// Area implements Shape.
func (s Square) Area() float64 { return s.Side * s.Side }

// Level is a local enumeration.
type Level int

// Levels.
const (
	LevelDebug Level = iota
	LevelInfo
	LevelError
)

func takesContext(ctx context.Context, n int) {}

func takesStrings(sep string, parts ...string) {}

func newShape() Shape { return Square{} }

func twoValues() (int, error) { return 0, nil }

func genericFirst[T any](s []T, def T) T { return def }

var _ = dep.Red
