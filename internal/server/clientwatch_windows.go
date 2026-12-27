package server

import (
	"errors"
	"math"

	"golang.org/x/sys/windows"
)

// openProcessWatch starts a watch of the process pid. alive reports whether it
// still runs, and release lets it go.
//
// The process is opened once and watched through that handle, which stays the
// same process's however its pid is used later: only a pid reused before this
// call is taken for the client. Dead is reported for a process that has ended
// and for a pid no process has. One that cannot be opened, as when access is
// denied, counts as alive and is tried again at the next call.
func openProcessWatch(pid int) (alive func() bool, release func()) {
	var handle windows.Handle
	gone := false
	alive = func() bool {
		// Such a pid names no client: nothing is concluded from it.
		if pid <= 0 || pid > math.MaxInt32 {
			return true
		}
		if handle == 0 && !gone {
			h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
			switch {
			case err == nil:
				handle = h
			// Windows' answer for a pid no process has.
			case errors.Is(err, windows.ERROR_INVALID_PARAMETER):
				gone = true
			}
		}
		if handle == 0 {
			return !gone
		}
		event, err := windows.WaitForSingleObject(handle, 0)
		// A process handle is signaled once its process has ended.
		return err != nil || event != windows.WAIT_OBJECT_0
	}
	// Opened now, while the client that named the pid is still running.
	alive()
	return alive, func() {
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
	}
}
