package gap

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"strings"
)

type wrapper struct{ strings.Builder }

type own struct{}

func (own) WriteString(s string) (int, error) { return len(s), nil }

const prefix = "a"

func Write(a, b, c string, f *os.File, w io.Writer, sw io.StringWriter, o own, wr *wrapper) {
	var sb strings.Builder
	sb.WriteString(a + b)
	sb.WriteString(a + b + c)
	sb.WriteString("x" + "y")
	sb.WriteString(a + ": ")
	sb.WriteString(prefix + "b")
	sb.WriteString((a + b))
	n, err := sb.WriteString(a + b)
	_, _ = n, err
	_, _ = sb.WriteString(a + b)
	var bb bytes.Buffer
	bb.WriteString(a + b)
	bw := bufio.NewWriter(f)
	bw.WriteString(a + b)
	f.WriteString(a + b)
	io.WriteString(w, a+b)
	sw.WriteString(a + b)
	o.WriteString(a + b)
	wr.WriteString(a + b)
	if true {
		sb.WriteString(f.Name() + next())
	}
	for i := 0; i < 1; sb.WriteString(a + b) {
		i++
	}
	defer sb.WriteString(a + b)
	switch {
	case true:
		sb.WriteString(a + b)
	}
	sb.WriteString(a + sb.String())
}

func next() string { return "" }
