//go:build linux || darwin

package proctree

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// maxScans bounds the search for processes started while it runs.
const maxScans = 10

// Tree is a set of processes held stopped until Kill.
type Tree struct{ pids []int }

// Freeze stops every descendant of root, but not root itself.
//
// A stopped process starts nothing and keeps its children, so the caller may
// end their parents before killing the tree without losing track of them.
func Freeze(root int) *Tree {
	t := &Tree{}
	if root <= 0 {
		return t
	}
	stopped := map[int]bool{}
	for range maxScans {
		parent, err := parents()
		if err != nil {
			break
		}
		found := false
		for pid := range parent {
			if stopped[pid] || !descends(parent, pid, root) {
				continue
			}
			stopped[pid], found = true, true
			// An error means it has ended since the scan.
			if syscall.Kill(pid, syscall.SIGSTOP) == nil {
				t.pids = append(t.pids, pid)
			}
		}
		if !found {
			break
		}
	}
	return t
}

// Kill kills the processes of t.
func (t *Tree) Kill() {
	for _, pid := range t.pids {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// KillTree kills pid and every descendant of it. It returns os.ErrProcessDone
// if pid has already ended.
func KillTree(pid int) error {
	if pid <= 1 {
		return fmt.Errorf("proctree: refusing to kill the tree of process %d", pid)
	}
	// Stopped first, so that it starts nothing during the search.
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return fmt.Errorf("proctree: stop process %d: %w", pid, err)
	}
	Freeze(pid).Kill()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		return fmt.Errorf("proctree: kill process %d: %w", pid, err)
	}
	return nil
}

// descends reports whether root is an ancestor of pid, given each process's
// parent.
func descends(parent map[int]int, pid, root int) bool {
	// The bound ends the walk at a process that is its own parent.
	for range len(parent) {
		p, ok := parent[pid]
		if !ok {
			return false
		}
		if p == root {
			return true
		}
		pid = p
	}
	return false
}
