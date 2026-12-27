//go:build !windows

package proctree

// Contain does nothing here: Linux and macOS search for descendants when they
// are to end (see KillDescendants).
func Contain() error { return nil }
