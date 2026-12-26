// Package proctree ends the processes a process has started, however deep:
// killing a go command alone leaves what it started running.
//
// Linux and macOS are searched for descendants. On Windows nothing is searched
// and Contain ties them to the process's own end instead. Elsewhere KillTree
// kills the one process and the other functions do nothing.
package proctree

import "os"

// KillDescendants kills every process this one has started, and theirs.
func KillDescendants() { Freeze(os.Getpid()).Kill() }
