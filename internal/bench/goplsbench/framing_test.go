package main

import (
	"bufio"
	"errors"
	"strings"
	"testing"
)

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
