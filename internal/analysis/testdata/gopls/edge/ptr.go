package gap

import "errors"

type A struct{}

func (A) Error() string { return "" }

type B struct{}

func (B) Error() string { return "" }

type C struct{}

func (C) Error() string { return "" }

type D struct{}

func (D) Error() string { return "" }

type E struct{}

func (E) Error() string { return "" }

type F struct{}

func (F) Error() string { return "" }

type Coded interface {
	error
	Code() int
}

func (A) Code() int { return 0 }

type S struct{ err error }

func Use(err error, ch chan error) (error, int) {
	var e error
	e = A{}
	var c Coded = &A{}
	_, _ = e, c
	_ = S{err: B{}}
	_ = map[int]error{0: &B{}}
	ch <- C{}
	_ = error(&C{})
	switch err.(type) {
	case D:
	case *E:
	}
	_, _ = err.(*D)
	var x error = E{}
	_, _ = errors.AsType[*F](x)
	var y error = F{}
	_ = y
	return nil, 0
}

type (
	G struct{}
	H int
)

func (G) Error() string { return "" }
func (H) Error() string { return "" }

// I is documented.
type I struct {
	x int
} // trailing

func (I) Error() string { return "" }

type J interface{ Error() string }

type K struct{}

func (K) Error(int) string { return "" }

func Local() {
	type L struct{ error }
	_ = L{}
}

type M[T any] struct{}

func (*M[T]) Error() string { return "" }

type N struct{}

func (N) Error() string { return "" }

func F2() (N, int) { return N{}, 0 }

func G2() (error, int) { return F2() }

var _ error = &N{}
