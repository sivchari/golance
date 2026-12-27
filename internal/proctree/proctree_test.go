//go:build linux || darwin

package proctree

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startFamily starts a shell with a child of its own, and returns the shell's
// command and the child's pid.
func startFamily(t *testing.T) (shell *exec.Cmd, child int) {
	t.Helper()
	shell = exec.Command("sh", "-c", "sleep 300 & echo $!; wait")
	stdout, err := shell.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := shell.Start(); err != nil {
		t.Fatalf("start shell: %v", err)
	}
	t.Cleanup(func() {
		_ = shell.Process.Kill()
		_ = shell.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read the child's pid: %v", err)
	}
	child, err = strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("parse the child's pid: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	return shell, child
}

// waitGone fails t unless the process pid ends.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			t.Fatalf("process %d is still there", pid)
		case <-tick.C:
		}
	}
}

func TestKillTree_KillsGrandchildren(t *testing.T) {
	shell, child := startFamily(t)
	if err := KillTree(shell.Process.Pid); err != nil {
		t.Fatalf("KillTree: %v", err)
	}
	_ = shell.Wait()
	waitGone(t, child)
}

// TestFreeze_KeepsGrandchildrenAfterParentDies covers the order Freeze is
// used in: the parent is killed between Freeze and Kill.
func TestFreeze_KeepsGrandchildrenAfterParentDies(t *testing.T) {
	shell, child := startFamily(t)
	// Rooted at the shell: the whole test process's tree holds other tests'.
	tree := Freeze(shell.Process.Pid)
	if err := shell.Process.Kill(); err != nil {
		t.Fatalf("kill shell: %v", err)
	}
	_ = shell.Wait()
	tree.Kill()
	waitGone(t, child)
}

func TestKillTree_EndedProcess(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	if err := KillTree(cmd.Process.Pid); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("KillTree = %v, want os.ErrProcessDone", err)
	}
}

func TestKillTree_RefusesInit(t *testing.T) {
	if err := KillTree(1); err == nil {
		t.Error("KillTree(1) = nil, want an error")
	}
}
