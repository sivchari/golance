//go:build unix

package golance_test

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// ownProcessGroup makes cmd start as the leader of a new process group.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills cmd's process group, reaps cmd, and waits for the rest of
// the group to end: a process still exiting could write into the directories
// the test is about to remove, failing it with "directory not empty".
func killGroup(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.Process == nil {
		return
	}
	group := -cmd.Process.Pid
	_ = syscall.Kill(group, syscall.SIGKILL)
	_ = cmd.Wait()
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !errors.Is(syscall.Kill(group, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			t.Errorf("golance's process group %d outlived SIGKILL", -group)
			return
		case <-tick.C:
		}
	}
}
