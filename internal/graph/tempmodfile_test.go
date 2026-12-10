package graph

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// toolsModulePath is the one module the untidy fixture requires directly;
// the repo itself depends on it, so it and its own dependencies are already
// in the module cache and the fixture loads with GOPROXY=off.
const toolsModulePath = "golang.org/x/tools"

// repoModuleFiles returns the repo's own go.sum bytes plus the
// golang.org/x/tools version and go directive the fixture should mirror.
func repoModuleFiles(t *testing.T) (goSum []byte, toolsVersion, goVersion string) {
	t.Helper()
	goMod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatalf("read repo go.mod: %v", err)
	}
	goSum, err = os.ReadFile(filepath.Join("..", "..", "go.sum"))
	if err != nil {
		t.Fatalf("read repo go.sum: %v", err)
	}
	m := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(toolsModulePath) + ` (v\S+)`).FindSubmatch(goMod)
	if m == nil {
		t.Fatalf("repo go.mod has no %s requirement", toolsModulePath)
	}
	g := regexp.MustCompile(`(?m)^go (\S+)`).FindSubmatch(goMod)
	if g == nil {
		t.Fatal("repo go.mod has no go directive")
	}
	return goSum, string(m[1]), string(g[1])
}

// untidyFixture is a module whose go.mod omits the indirect requirements of
// its one direct dependency — exactly the shape that makes go list fail with
// "updates to go.mod needed" — together with the bytes it was written with.
type untidyFixture struct {
	dir          string
	goMod, goSum []byte
}

// newUntidyFixture builds the untidy module under t.TempDir and points the
// toolchain at the module cache only (GOPROXY=off, no ambient GOFLAGS or
// workspace). It skips t when the module cache lacks what even the repo's own
// tidy module needs, since the fixture's load could then fail for that reason
// alone.
func newUntidyFixture(t *testing.T) *untidyFixture {
	t.Helper()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")

	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	if _, err := Load(Options{Dir: repo}, "./internal/graph"); err != nil {
		t.Skipf("module cache cannot load the repo's own tidy module offline: %v", err)
	}

	goSum, toolsVersion, goVersion := repoModuleFiles(t)
	f := &untidyFixture{
		dir:   t.TempDir(),
		goSum: goSum,
		goMod: []byte("module example.com/untidy\n\ngo " + goVersion + "\n\nrequire " + toolsModulePath + " " + toolsVersion + "\n"),
	}
	f.write(t, "go.mod", f.goMod)
	f.write(t, "go.sum", f.goSum)
	f.write(t, "untidy.go", []byte("package untidy\n\nimport \"golang.org/x/tools/go/packages\"\n\n// Mode is declared so the import is used.\nvar Mode = packages.NeedName\n"))
	return f
}

