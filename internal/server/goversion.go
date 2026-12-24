package server

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"go.lsp.dev/protocol"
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
	checked   bool
}

func newGoVersionNotice() *goVersionNotice {
	return &goVersionNotice{builtWith: runtime.Version()}
}

// reset starts over as a binary built with builtWith.
func (n *goVersionNotice) reset(builtWith string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.builtWith, n.shown, n.checked = builtWith, false, false
}

// goVersionChecked reports whether a workspace's toolchain has been looked at.
func (s *Server) goVersionChecked() bool {
	s.newerGo.mu.Lock()
	defer s.newerGo.mu.Unlock()
	return s.newerGo.checked
}

// warnNewerGo compares the toolchain the go command selects in root, which
// follows go.mod, go.work and GOTOOLCHAIN, with the one golance was built
// with.
func (s *Server) warnNewerGo(ctx context.Context, root string) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOVERSION")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		s.logger.Printf("server: go env GOVERSION: %v", err)
		return
	}

	n := s.newerGo
	n.mu.Lock()
	defer n.mu.Unlock()
	n.checked = true
	msg := newerGoWarning(n.builtWith, strings.TrimSpace(string(out)))
	if msg == "" || n.shown {
		return
	}
	n.shown = true
	s.logger.Printf("golance: %s", msg)
	s.showMessage(protocol.MessageTypeWarning, msg)
}
