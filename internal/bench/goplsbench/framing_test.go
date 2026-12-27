package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadMessage_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	for _, body := range []string{`{"id":1}`, ``, `{"s":"日本"}`} {
		if err := writeMessage(&buf, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	r := bufio.NewReader(&buf)
	for _, want := range []string{`{"id":1}`, ``, `{"s":"日本"}`} {
		got, err := readMessage(r)
		if err != nil || string(got) != want {
			t.Fatalf("readMessage() = %q, %v; want %q", got, err, want)
		}
	}
	if _, err := readMessage(r); !errors.Is(err, io.EOF) {
		t.Fatalf("readMessage() at end = %v, want io.EOF", err)
	}
}

func TestReadMessage_Header(t *testing.T) {
	tests := []struct {
		name, in, want string
		wantErr        bool
	}{
		{name: "extra header", in: "Content-Type: x\r\ncontent-length: 2\r\n\r\nhi", want: "hi"},
		{name: "no length", in: "Content-Type: x\r\n\r\nhi", wantErr: true},
		{name: "negative length", in: "Content-Length: -1\r\n\r\n", wantErr: true},
		{name: "huge length", in: "Content-Length: 99999999999\r\n\r\n", wantErr: true},
		{name: "not a header", in: "garbage\r\n\r\n", wantErr: true},
		{name: "short body", in: "Content-Length: 5\r\n\r\nhi", wantErr: true},
		{name: "cut in header", in: "Content-Length: 5\r\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readMessage(bufio.NewReader(strings.NewReader(tt.in)))
			if tt.wantErr {
				if !errors.Is(err, errFrame) {
					t.Fatalf("readMessage() error = %v, want errFrame", err)
				}
				return
			}
			if err != nil || string(got) != tt.want {
				t.Fatalf("readMessage() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
