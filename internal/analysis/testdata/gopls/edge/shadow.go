package gap

import (
	"errors"
	"io/fs"
)

type FooErr struct{}

func (*FooErr) Error() string { return "" }

func useErr(error) {}

func Cond(err error, b bool) {
	if err, ok := errors.AsType[*FooErr](err); ok && b {
		useErr(err)
	} else if err, ok := errors.AsType[*fs.PathError](err); ok {
		useErr(err)
	}
}

func Negated(err error) {
	if err, ok := errors.AsType[*FooErr](err); !ok {
		useErr(err)
	} else if err, ok := errors.AsType[*fs.PathError](err); ok {
		useErr(err)
	}
}

func ElseBlock(err error) {
	if err, ok := errors.AsType[*FooErr](err); ok {
		useErr(err)
	} else {
		if err, ok := errors.AsType[*fs.PathError](err); ok {
			useErr(err)
		}
	}
}

func NoInit(err error) {
	err, ok := errors.AsType[*FooErr](err)
	if ok {
		useErr(err)
	} else if err, ok := errors.AsType[*fs.PathError](err); ok {
		useErr(err)
	}
}

func Is(err error) {
	if err, ok := errors.AsType[*FooErr](err); ok {
		useErr(err)
	} else if errors.Is(err, fs.ErrNotExist) {
		useErr(err)
	}
}
