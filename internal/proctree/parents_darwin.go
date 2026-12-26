package proctree

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// parents returns the parent of every process.
func parents() (map[int]int, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("proctree: list processes: %w", err)
	}
	parent := make(map[int]int, len(procs))
	for i := range procs {
		parent[int(procs[i].Proc.P_pid)] = int(procs[i].Eproc.Ppid)
	}
	return parent, nil
}
