//go:build unix

package server

import (
	"bufio"
	"errors"
	"io"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestStartRelayed_ReadsOutputAfterExit covers a relay still reading when the
// process has ended, which must not lose the rest of the output.
func TestStartRelayed_ReadsOutputAfterExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", "echo first; read ignored; echo last")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	var lines []string
	wait, err := startRelayed(cmd, func(r io.Reader) {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lines = append(lines, sc.Text())
			if sc.Text() != "first" {
				continue
			}
			if _, err := io.WriteString(stdin, "\n"); err != nil {
				t.Errorf("write to the process: %v", err)
			}
			awaitReaped(t, cmd.Process.Pid)
		}
		if err := sc.Err(); err != nil {
			t.Errorf("read the output: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("startRelayed: %v", err)
	}
	if err := wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if want := []string{"first", "last"}; !slices.Equal(lines, want) {
		t.Errorf("relayed %q, want %q", lines, want)
	}
}

// awaitReaped fails t unless the process pid ends and is waited for.
func awaitReaped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			t.Errorf("process %d was not waited for", pid)
			return
		case <-tick.C:
		}
	}
}