// write writes name under the fixture's directory.
func (f *untidyFixture) write(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// assertUntouched fails t when the fixture's go.mod or go.sum differ from
// what the fixture last wrote to them.
func (f *untidyFixture) assertUntouched(t *testing.T) {
	t.Helper()
	for name, want := range map[string][]byte{"go.mod": f.goMod, "go.sum": f.goSum} {
		got, err := os.ReadFile(filepath.Join(f.dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s was modified by Load:\n%s", name, got)
		}
	}
}

// TestLoad_UntidyGoModFallsBackToTempModFile pins issue #163: an untidy
// go.mod must still load, without golance writing to the user's go.mod or
// go.sum, and without the throwaway copy leaking into the snapshot.
func TestLoad_UntidyGoModFallsBackToTempModFile(t *testing.T) {
	f := newUntidyFixture(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	snap, err := Load(Options{Dir: f.dir}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !snap.UsedTempModFile {
		t.Error("UsedTempModFile = false, want true for a snapshot produced by the temporary go.mod fallback")
	}
	if pkg, ok := snap.Package("example.com/untidy"); !ok || !pkg.Root {
		t.Errorf("Package(example.com/untidy) = %v, %v; want a Root package", pkg, ok)
	}
	if _, ok := snap.Package(toolsModulePath + "/go/packages"); !ok {
		t.Error("dependency golang.org/x/tools/go/packages missing from the snapshot")
	}
	f.assertUntouched(t)

	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("read TMPDIR: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("Load left %d entries in TMPDIR, want the temporary go.mod copy removed", len(entries))
	}
	for path, pkg := range snap.Packages {
		for _, p := range append([]string{pkg.Dir}, pkg.GoFiles...) {
			if strings.HasPrefix(p, tmp) {
				t.Errorf("package %s references the removed temp dir: %s", path, p)
			}
		}
	}
}

// TestLoad_UntidyGoModFallbackKeepsBuildFlagsFingerprint verifies the temp
// -modfile/-mod flags never reach the fingerprint, which keys the graph cache
// and facts index: a temp path there would change on every Load.
func TestLoad_UntidyGoModFallbackKeepsBuildFlagsFingerprint(t *testing.T) {
	f := newUntidyFixture(t)

	snap, err := Load(Options{Dir: f.dir, BuildFlags: []string{"-tags=foo"}}, "./...")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !snap.UsedTempModFile {
		t.Fatal("UsedTempModFile = false, want true")
	}
	if want := buildFlagsFingerprint([]string{"-tags=foo"}, os.Environ()); snap.BuildFlagsFingerprint() != want {
		t.Errorf("BuildFlagsFingerprint = %q, want %q (computed from the caller's flags only)", snap.BuildFlagsFingerprint(), want)
	}
}

// TestLoad_TidyModuleDoesNotUseTempModFile verifies the fallback is not
// taken, and the flag stays false, when the plain load succeeds.
func TestLoad_TidyModuleDoesNotUseTempModFile(t *testing.T) {
	snap := loadDepFixture(t)
	if snap.UsedTempModFile {
		t.Error("UsedTempModFile = true for a tidy module")
	}
}

// TestLoad_UntidyGoModNoFallbackWhenModFlagSet verifies a -mod flag from
// either BuildFlags or GOFLAGS is respected: the user asked for specific
// module behavior, so Load returns the original go mod tidy error.
func TestLoad_UntidyGoModNoFallbackWhenModFlagSet(t *testing.T) {
	tests := []struct {
		name       string
		buildFlags []string
		goflags    string
	}{
		{name: "BuildFlags", buildFlags: []string{"-mod=readonly"}},
		{name: "GOFLAGS", goflags: "-mod=readonly"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newUntidyFixture(t)
			if tt.goflags != "" {
				t.Setenv("GOFLAGS", tt.goflags)
			}

			snap, err := Load(Options{Dir: f.dir, BuildFlags: tt.buildFlags}, "./...")
			if err == nil {
				t.Fatalf("Load succeeded (UsedTempModFile=%v), want the original error", snap.UsedTempModFile)
			}
			if !strings.Contains(err.Error(), "go mod tidy") {
				t.Errorf("error %q lacks the go mod tidy hint", err)
			}
			f.assertUntouched(t)
		})
	}
}

// TestLoad_UntidyGoModFallbackFailureReturnsOriginalError verifies that when
// the temporary copy cannot be made (here: TMPDIR does not exist), the caller
// still gets the original go mod tidy error, with the fallback's own failure
// appended for the log.
func TestLoad_UntidyGoModFallbackFailureReturnsOriginalError(t *testing.T) {
	f := newUntidyFixture(t)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	_, err := Load(Options{Dir: f.dir}, "./...")
	if err == nil {
		t.Fatal("Load succeeded although the temporary go.mod copy could not be created")
	}
	if !strings.Contains(err.Error(), "updates to go.mod needed") {
		t.Errorf("error %q lost the original go mod tidy failure", err)
	}
	if !strings.Contains(err.Error(), "temporary go.mod fallback also failed") {
		t.Errorf("error %q does not mention the failed fallback", err)
	}
	f.assertUntouched(t)
}

func TestTempModFileAllowed(t *testing.T) {
	tests := []struct {
		name       string
		buildFlags []string
		env        goEnvInfo
		want       bool
	}{
		{name: "plain module", env: goEnvInfo{GOMOD: "/m/go.mod"}, want: true},
		{name: "unrelated build flag", buildFlags: []string{"-tags=x"}, env: goEnvInfo{GOMOD: "/m/go.mod"}, want: true},
		{name: "GOFLAGS unrelated", env: goEnvInfo{GOMOD: "/m/go.mod", GOFLAGS: "-tags=x -count=1"}, want: true},
		{name: "mod in BuildFlags", buildFlags: []string{"-mod=vendor"}, env: goEnvInfo{GOMOD: "/m/go.mod"}},
		{name: "double dash mod", buildFlags: []string{"--mod=mod"}, env: goEnvInfo{GOMOD: "/m/go.mod"}},
		{name: "separate mod value", buildFlags: []string{"-mod", "mod"}, env: goEnvInfo{GOMOD: "/m/go.mod"}},
		{name: "modfile in BuildFlags", buildFlags: []string{"-modfile=/x/go.mod"}, env: goEnvInfo{GOMOD: "/m/go.mod"}},
		{name: "mod in GOFLAGS", env: goEnvInfo{GOMOD: "/m/go.mod", GOFLAGS: "-tags=x -mod=readonly"}},
		{name: "modfile in GOFLAGS", env: goEnvInfo{GOMOD: "/m/go.mod", GOFLAGS: "-modfile=/x/go.mod"}},
		{name: "workspace mode", env: goEnvInfo{GOMOD: "/m/go.mod", GOWORK: "/m/go.work"}},
		{name: "workspace disabled", env: goEnvInfo{GOMOD: "/m/go.mod", GOWORK: "off"}, want: true},
		{name: "no go.mod", env: goEnvInfo{}},
		{name: "devnull go.mod", env: goEnvInfo{GOMOD: os.DevNull}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tempModFileAllowed(tt.buildFlags, tt.env); got != tt.want {
				t.Errorf("tempModFileAllowed(%v, %+v) = %v, want %v", tt.buildFlags, tt.env, got, tt.want)
			}
		})
	}
}
