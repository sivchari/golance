package store

import (
	"reflect"
	"testing"
)

// A record ends, after its file list, with whichever of SourceKey and DeclHash
// it holds, and one of neither is as long as before either existed.
func TestUnitPointer_OptionalKeys(t *testing.T) {
	base := UnitPointer{BlobKey: 1, ContentHash: 2, ExportHash: 3, ToolchainFingerprint: "go", Files: []FileStat{{Path: "/a.go", Size: 10, ModTimeNanos: 1234}}}
	plain := len(encodeUnitPointer(&base))
	tests := []struct {
		name      string
		sourceKey uint64
		declHash  uint64
		longer    int
	}{
		{"neither", 0, 0, 0},
		{"source key", 4, 0, 8},
		{"declaration hash", 0, 5, 16},
		{"both", 4, 5, 16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := base
			p.SourceKey, p.DeclHash = tt.sourceKey, tt.declHash
			b := encodeUnitPointer(&p)
			if got := len(b) - plain; got != tt.longer {
				t.Errorf("record is %d bytes longer, want %d", got, tt.longer)
			}
			got, err := decodeUnitPointer(b)
			if err != nil {
				t.Fatalf("decodeUnitPointer: %v", err)
			}
			if !reflect.DeepEqual(got, p) {
				t.Errorf("decoded %+v, want %+v", got, p)
			}
		})
	}
}
