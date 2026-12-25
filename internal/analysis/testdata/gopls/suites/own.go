package m

import (
	"io/ioutil"
	"maps"
	"strings"
)

type point struct{ x int }

var points = []*point{&point{1}}

var index = map[point]point{point{1}: point{2}}

var table = [1]point{point{3}}

const limit = 1

type spare struct{}

func generic[T any](T) {}

func unused() {}

func half(x, y int) int { return x }

func Own(s []int, m map[int]int) {
	for i, _ := range s {
		println(i)
	}
	_ = s[1:len(s)]
	generic[int](1)
	for k := range maps.Keys(m) {
		println(k)
	}
	_, _ = ioutil.ReadFile("x")
	_ = strings.Title("x")
	half(1, 2)
}
