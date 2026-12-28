package server

import (
	"runtime"
	"testing"
)

// The indexer's parallelism, and so much of its memory, follows a GOMAXPROCS
// the environment sets, and is otherwise bounded.
func TestIndexerProcs_EnvironmentAndBounds(t *testing.T) {
	primary := &Server{connection: &connection{}}
	primary.set = newSessionSet(primary)
	other := &Server{connection: primary.connection}
	cpus := runtime.NumCPU()

	tests := []struct {
		name   string
		env    string
		server *Server
		want   int
	}{
		{name: "primary", server: primary, want: max(1, min(cpus-1, maxIndexerProcs))},
		{name: "another module", server: other, want: max(1, min(cpus/2, maxIndexerProcs/2))},
		{name: "primary, set below the bound", env: "3", server: primary, want: 3},
		{name: "primary, set above the bound", env: "64", server: primary, want: 64},
		{name: "another module takes half of what is set", env: "6", server: other, want: 3},
		{name: "another module, one processor set", env: "1", server: other, want: 1},
		{name: "unusable value", env: "many", server: primary, want: max(1, min(cpus-1, maxIndexerProcs))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOMAXPROCS", tt.env)
			if got := tt.server.indexerProcs(); got != tt.want {
				t.Errorf("indexerProcs() = %d, want %d", got, tt.want)
			}
		})
	}
}
