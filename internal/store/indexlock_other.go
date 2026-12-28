//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package store

import "os"

// Without process-wide coordination indexes can be written but never swept.
const indexLocks = false

func tryIndexLock(*os.File, bool) error { return errSweepInterrupted }
func unlockIndex(*os.File) error        { return nil }
