package stdversion

import (
	"strings"
	"testing"
)

func TestSince_Symbols(t *testing.T) {
	for _, tt := range []struct {
		pkg, name string
		want      int
	}{
		{"strings", "Builder", 10},
		{"strings", "Builder.Grow", 10},
		{"strings", "Cut", 18},
		{"slices", "Index", 21},
		{"context", "Context", 7},
		{"context", "Context.Done", 7},
		{"context", "WithoutCancel", 21},
		{"net/http", "Cookie.Quoted", 23},
		{"net/http", "Server.BaseContext", 13},
		{"strings", "Join", 0},
		{"strings", "Missing", 0},
		{"example.com/x", "Cut", 0},
	} {
		if got := Since(tt.pkg, tt.name); got != tt.want {
			t.Errorf("Since(%q, %q) = %d, want %d", tt.pkg, tt.name, got, tt.want)
		}
	}
}

// Since finds every line by binary search, the first and the last included.
func TestSince_EveryLine(t *testing.T) {
	previous := ""
	for line := range strings.Lines(table) {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("line %q: want three fields", line)
		}
		key := fields[0] + " " + fields[1] + " "
		if key <= previous {
			t.Fatalf("line %q is not after %q", line, previous)
		}
		previous = key
		if got := Since(fields[0], fields[1]); got == 0 {
			t.Fatalf("Since(%q, %q) = 0, want %s", fields[0], fields[1], fields[2])
		}
	}
}
