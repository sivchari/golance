package rpc

import (
	"bufio"
	"io"
	"strconv"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// BenchmarkRespondResult sends a response the size of the references of a
// very common symbol.
func BenchmarkRespondResult(b *testing.B) {
	locs := make(protocol.LocationSlice, 28000)
	for i := range locs {
		locs[i] = protocol.Location{
			URI:   uri.File("/home/user/work/module/internal/pkg" + strconv.Itoa(i%500) + "/file.go"),
			Range: protocol.Range{Start: protocol.Position{Line: uint32(i % 3000), Character: 8}, End: protocol.Position{Line: uint32(i % 3000), Character: 19}},
		}
	}
	s := NewServer()
	s.conn = &conn{w: bufio.NewWriter(io.Discard)}
	b.ReportAllocs()
	for b.Loop() {
		s.respondResult([]byte("1"), locs)
	}
}
