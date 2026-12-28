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

// A file is satisfied by turning cgo on or off like any other part of the
// configuration, and a platform other than the workspace's has no cgo unless
// only cgo admits the file.
func TestPackage_SatisfyingContext_Cgo(t *testing.T) {
	cases := []struct {
		name, constraint, cgo string
		goos                  string
		want                  bool
	}{
		{"excluded by cgo", "!cgo", "1", "darwin", false},
		{"excluded by cgo, on another platform", "!cgo && linux", "1", "linux", false},
		{"needs cgo where it is off", "cgo", "0", "darwin", true},
		{"another platform", "linux", "1", "linux", false},
		{"another platform with cgo", "linux && cgo", "1", "linux", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &Package{build: newBuildConfig(nil, []string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=" + tc.cgo}, time.Now())}

			ctx, ok := p.SatisfyingContext("/p/a.go", func(string) ([]byte, error) {
				return []byte("//go:build " + tc.constraint + "\n\npackage p\n"), nil
			})
			if !ok {
				t.Fatalf("SatisfyingContext(%q) found no configuration", tc.constraint)
			}
			// cgo is a setting of its own, not a tag to add.
			if ctx.GOOS != tc.goos || ctx.CgoEnabled != tc.want || len(ctx.BuildTags) != 0 {
				t.Errorf("SatisfyingContext(%q) = %s, cgo %v, tags %v; want %s, cgo %v, no tags", tc.constraint, ctx.GOOS, ctx.CgoEnabled, ctx.BuildTags, tc.goos, tc.want)
			}
		})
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
