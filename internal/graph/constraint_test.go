package graph

import (
	"go/build"
	"runtime"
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

// A file of a platform without the workspace's architecture is checked under
// one that platform has.
func TestPackage_SatisfyingContext_PortedArchitecture(t *testing.T) {
	p := &Package{build: newBuildConfig(nil, []string{"GOOS=darwin", "GOARCH=arm64"}, time.Now())}

	ctx, ok := p.SatisfyingContext("/p/a.go", func(string) ([]byte, error) {
		return []byte("//go:build solaris\n\npackage p\n"), nil
	})
	if !ok || ctx.GOOS != "solaris" || ctx.GOARCH != "amd64" {
		t.Fatalf("SatisfyingContext = %+v, %v, want solaris/amd64", ctx, ok)
	}
}

// Cgo is off in a cross build unless it is asked for, as the go command has
// it.
func TestNewBuildConfig_CgoOfACrossBuild(t *testing.T) {
	goos, goarch := "plan9", "wasm"
	if runtime.GOOS == goos {
		goos = "js"
	}
	cases := []struct {
		name string
		env  []string
		want bool
	}{
		{"another GOOS", []string{"GOOS=" + goos}, false},
		{"another GOARCH", []string{"GOARCH=" + goarch}, false},
		{"asked for", []string{"GOOS=" + goos, "CGO_ENABLED=1"}, true},
		{"this platform named", []string{"GOOS=" + runtime.GOOS, "GOARCH=" + runtime.GOARCH}, build.Default.CgoEnabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := newBuildConfig(nil, tc.env, time.Now()).ctx.CgoEnabled; got != tc.want {
				t.Errorf("CgoEnabled under %v = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}
