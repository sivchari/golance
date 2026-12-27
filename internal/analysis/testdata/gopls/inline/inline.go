package m

var limit = 1

//go:fix inline
func Deferred() { defer println(); println() }

//go:fix inline
func Twice(x int) int { return x + x }

//go:fix inline
func Limit() int { return limit }

//go:fix inline
func Plain() int { return 1 }

func next() int { return limit }

func Use() {
	Deferred()
	_ = Twice(next())
	_ = Plain()
}

func Shadow() {
	limit := 2
	_ = limit
	_ = Limit()
}
