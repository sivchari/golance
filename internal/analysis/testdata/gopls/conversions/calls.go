package gap

import (
	"errors"
	"io/fs"
)

type A struct{}

func (A) Error() string { return "" }

type B[T any] struct{}

func (B[T]) Error() string { return "" }

type C struct{}

func (C) Error() string { return "" }

func check[T error](T) {}

func Use(err error, list []error, m map[error]int) {
	var e error = fs.PathError{}.Err
	e = &fs.PathError{}
	_ = e
	_ = err == A{}
	list = append(list, &A{})
	_ = func() error { return B[int]{} }
	_ = []error{&B[string]{}}
	check(C{})
	check(&C{})
	_ = m[C{}]
	_ = errors.Is(err, C{})
}

type D struct{}

func (D) Error() string { return "" }

var _ = errors.AsType[D]

type E struct{}

func (E) Error() string { return "" }

type Eface interface {
	error
	comparable
}

func gen[T Eface]() {}

var _ = gen[*E]
