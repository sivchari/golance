package modfeat

import (
	"bytes"
	"strings"

	"golang.org/x/mod/modfile"
)

// RequireAt returns the requirement whose module path or version is at offset.
func RequireAt(f *modfile.File, text []byte, offset int) (*modfile.Require, bool) {
	for _, req := range f.Require {
		start, end := req.Syntax.Start.Byte, min(req.Syntax.End.Byte, len(text))
		at := bytes.Index(text[start:end], []byte(req.Mod.Path))
		if at >= 0 && (Range{Start: start + at, End: end}).contains(offset) {
			return req, true
		}
	}
	return nil, false
}

// SplitWhy splits the output of `go mod why -m` into one explanation per
// module asked about, in that order.
func SplitWhy(output string, modules []string) map[string]string {
	blocks := strings.Split(strings.TrimSpace(output), "\n\n")
	if len(blocks) != len(modules) {
		return nil
	}
	why := make(map[string]string, len(blocks))
	for i, block := range blocks {
		why[modules[i]] = block
	}
	return why
}

// HoverText returns gopls's markdown hover of req, explained by why, its block
// of `go mod why -m`. The imported package links to its documentation unless
// private reports that the module must not be sent there.
func HoverText(f *modfile.File, req *modfile.Require, why string, private func(path string) bool) string {
	header := "#### " + req.Mod.Path + "\n\n"
	lines := strings.Split(strings.TrimSpace(why), "\n")
	switch {
	case len(lines) < 2:
		return ""
	case len(lines) == 2:
		return header + lines[1]
	}
	imported := lines[len(lines)-1]
	reference := imported
	if private == nil || !private(req.Mod.Path) {
		mod := req.Mod
		if rep := replacement(f, req.Mod.Path, req.Mod.Version); rep != nil && !modfile.IsDirectoryPath(rep.New.Path) {
			mod = rep.New
		}
		reference = "[" + imported + "](https://pkg.go.dev/" + strings.Replace(imported, req.Mod.Path, mod.String(), 1) + ")"
	}
	text := header + "This module is necessary because " + reference + " is imported in"
	if len(lines) == 3 {
		return text + " `" + lines[1] + "`."
	}
	var b strings.Builder
	b.WriteString(text + ":\n```text")
	for i, pkg := range lines[1 : len(lines)-1] {
		b.WriteString("\n" + strings.Repeat("-", i+1) + " " + pkg)
	}
	b.WriteString("\n```")
	return b.String()
}
