package gap

import "iter"

type list[T any] struct {
	v    T
	next *list[T]
}

func (l *list[T]) All() iter.Seq[T] {
	return func(yield func(T) bool) {
		for v := range l.next.All() {
			yield(v)
		}
	}
}

func Assigned(n int) iter.Seq[int] {
	seq := func(yield func(int) bool) {
		for v := range Assigned(n - 1) {
			if !yield(v) {
				return
			}
		}
	}
	return seq
}

type Seq = iter.Seq[int]

func Aliased(n int) Seq {
	return func(yield func(int) bool) {
		for v := range Aliased(n - 1) {
			if !yield(v) {
				return
			}
		}
	}
}

func Unnamed(n int) func(func(int) bool) {
	return func(yield func(int) bool) {
		for v := range Unnamed(n - 1) {
			if !yield(v) {
				return
			}
		}
	}
}

type Named iter.Seq[int]

func NamedSeq(n int) Named {
	return func(yield func(int) bool) {
		for v := range NamedSeq(n - 1) {
			if !yield(v) {
				return
			}
		}
	}
}

func Extra(n int) (iter.Seq[int], error) {
	return func(yield func(int) bool) {
		s, _ := Extra(n - 1)
		for v := range s {
			if !yield(v) {
				return
			}
		}
	}, nil
}

func Slice(n int) []int {
	for _, v := range Slice(n - 1) {
		println(v)
	}
	return nil
}

func Paren(n int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for v := range Paren(n - 1) {
			if !yield(v) {
				return
			}
		}
	}
}

var _ list[int]
