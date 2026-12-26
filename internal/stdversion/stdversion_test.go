package stdversion

import (
	"slices"
	"strings"
	"testing"
)

func TestNewer_AgreesWithSince(t *testing.T) {
	for _, pkg := range []string{"strings", "net/http", "testing", "unique", "example.com/x"} {
		names := Newer(pkg, 20)
		for _, name := range names {
			if got := Since(pkg, name); got <= 20 {
				t.Errorf("Newer(%q, 20) has %q, added in 1.%d", pkg, name, got)
			}
		}
		if pkg == "strings" && !slices.Contains(names, "CutLast") {
			t.Errorf("Newer(%q, 20) = %q, want CutLast among them", pkg, names)
		}
		if pkg == "example.com/x" && len(names) != 0 {
			t.Errorf("Newer(%q, 20) = %q, want none", pkg, names)
		}
	}
	// The first and the last package of the table.
	for _, pkg := range []string{"archive/tar", "weak"} {
		if len(Newer(pkg, 0)) == 0 {
			t.Errorf("Newer(%q, 0) is empty", pkg)
		}
	}
}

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
