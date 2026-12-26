//go:build !windows

package server

import (
	"errors"
	"os"
	"syscall"
)

// openProcessWatch starts a watch of the process pid. alive reports whether it
// still runs, and release lets it go.
//
// Only the pid is kept, so a process given the same pid after the client's end
// is taken for the client.
func openProcessWatch(pid int) (alive func() bool, release func()) {
	return func() bool { return processAlive(pid) }, func() {}
}

// processAlive reports whether the OS process pid still exists.
//
// Dead is reported ONLY for os.ErrProcessDone or syscall.ESRCH; every other
// outcome (permission denied signaling a process owned by another user, an
// unsupported platform) is treated as alive. golance would rather run
// forever as an orphan on a platform or permission edge case it cannot
// positively confirm than shut itself down while its client is actually
// still running.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	err = proc.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH)
}
