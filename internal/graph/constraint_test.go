package graph

import (
	"slices"
	"testing"
	"time"
)

// BuildContext reports the platform and tags the load was made with.
func TestSnapshot_BuildContext(t *testing.T) {
	snap := newSnapshot(nil, t.TempDir())
	snap.setBuildConfig(newBuildConfig([]string{"-tags=one,two"}, []string{"GOOS=js", "GOARCH=wasm", "CGO_ENABLED=0"}, time.Now()))

	got := snap.BuildContext()
	if got.GOOS != "js" || got.GOARCH != "wasm" || got.CgoEnabled || !slices.Equal(got.BuildTags, []string{"one", "two"}) {
		t.Errorf("BuildContext = GOOS %q, GOARCH %q, cgo %v, tags %v", got.GOOS, got.GOARCH, got.CgoEnabled, got.BuildTags)
	}
	got.BuildTags[0] = "changed"
	if again := snap.BuildContext(); again.BuildTags[0] != "one" {
		t.Errorf("a caller's change reached the snapshot: tags %v", again.BuildTags)
	}
}
