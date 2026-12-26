package gap

import "iter"

func Two(yield func(int) bool) {
	yield(1)
	yield(2)
}

func Single(yield func(int) bool) {
	yield(1)
}

func ThenReturn(yield func(int) bool) {
	yield(1)
	return
}

func Loop(yield func(int) bool) {
	for i := range 10 {
		yield(i)
	}
}

func Checked(yield func(int) bool) {
	if !yield(1) {
		return
	}
	yield(2)
}

func CheckedIgnored(yield func(int) bool) {
	ok := yield(1)
	_ = ok
	yield(2)
}

func Blank(yield func(int) bool) {
	_ = yield(1)
	yield(2)
}

func Joined(yield func(int) bool) {
	_ = yield(1) && yield(2)
}

func IfNoReturn(yield func(int) bool) {
	if !yield(1) {
		println()
	}
	yield(2)
}

func OtherName(push func(int) bool) {
	push(1)
	push(2)
}

func Lit() iter.Seq[int] {
	return func(yield func(int) bool) {
		yield(1)
		yield(2)
	}
}

func Branches(b bool, yield func(int) bool) {
	if b {
		yield(1)
	} else {
		yield(2)
	}
}

func Switch(k int, yield func(int) bool) {
	switch k {
	case 0:
		yield(0)
	case 1:
		yield(1)
		fallthrough
	default:
		yield(2)
	}
}

func Deferred(yield func(int) bool) {
	defer yield(1)
	yield(2)
}

func Seq2(yield func(int, string) bool) {
	yield(1, "")
	yield(2, "")
}

func NotBool(yield func(int)) {
	yield(1)
	yield(2)
}

func LoopBreak(yield func(int) bool) {
	for {
		yield(1)
		break
	}
}
