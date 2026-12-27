package graph

import "testing"

// Results saved for a target of other sizes than amd64's were computed with
// amd64's, so its fingerprint must no longer match theirs.
func TestSizesMarker(t *testing.T) {
	for goarch, marked := range map[string]bool{
		"386": true, "arm": true, "mips": true, "mipsle": true,
		"amd64": false, "arm64": false, "wasm": false, "riscv64": false, "unknown": false,
	} {
		if got := sizesMarker(goarch) != ""; got != marked {
			t.Errorf("sizesMarker(%q) marked = %v, want %v", goarch, got, marked)
		}
	}
}
