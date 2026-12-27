// Command golance is a memory-bounded LSP server for Go. Run without
// arguments to serve LSP over stdio; see -h for flags.
package main

import (
	"fmt"
	"os"

	"github.com/sivchari/golance/internal/proctree"
)

func main() {
	// Here rather than in run, which tests call in their own process.
	if err := proctree.Contain(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "golance: %v\n", err)
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
