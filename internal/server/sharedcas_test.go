package server

import (
	"os"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// sharedDepCAS is the dependency export cache of the test process's index
// builds. It is private to the process, which therefore starts with it empty.
var sharedDepCAS struct {
	once sync.Once
	dir  string
	cas  *store.CAS
	err  error
}

// withSharedDepCAS returns opts with the test process's dependency export
// cache, as the indexer has the machine's. Without one, every build
// type-checks its dependencies, the standard library included, from source.
func withSharedDepCAS(t testing.TB, opts *index.Options) *index.Options {
	t.Helper()
	sharedDepCAS.once.Do(openSharedDepCAS)
	if sharedDepCAS.err != nil {
		t.Fatalf("open the shared dependency export cache: %v", sharedDepCAS.err)
	}
	opts.DepCAS = sharedDepCAS.cas
	return opts
}

func openSharedDepCAS() {
	sharedDepCAS.dir, sharedDepCAS.err = os.MkdirTemp("", "golance-test-depcas-")
	if sharedDepCAS.err != nil {
		return
	}
	sharedDepCAS.cas, sharedDepCAS.err = store.OpenCAS(sharedDepCAS.dir)
}

// removeSharedDepCAS deletes the shared dependency export cache, if a build
// opened one.
func removeSharedDepCAS() {
	if sharedDepCAS.dir != "" {
		_ = os.RemoveAll(sharedDepCAS.dir)
	}
}
