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
	lo, hi := 0, len(table)
	for lo < hi {
		start := strings.LastIndexByte(table[:(lo+hi)/2], '\n') + 1
		end := start + strings.IndexByte(table[start:], '\n')
		line := table[start:end]
		cut := strings.LastIndexByte(line, ' ') + 1
		switch {
		case line[:cut] < key:
			lo = end + 1
		case line[:cut] > key:
			hi = start
		default:
			minor, err := strconv.Atoi(line[cut:])
			if err != nil {
				return 0
			}
			return minor
		}
	}
	return 0
}
