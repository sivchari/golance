//go:build !windows

package server

import (
	"os"
	"os/exec"
	"testing"
)

// TestProcessAlive_RealProcess verifies processAlive against real OS
// processes rather than only exercising the fake: the current process's own
// pid must report alive, and a child process that has already been killed
// and reaped must report dead.
func TestProcessAlive_RealProcess(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("processAlive(os.Getpid()) = false, want true")
	}

	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill sleep: %v", err)
	}
	_ = cmd.Wait()

	if processAlive(pid) {
		t.Fatalf("processAlive(%d) = true after kill+Wait, want false", pid)
	}
}
