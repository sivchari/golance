package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// maxMessageBytes bounds the body of one message, so that a corrupt header
// cannot make the driver allocate without limit.
const maxMessageBytes = 256 << 20

var errFrame = errors.New("goplsbench: malformed frame")

// writeMessage writes body to w with the LSP base protocol header.
func writeMessage(w io.Writer, body []byte) error {
	msg := make([]byte, 0, len(body)+32)
	msg = fmt.Appendf(msg, "Content-Length: %d\r\n\r\n", len(body))
	msg = append(msg, body...)
	_, err := w.Write(msg)
	return err
}

// readMessage reads the body of the next message from r.
//
// It returns io.EOF only when the stream ends between two messages.
func readMessage(r *bufio.Reader) ([]byte, error) {
	length := -1
	for first := true; ; first = false {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && first && line == "" {
				return nil, io.EOF
			}
			return nil, fmt.Errorf("%w: truncated header: %w", errFrame, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("%w: header line %q", errFrame, line)
		}
		if !strings.EqualFold(name, "Content-Length") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 || n > maxMessageBytes {
			return nil, fmt.Errorf("%w: Content-Length %q", errFrame, value)
		}
		length = n
	}
	if length < 0 {
		return nil, fmt.Errorf("%w: no Content-Length", errFrame)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, fmt.Errorf("%w: truncated body: %w", errFrame, err)
	}
	return body, nil
}
