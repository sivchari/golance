package index

import (
	"strings"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// toolchainMark precedes, in a recorded fingerprint, the identity of a Go
// toolchain.
const toolchainMark = " go-toolchain/"

// toolchainTag marks, in a recorded fingerprint, the Go toolchain whose
// standard library snap was loaded with, or is "" if snap does not tell.
func toolchainTag(snap *graph.Snapshot) string {
	if id := snap.Toolchain().ID(); id != "" {
		return toolchainMark + id
	}
	return ""
}

// withToolchain is the fingerprint recorded for fp and snap. fp alone tells
// apart golance's own builds, not the toolchains of the workspaces indexed.
func withToolchain(fp string, snap *graph.Snapshot) string {
	return fp + toolchainTag(snap)
}

// OtherToolchain reports whether db records having been built with a Go
// toolchain other than snap's: what it holds refers to another standard
// library, and is not to be served.
func OtherToolchain(db *store.DB, snap *graph.Snapshot) bool {
	tag := toolchainTag(snap)
	if tag == "" {
		return false
	}
	// A database recording no toolchain was never finished, or was built by
	// a golance that recorded none; revalidation deals with both.
	fp, err := db.BuildFingerprint()
	if err != nil {
		return false
	}
	at := strings.LastIndex(fp, toolchainMark)
	return at >= 0 && fp[at:] != tag
}
