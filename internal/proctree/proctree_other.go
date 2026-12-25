//go:build !linux && !darwin

package proctree

import (
	"fmt"
	"os"
)

// Tree is a set of processes held stopped until Kill.
type Tree struct{}

// Freeze finds no descendants on this platform.
func Freeze(int) *Tree { return &Tree{} }

// Kill kills the processes of t.
func (*Tree) Kill() {}

// KillTree kills pid alone on this platform.
func KillTree(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("proctree: find process %d: %w", pid, err)
	}
	if err := p.Kill(); err != nil {
		return fmt.Errorf("proctree: kill process %d: %w", pid, err)
	}
	return nil
}
