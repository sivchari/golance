package server

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
)

var goReleaseRE = regexp.MustCompile(`^go(\d+)\.(\d+)`)

// goLanguage returns the language version of a toolchain version such as
// "go1.27.4" or "go1.28-devel_abc".
func goLanguage(toolchain string) (major, minor int, ok bool) {
	m := goReleaseRE.FindStringSubmatch(toolchain)
	if m == nil {
		return 0, 0, false
	}
	major, errMajor := strconv.Atoi(m[1])
	minor, errMinor := strconv.Atoi(m[2])
	return major, minor, errMajor == nil && errMinor == nil
}

// newerGoWarning returns what to tell the user when the workspace's toolchain
// has a newer language version than the one golance was built with, and ""
// otherwise. golance type-checks the standard library and dependencies from
// source with the go/types it was built with, so it cannot read newer Go.
func newerGoWarning(builtWith, project string) string {
	builtMajor, builtMinor, builtOK := goLanguage(builtWith)
	major, minor, ok := goLanguage(project)
	if !builtOK || !ok || major < builtMajor || (major == builtMajor && minor <= builtMinor) {
		return ""
	}
	return fmt.Sprintf("golance was built with go%d.%d but this workspace uses go%d.%d. "+
		"Code that needs the newer Go, including parts of its standard library, is reported with errors that are not real. "+
		"Rebuild golance with go%d.%d or later: go install github.com/sivchari/golance/cmd/golance@latest",
		builtMajor, builtMinor, major, minor, major, minor)
}

// goVersionNotice tells the user, at most once, that the workspace needs a
// newer golance.
type goVersionNotice struct {
	mu        sync.Mutex
	builtWith string
	shown     bool
}

func newGoVersionNotice() *goVersionNotice {
	return &goVersionNotice{builtWith: runtime.Version()}
}

// reset starts over as a binary built with builtWith.
func (n *goVersionNotice) reset(builtWith string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.builtWith, n.shown = builtWith, false
}

// stdlibVersion returns the version of the Go whose standard library snap was
// loaded from, "" if snap has none of it or that Go does not say.
func stdlibVersion(snap *graph.Snapshot) string {
	pkg, ok := snap.Package("runtime")
	if !ok {
		return ""
	}
	goroot := filepath.Dir(filepath.Dir(pkg.Dir))
	// A release names itself in VERSION, a development tree in VERSION.cache.
	for _, name := range []string{"VERSION", "VERSION.cache"} {
		content, err := os.ReadFile(filepath.Clean(filepath.Join(goroot, name)))
		if err != nil {
			continue
		}
		line, _, _ := strings.Cut(string(content), "\n")
		return strings.TrimPrefix(strings.TrimSpace(line), "devel ")
	}
	return ""
}

// warnNewerGo compares the Go the workspace uses with the one golance was
// built with: that of the standard library snap was loaded from, which the go
// command chose following go.mod, go.work and GOTOOLCHAIN, and the module's
// own go line.
func (s *Server) warnNewerGo(root string, snap *graph.Snapshot) {
	n := s.newerGo
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.shown {
		return
	}
	msg := newerGoWarning(n.builtWith, stdlibVersion(snap))
	if msg == "" {
		msg = newerGoWarning(n.builtWith, s.moduleVersions.GoVersion(root))
	}
	if msg == "" {
		return
	}
	n.shown = true
	s.logger.Printf("golance: %s", msg)
	s.showMessage(protocol.MessageTypeWarning, msg)
}
