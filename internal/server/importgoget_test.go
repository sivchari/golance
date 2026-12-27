package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestImports_GoGetIsOfferedForAMissingModule keeps the quick fix, which
// recognises the diagnostic of a failed import by its text, working with the
// text golance publishes.
func TestImports_GoGetIsOfferedForAMissingModule(t *testing.T) {
	const source = "package main\n\nimport _ \"example.com/absent\"\n\nfunc main() {}\n"
	c, root := startModules(t, map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.26\n",
		"main.go": source,
	}, []string{"."}, []string{"."})
	main := filepath.Join(root, "main.go")
	c.open(main)

	var message string
	awaitLoaded(t, "the diagnostic of the import", func() bool {
		messages, _ := c.published(main)
		i := slices.IndexFunc(messages, func(m string) bool { return strings.HasPrefix(m, "could not import ") })
		if i < 0 {
			return false
		}
		message = messages[i]
		return true
	})

	titles := c.actionTitles(wholeFile(main, source, fmt.Sprintf(
		`[{"range":{"start":{"line":2,"character":9},"end":{"line":2,"character":29}},"message":%s}]`, jsonString(t, message))))
	if want := "go get package example.com/absent"; !slices.Contains(titles, want) {
		t.Errorf("code actions for %q = %q, want %q among them", message, titles, want)
	}
}
