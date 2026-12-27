package m

import (
	"fmt"
	"sort"
	"strings"
)

type Options struct {
	Nested struct{ A int } `json:"nested,omitempty"`
}

func Modern(a, b int, xs []int, s string) (interface{}, []byte) {
	x := a
	if a < b {
		x = b
	}
	for i := 0; i < 10; i++ {
		println(i, x)
	}
	found := false
	for _, v := range xs {
		if v == a {
			found = true
			break
		}
	}
	println(found)
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	out := ""
	for _, part := range strings.Split(s, ",") {
		out += part
	}
	if strings.HasPrefix(s, "a") {
		s = strings.TrimPrefix(s, "a")
	}
	i := strings.Index(s, "=")
	if i >= 0 {
		println(s[:i], s[i+1:])
	}
	return out, []byte(fmt.Sprintf("%d", a))
}
