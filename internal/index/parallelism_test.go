package index

import (
	"runtime"
	"testing"
)

// An indexer held to few processors must not hold the memory of checking more
// packages than it can run.
func TestOptionsWithDefaults_ParallelismWithinGOMAXPROCS(t *testing.T) {
	half := max(1, runtime.NumCPU()/2)
	tests := []struct {
		name  string
		procs int
		set   int
		want  int
	}{
		{name: "all processors", procs: runtime.NumCPU(), want: half},
		{name: "one processor", procs: 1, want: 1},
		{name: "set explicitly", procs: 1, set: 5, want: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tt.procs))
			opts := Options{Parallelism: tt.set}
			if got := opts.withDefaults().Parallelism; got != tt.want {
				t.Errorf("Parallelism = %d, want %d", got, tt.want)
			}
		})
	}
}
