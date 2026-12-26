package gap

import "iter"

func P1(yield func(int) bool) {
	ok := yield(1)
	if !ok {
		return
	}
	yield(2)
}

func P2(yield func(int) bool) {
	ok := yield(1)
	if ok {
		yield(2)
	}
}

func P3(yield func(int) bool) {
	ok := yield(1) && yield(2)
	if !ok {
		return
	}
	yield(3)
}

func P5(yield func(int) bool) {
	for {
		if !yield(1) {
			break
		}
	}
	yield(2)
}

func P6(yield func(int) bool) {
	ok := true
	for ok {
		ok = yield(1)
	}
}

func P7(yield func(int) bool) {
	f := func() {
		yield(1)
		yield(2)
	}
	f()
}

func P8() {
	yield := func(int) bool { return true }
	yield(1)
	yield(2)
}

type T struct{ yield func(int) bool }

func (t T) P9() {
	t.yield(1)
	t.yield(2)
}

func P10(yield func(int) (bool, error)) {
	yield(1)
	yield(2)
}

func P11(yield func(int) bool) {
	switch {
	case !yield(1):
		return
	}
	yield(2)
}

func P12(yield func(int) bool) {
	println(yield(1))
	yield(2)
}

func P13(seq iter.Seq[int], yield func(int) bool) {
	for v := range seq {
		yield(v)
	}
}

func P14(seq iter.Seq[int], yield func(int) bool) {
	for v := range seq {
		if !yield(v) {
			return
		}
	}
}

func P15(yield func(int) bool) {
	go yield(1)
	yield(2)
}

func P16(yield func(int) bool) {
	ok := yield(1)
	ok = ok && yield(2)
	_ = ok
}

func P17(yield func(int) bool) {
	ok := yield(1)
	x := !ok
	if x {
		return
	}
	yield(2)
}

func P18(yield func(int) bool) bool {
	yield(1)
	return yield(2)
}

func P19(n int, yield func(int) bool) {
	var stopped bool
	f := func(i int) {
		if !stopped {
			stopped = !yield(i)
		}
	}
	f(n)
	f(n)
}

func P20(yield func(int) bool) {
	for i := 0; i < 3; i++ {
		if !yield(i) {
			println()
		}
	}
}

func P21(Yield func(int) bool) {
	Yield(1)
	Yield(2)
}

func P22(yield func() bool) {
	yield()
	yield()
}
