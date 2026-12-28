package langfeat

import (
	"fmt"
	"go/format"
	"sync"

	"golang.org/x/tools/imports"
)

// Format runs gofmt's algorithm over src.
func Format(src []byte) ([]byte, error) {
	out, err := format.Source(src)
	if err != nil {
		return nil, fmt.Errorf("langfeat: format: %w", err)
	}
	return out, nil
}

// OrganizeImports formats src (as Format does) and additionally adds
// missing and removes unused imports, the same algorithm goimports uses.
// filename's directory influences which imports it can resolve, so it must
// be accurate even though src (not the file on disk) is what gets
// processed. local is gopls's setting of that name.
func OrganizeImports(filename string, src []byte, local string) ([]byte, error) {
	// goimports runs the go command for its environment before it looks at
	// the file, so it is asked only to format when no import has to be found.
	var opts *imports.Options
	if pruned, ok := withoutUnusedImports(filename, src); ok {
		src = pruned
		opts = &imports.Options{Comments: true, TabIndent: true, TabWidth: 8, FormatOnly: true}
	}
	out, err := goimports(filename, src, local, opts)
	if err != nil {
		return nil, fmt.Errorf("langfeat: organize imports for %s: %w", filename, err)
	}
	return out, nil
}

// localPrefix guards imports.LocalPrefix, a variable goimports reads as it
// runs. Runs that agree on it share the lock.
var localPrefix sync.RWMutex

// goimports runs imports.Process with local as the comma separated prefixes
// of the imports grouped after all others.
func goimports(filename string, src []byte, local string, opts *imports.Options) ([]byte, error) {
	localPrefix.RLock()
	if imports.LocalPrefix == local {
		defer localPrefix.RUnlock()
		return imports.Process(filename, src, opts)
	}
	localPrefix.RUnlock()
	localPrefix.Lock()
	defer localPrefix.Unlock()
	imports.LocalPrefix = local
	return imports.Process(filename, src, opts)
}
