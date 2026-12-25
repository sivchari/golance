package modfeat

import (
	"bytes"
	"path/filepath"
	"regexp"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// Link is a clickable range of a go.mod. Target is a URL, or with File set a
// file path.
type Link struct {
	Range  Range
	Target string
	File   bool
}

const pkgSite = "https://pkg.go.dev/mod/"

var commentURL = regexp.MustCompile(`https?://[^\s"'<>]+[^\s"'<>.,;:)\]]`)

// Links returns the links of f, the parse of text in directory dir: each
// required module to its documentation unless private reports it must not be
// sent there, each replacement directory to its go.mod, and the URLs in
// comments.
func Links(dir string, f *modfile.File, text []byte, private func(path string) bool) []Link {
	var links []Link
	for _, req := range f.Require {
		r, ok := tokenRange(text, req.Syntax, req.Mod.Path)
		if !ok {
			continue
		}
		mod := req.Mod
		// A module replaced by a directory still links to the required one.
		if rep := replacement(f, req.Mod.Path, req.Mod.Version); rep != nil && !modfile.IsDirectoryPath(rep.New.Path) {
			mod = rep.New
		}
		if private != nil && private(mod.Path) {
			continue
		}
		links = append(links, Link{Range: r, Target: pkgSite + mod.String()})
	}
	for _, rep := range f.Replace {
		if !modfile.IsDirectoryPath(rep.New.Path) {
			continue
		}
		r, ok := lastTokenRange(text, rep.Syntax, rep.New.Path)
		if !ok {
			continue
		}
		target := filepath.FromSlash(rep.New.Path)
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		links = append(links, Link{Range: r, Target: filepath.Join(target, "go.mod"), File: true})
	}
	return append(links, commentLinks(text)...)
}

// commentLinks returns the URLs written in comments.
func commentLinks(text []byte) []Link {
	var links []Link
	offset := 0
	for line := range bytes.Lines(text) {
		if at := bytes.Index(line, []byte("//")); at >= 0 {
			for _, m := range commentURL.FindAllIndex(line[at+2:], -1) {
				start := offset + at + 2 + m[0]
				end := offset + at + 2 + m[1]
				links = append(links, Link{Range: Range{Start: start, End: end}, Target: string(text[start:end])})
			}
		}
		offset += len(line)
	}
	return links
}

// Replaced returns the module f builds with for mod, a directory having no
// version.
func Replaced(f *modfile.File, mod module.Version) module.Version {
	if rep := replacement(f, mod.Path, mod.Version); rep != nil {
		return rep.New
	}
	return mod
}

// replacement returns the replace directive in effect for a module version.
func replacement(f *modfile.File, path, version string) *modfile.Replace {
	var anyVersion *modfile.Replace
	for _, rep := range f.Replace {
		switch {
		case rep.Old.Path != path:
		case rep.Old.Version == version:
			return rep
		case rep.Old.Version == "":
			anyVersion = rep
		}
	}
	return anyVersion
}

// tokenRange returns where token is written first in line.
func tokenRange(text []byte, line *modfile.Line, token string) (Range, bool) {
	start, end := line.Start.Byte, min(line.End.Byte, len(text))
	at := bytes.Index(text[start:end], []byte(token))
	if at < 0 {
		return Range{}, false
	}
	return Range{Start: start + at, End: start + at + len(token)}, true
}

// lastTokenRange returns where token is written last in line.
func lastTokenRange(text []byte, line *modfile.Line, token string) (Range, bool) {
	start, end := line.Start.Byte, min(line.End.Byte, len(text))
	at := bytes.LastIndex(text[start:end], []byte(token))
	if at < 0 {
		return Range{}, false
	}
	return Range{Start: start + at, End: start + at + len(token)}, true
}
