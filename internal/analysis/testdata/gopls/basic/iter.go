package gap

import (
	"iter"
	"maps"
)

type tree struct {
	value       int
	left, right *tree
}

func (t *tree) All() iter.Seq[int] {
	return func(yield func(int) bool) {
		if t != nil {
			for elem := range t.left.All() {
				if !yield(elem) {
					return
				}
			}
			if !yield(t.value) {
				return
			}
			for elem := range t.right.All() {
				if !yield(elem) {
					return
				}
			}
		}
	}
}

func Walk(n int) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		for a, b := range Walk(n - 1) {
			if !yield(a, b) {
				return
			}
		}
	}
}

func Direct(n int) iter.Seq[int] {
	for v := range Direct(n - 1) {
		println(v)
	}
	return nil
}

func NotRange(n int) iter.Seq[int] {
	return func(yield func(int) bool) {
		NotRange(n - 1)(yield)
	}
}

func Other(n int, m map[int]int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for k := range maps.Keys(m) {
			if !yield(k) {
				return
			}
		}
		x := Other(n-1, m)
		for k := range x {
			if !yield(k) {
				return
			}
		}
	}
}

func Generic[T any](s []T) iter.Seq[T] {
	return func(yield func(T) bool) {
		for v := range Generic[T](s[1:]) {
			if !yield(v) {
				return
			}
		}
	}
}

var _ tree
