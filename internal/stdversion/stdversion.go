// Package stdversion reports the Go release a standard library symbol was
// added in.
//
// The table is compiled in because a toolchain downloaded by the go command
// carries no API files to read it from.
package stdversion

import (
	"strconv"
	"strings"
)

//go:generate go run gen.go -api $GOROOT/api

// Since returns the minor version of the Go 1 release that added name to the
// standard library package pkg, or 0 if it has been there since go1.0 or is
// not known. name is a package-level name, or "Type.Member" for a method or a
// field.
func Since(pkg, name string) int {
	key := pkg + " " + name + " "
	line, _, _ := strings.Cut(table[seek(key):], "\n")
	added, ok := strings.CutPrefix(line, key)
	if !ok {
		return 0
	}
	minor, err := strconv.Atoi(added)
	if err != nil {
		return 0
	}
	return minor
}

// Newer returns the names of the standard library package pkg added after
// the Go 1 release minor, in the form Since takes them.
func Newer(pkg string, minor int) []string {
	prefix := pkg + " "
	var names []string
	for line := range strings.Lines(table[seek(prefix):]) {
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			break
		}
		name, added, _ := strings.Cut(strings.TrimSuffix(rest, "\n"), " ")
		if n, err := strconv.Atoi(added); err == nil && n > minor {
			names = append(names, name)
		}
	}
	return names
}

// seek returns where the first line of the table not sorting before key
// starts.
func seek(key string) int {
	lo, hi := 0, len(table)
	for lo < hi {
		start := strings.LastIndexByte(table[:(lo+hi)/2], '\n') + 1
		end := start + strings.IndexByte(table[start:], '\n')
		if table[start:end] < key {
			lo = end + 1
		} else {
			hi = start
		}
	}
	return lo
}
