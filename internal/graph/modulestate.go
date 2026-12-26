package graph

import "os"

// moduleState is what the module files held when a load began.
type moduleState struct {
	root    string
	existed map[string]bool // by path relative to root
	digest  string
}

func readModuleState(root string) *moduleState {
	existed := make(map[string]bool)
	for _, f := range moduleFiles(root) {
		if _, err := os.Stat(f); err == nil {
			existed[relPath(root, f)] = true
		}
	}
	return &moduleState{root: root, existed: existed, digest: moduleContentDigest(root)}
}
