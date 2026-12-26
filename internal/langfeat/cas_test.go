package langfeat_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/sivchari/golance/internal/store"
)

// testCAS keeps the export data of dependencies between tests, as a server's
// does between runs: only the immutable standard library and module cache are
// persisted in it, so tests with their own modules can share it. Without it
// every test type-checks those dependencies from source again.
var testCAS *store.CAS

func TestMain(m *testing.M) {
	os.Exit(runWithCAS(m))
}

func runWithCAS(m *testing.M) int {
	dir, err := os.MkdirTemp("", "golance-langfeat-cas")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	if testCAS, err = store.OpenCAS(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}
