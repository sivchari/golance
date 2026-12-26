package gap

import (
	"bufio"
	"bytes"
	"hash/maphash"
	"net/http/httptest"
	"strings"
)

type W2 struct{ b strings.Builder }

type str string

func get() *strings.Builder { return new(strings.Builder) }

func next() string { return "" }

func Write(a, b string, x, y str, s *W2, m map[string]*bytes.Buffer, rw *bufio.ReadWriter, h *maphash.Hash, r *httptest.ResponseRecorder, ps *strings.Builder, bs []string) {
	get().WriteString(a + b)
	s.b.WriteString(a + b)
	m[a].WriteString(a + b)
	rw.WriteString(a + b)
	h.WriteString(a + b)
	r.WriteString(a + b)
	ps.WriteString(a + b)
	ps.WriteString(string(x + y))
	ps.WriteString("a" + "b" + a)
	ps.WriteString(a + "c" + "d")
	ps.WriteString(a + "c" + "d" + b)
	ps.WriteString(a + (b + a))
	ps.WriteString(a[1:] + bs[0])
	ps.WriteString(a +
		b)
	ps.WriteString(a + next())
	ps.WriteString(next() + a)
	{
		ps.WriteString(a + b) // trailing
	}
	go ps.WriteString(a + b)
	if ps.WriteString(a + b); true {
	}
}
