package server

import (
	"os"
	"os/exec"
	"testing"
)

// TestOpenProcessWatch_RealProcess verifies a watch against real processes:
// the current one is alive, and one watched before it was killed is not.
func TestOpenProcessWatch_RealProcess(t *testing.T) {
	alive, release := openProcessWatch(os.Getpid())
	defer release()
	if !alive() {
		t.Fatal("the current process is not alive")
	}

	cmd := exec.Command("ping", "-n", "300", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start ping: %v", err)
	}
	childAlive, releaseChild := openProcessWatch(cmd.Process.Pid)
	defer releaseChild()
	if !childAlive() {
		t.Fatal("a running child is not alive")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill ping: %v", err)
	}
	_ = cmd.Wait()
	if childAlive() {
		t.Error("a killed child is alive")
	}
}
