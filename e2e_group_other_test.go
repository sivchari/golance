//go:build !unix

package golance_test

import (
	"os/exec"
	"testing"
)

// ownProcessGroup does nothing where process groups are not available.
func ownProcessGroup(*exec.Cmd) {}

// killGroup kills golance and reaps it. Without process groups, what golance
// started is left for its own end to take with it (see internal/proctree).
func killGroup(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}
