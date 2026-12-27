package rpc

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReadFrame(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{
			name:  "basic",
			input: "Content-Length: 13\r\n\r\n{\"jsonrpc\":1}",
			want:  `{"jsonrpc":1}`,
		},
		{
			name:  "case insensitive header name",
			input: "content-length: 2\r\n\r\n{}",
			want:  "{}",
		},
		{
			name:  "extra header before",
			input: "Content-Type: application/vscode-jsonrpc\r\nContent-Length: 2\r\n\r\n{}",
			want:  "{}",
		},
		{
			name:  "extra header after",
			input: "Content-Length: 2\r\nContent-Type: application/vscode-jsonrpc\r\n\r\n{}",
			want:  "{}",
		},
		{
			name:  "spaces around the length",
			input: "Content-Length:    2   \r\n\r\n{}",
			want:  "{}",
		},
		{
			name:  "lf only line endings",
			input: "Content-Length: 2\n\n{}",
			want:  "{}",
		},
		{
			name:    "missing content-length",
			input:   "Content-Type: foo\r\n\r\n{}",
			wantErr: true,
		},
		{
			name:    "invalid content-length",
			input:   "Content-Length: abc\r\n\r\n{}",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readFrame(bufio.NewReader(strings.NewReader(tt.input)))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("readFrame() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("readFrame() error = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("readFrame() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestReadFrameOneByteReads reads consecutive frames, one of them larger than
// any buffer on the way, from a reader that returns one byte per Read: the
// harshest way a client's writes can be split.
func TestReadFrameOneByteReads(t *testing.T) {
	bodies := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		strings.Repeat("x", 200<<10),
		`{"jsonrpc":"2.0","id":2,"method":"textDocument/hover","params":{}}`,
	}
	var in strings.Builder
	for _, body := range bodies {
		fmt.Fprintf(&in, "Content-Length: %d\r\n\r\n%s", len(body), body)
	}
	r := bufio.NewReader(iotest.OneByteReader(strings.NewReader(in.String())))
	for i, want := range bodies {
		got, err := readFrame(r)
		if err != nil {
			t.Fatalf("frame %d: readFrame() error = %v", i, err)
		}
		if string(got) != want {
			t.Fatalf("frame %d: readFrame() returned %d bytes, want the %d sent", i, len(got), len(want))
		}
	}
}

// TestReadFrameLongHeaderLine covers a header line longer than the
// bufio.Reader's buffer.
func TestReadFrameLongHeaderLine(t *testing.T) {
	input := fmt.Sprintf("X-Long-Header: %s\r\nContent-Length: 2\r\n\r\n{}", strings.Repeat("v", 5000))
	got, err := readFrame(bufio.NewReaderSize(strings.NewReader(input), 16))
	if err != nil {
		t.Fatalf("readFrame() error = %v", err)
	}
	if string(got) != "{}" {
		t.Fatalf("readFrame() = %q, want %q", got, "{}")
	}
}

// TestReadFrameEOFClassification asserts that only a stream ending between
// frames satisfies errors.Is(err, io.EOF): Serve returns cleanly on that, so a
// truncated frame classified as one would be dropped with nothing logged.
func TestReadFrameEOFClassification(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		wantCleanEOF bool
	}{
		{name: "nothing read yet", input: "", wantCleanEOF: true},
		{name: "partial first header line, no newline", input: "Content-Le"},
		{name: "one full header line, stream ends before terminator", input: "Content-Length: 5\r\n"},
		{name: "headers complete, stream ends before any body byte", input: "Content-Length: 5\r\n\r\n"},
		{name: "headers complete, stream ends mid body", input: "Content-Length: 5\r\n\r\nab"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readFrame(bufio.NewReader(strings.NewReader(tt.input)))
			if err == nil {
				t.Fatalf("readFrame() error = nil, want an error")
			}
			if got := errors.Is(err, io.EOF); got != tt.wantCleanEOF {
				t.Fatalf("errors.Is(err, io.EOF) = %v, want %v (err = %v)", got, tt.wantCleanEOF, err)
			}
		})
	}
}

func TestConnWrite(t *testing.T) {
	var buf bytes.Buffer
	c := newConn(&buf)
	if err := c.write([]byte(`{"a":1}`)); err != nil {
		t.Fatalf("write() error = %v", err)
	}
	want := "Content-Length: 7\r\n\r\n{\"a\":1}"
	if buf.String() != want {
		t.Fatalf("written frame = %q, want %q", buf.String(), want)
	}
}
