package gap

import (
	"errors"
	"io/fs"
	"os"
)

type FooErr struct{}

func (*FooErr) Error() string { return "" }

type BarErr struct{}

func (*BarErr) Error() string { return "" }

func useErr(error) {}

func Shadow1(err error) {
	if err, ok := errors.AsType[*FooErr](err); ok {
		useErr(err)
	} else if err, ok := errors.AsType[*BarErr](err); ok {
		useErr(err)
	}
}

func Shadow3(err error) {
	if err, ok := errors.AsType[*FooErr](err); ok {
		useErr(err)
	} else if err, ok := errors.AsType[*BarErr](err); ok {
		useErr(err)
	} else if err, ok := errors.AsType[*fs.PathError](err); ok {
		useErr(err)
	} else {
		useErr(err)
	}
}

func ShadowMixed(err error) {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		useErr(pe)
	} else if err, ok := errors.AsType[*BarErr](err); ok {
		useErr(err)
	}
}

func ShadowOther(err error) {
	if x, ok := os.LookupEnv("x"); ok {
		println(x)
	} else if err, ok := errors.AsType[*FooErr](err); ok {
		useErr(err)
	} else if _, ok := errors.AsType[*BarErr](err); ok {
		println()
	}
}

func ShadowDiffName(err error) {
	if e, ok := errors.AsType[*FooErr](err); ok {
		useErr(e)
	} else if e2, ok := errors.AsType[*BarErr](e); ok {
		useErr(e2)
	}
}

func ShadowPlainElse(err error) {
	err, ok := errors.AsType[*FooErr](err)
	if ok {
		useErr(err)
	}
}

func ShadowNested(err error) {
	if err, ok := errors.AsType[*FooErr](err); ok {
		if err, ok := errors.AsType[*BarErr](err); ok {
			useErr(err)
		}
	}
}
