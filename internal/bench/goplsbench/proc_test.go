package main

import (
	"slices"
	"strings"
	"testing"
)

func TestProcessTree_DescendantsAndGroup(t *testing.T) {
	rows := parseProcTable([]byte(`
  10     1    10  1000
  11    10    10   200
  12    11    12    30
  13     1    10     4
  14     1    14 99999
  bad line
  15    x     15     1
`))
	if len(rows) != 5 {
		t.Fatalf("parsed %d rows: %v", len(rows), rows)
	}
	// 12 left the group but descends from 10; 13 lost its parent but stayed in the group.
	kb, children := processTree(rows, 10)
	if kb != 1234 || children != 3 {
		t.Errorf("processTree() = %d KB, %d children; want 1234, 3", kb, children)
	}
}

func TestServerEnv_Isolated(t *testing.T) {
	base := []string{
		"HOME=/home/me", "XDG_CACHE_HOME=/home/me/.cache", "GOPLSCACHE=/x", "GOPLS_DEBUG=1",
		"GOLANCE_LOG=/home/me/log", "GOFLAGS=-tags=e2e", "PATH=/bin", "GOCACHE=/y",
	}
	got := serverEnv(base, "/work/home/s", &goEnv{GOPATH: "/gp", GOMODCACHE: "/gm", GOCACHE: "/gc", GOENV: "/ge"})
	for _, want := range []string{
		"HOME=/work/home/s", "XDG_CACHE_HOME=/work/home/s/.cache", "GOPLSCACHE=/work/home/s/gopls",
		"GOCACHE=/gc", "GOMODCACHE=/gm", "GOPATH=/gp", "GOENV=/ge", "GOFLAGS=-tags=e2e", "PATH=/bin",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("environment lacks %s: %v", want, got)
		}
	}
	for _, kv := range got {
		if strings.Contains(kv, "/home/me") || strings.HasPrefix(kv, "GOPLS_") || kv == "GOCACHE=/y" {
			t.Errorf("environment keeps %s", kv)
		}
	}
}
