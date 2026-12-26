package proctree

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Contain makes every process started from now on, and theirs, end when this
// one does, however it ends.
//
// This process joins a job object that kills its processes once its last
// handle closes, which the handle held here does only when the process ends. A
// process asking to leave the job may, so that asking does not fail its start.
func Contain() error { return contain() }

var contain = sync.OnceValue(func() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("proctree: create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK,
		},
	}
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
	}
	if err != nil {
		// Closing a job this process has not joined ends nothing.
		_ = windows.CloseHandle(job)
		return fmt.Errorf("proctree: join a job object: %w", err)
	}
	return nil
})
