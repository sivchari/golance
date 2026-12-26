// Package sigmatch compares method signatures written in their canonical form
// (see internal/index.CanonicalSignature), including those mentioning the
// type parameters of a generic type.
package sigmatch

import (
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/store"
)

// paramMark precedes a type parameter's index in a canonical signature. It
// occurs nowhere else: a struct tag holding it is written escaped.
const paramMark = '\x00'

// genericBit is set in the fingerprint of a signature mentioning a type
// parameter.
const genericBit = 1 << 63

// Param writes the index'th type parameter of a receiver.
func Param(index int) string {
	return string(paramMark) + strconv.Itoa(index)
}

// Fingerprint returns the hash of the canonical signature text, marked if it
// mentions a type parameter.
func Fingerprint(text string) uint64 {
	h := store.Hash(text) &^ genericBit
	if strings.IndexByte(text, paramMark) >= 0 {
		h |= genericBit
	}
	return h
}

// Generic reports whether fingerprint is that of a signature mentioning a
// type parameter, which equality of fingerprints cannot compare.
func Generic(fingerprint uint64) bool { return fingerprint&genericBit != 0 }

// Unify reports whether the canonical signatures a and b are identical under
// some instantiation of their type parameters. Each side's parameters are its
// own, each bound to one type throughout, and their constraints are ignored,
// as gopls does.
func Unify(a, b string) bool {
	x, ok := parse(a)
	if !ok {
		return false
	}
	y, ok := parse(b)
	if !ok {
		return false
	}
	u := unifier{bound: map[variable]term{}}
	return u.unify(term{x, 0}, term{y, 1})
}

// node is a type expression, or a parameter of its side if param >= 0.
type node struct {
	head  string
	kids  []*node
	param int
}

// variable is a type parameter of one side.
type variable struct{ side, index int }

// term is a node of one side.
type term struct {
	n    *node
	side int
}

type unifier struct{ bound map[variable]term }

// resolve follows the bindings of t while it is a bound parameter.
func (u *unifier) resolve(t term) term {
	for t.n.param >= 0 {
		next, ok := u.bound[variable{t.side, t.n.param}]
		if !ok {
			break
		}
		t = next
	}
	return t
}

func (u *unifier) unify(x, y term) bool {
	x, y = u.resolve(x), u.resolve(y)
	switch {
	case x.n.param >= 0:
		return u.bind(variable{x.side, x.n.param}, y)
	case y.n.param >= 0:
		return u.bind(variable{y.side, y.n.param}, x)
	case x.n.head != y.n.head || len(x.n.kids) != len(y.n.kids):
		return false
	}
	for i := range x.n.kids {
		if !u.unify(term{x.n.kids[i], x.side}, term{y.n.kids[i], y.side}) {
			return false
		}
	}
	return true
}

func (u *unifier) bind(v variable, t term) bool {
	if t.n.param >= 0 && (variable{t.side, t.n.param}) == v {
		return true
	}
	if u.occurs(v, t) {
		return false
	}
	u.bound[v] = t
	return true
}

// occurs reports whether v is part of t, which would make binding v to t an
// infinite type.
func (u *unifier) occurs(v variable, t term) bool {
	t = u.resolve(t)
	if t.n.param >= 0 {
		return variable{t.side, t.n.param} == v
	}
	for _, k := range t.n.kids {
		if u.occurs(v, term{k, t.side}) {
			return true
		}
	}
	return false
}
