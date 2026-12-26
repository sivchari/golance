package server

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
)

// isolateHome points HOME, and with it os.UserCacheDir, under which New opens
// its caches, at an empty directory, and returns a function removing it.
//
// It is done once for the process, as parallel tests cannot set variables. The
// go command's own directories default to below HOME and are kept where they
// are.
func isolateHome() (remove func(), err error) {
	out, err := exec.Command("go", "env", "-json", "GOCACHE", "GOMODCACHE", "GOPATH", "GOENV").Output()
	if err != nil {
		return nil, fmt.Errorf("go env: %w", err)
	}
	env := make(map[string]string)
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, fmt.Errorf("decode go env: %w", err)
	}
	home, err := os.MkdirTemp("", "golance-test-home-")
	if err != nil {
		return nil, fmt.Errorf("create the home directory: %w", err)
	}
	env["HOME"] = home
	// os.UserCacheDir prefers it to HOME on Linux.
	env["XDG_CACHE_HOME"] = ""
	for name, value := range env {
		if err := os.Setenv(name, value); err != nil {
			return nil, fmt.Errorf("set %s: %w", name, err)
		}
	}
	return func() { _ = os.RemoveAll(home) }, nil
}
