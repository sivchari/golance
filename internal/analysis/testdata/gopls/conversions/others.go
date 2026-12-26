package gap

import (
	"errors"
	"io/fs"
)

type Cmp struct{}

func (Cmp) Error() string { return "" }

type App struct{}

func (App) Error() string { return "" }

type Idx struct{}

func (Idx) Error() string { return "" }

type Rng struct{}

func (Rng) Error() string { return "" }

type Ch struct{}

func (Ch) Error() string { return "" }

type Pan struct{}

func (Pan) Error() string { return "" }

type Del struct{}

func (Del) Error() string { return "" }

func Use4(err error, list []error, m map[error]int, ch chan Rng, v []Rng, vch []Ch) {
	_ = err == Cmp{}
	list = append(list, App{})
	_ = m[Idx{}]
	for _, err = range v {
	}
	for _, c := range vch {
		select {
		case err = <-ch:
		}
		_ = c
	}
	panic(Pan{})
	delete(m, Del{})
	pe := fs.PathError{}
	var target *fs.PathError
	_ = errors.As(err, &target)
	var a error = &pe
	_ = a
	var b any = pe
	_ = b
}

type Ext struct{ fs.PathError }

var _ error = new(fs.PathError)
