package modfeat

import (
	"bytes"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

// UseDir returns the directory a go.work in dir names with use.
func UseDir(dir string, use *modfile.Use) string {
	path := filepath.FromSlash(use.Path)
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

// WorkDiagnostics reports the directories f uses that hasModule rejects.
func WorkDiagnostics(dir string, f *modfile.WorkFile, hasModule func(dir string) bool) []Diagnostic {
	var diags []Diagnostic
	for _, use := range f.Use {
		if hasModule(UseDir(dir, use)) {
			continue
		}
		diags = append(diags, Diagnostic{
			Range:    lineRange(use.Syntax),
			Severity: SeverityError,
			Source:   SourceWork,
			Message:  "directory " + use.Path + " does not contain a module",
		})
	}
	return diags
}

// UseAt returns the use directive whose directory path is at offset, and
// where the path is written.
func UseAt(f *modfile.WorkFile, text []byte, offset int) (*modfile.Use, Range, bool) {
	for _, use := range f.Use {
		start, end := use.Syntax.Start.Byte, min(use.Syntax.End.Byte, len(text))
		at := bytes.Index(text[start:end], []byte(use.Path))
		if at < 0 {
			continue
		}
		path := Range{Start: start + at, End: start + at + len(use.Path)}
		if path.contains(offset) {
			return use, path, true
		}
	}
	return nil, Range{}, false
}

const (
	// completionDepth is how many directories below the one typed are searched.
	completionDepth = 5
	// completionWalkLimit bounds the entries one completion visits.
	completionWalkLimit = 10000
)

// UseCompletions returns the text to append to typed, the part of a use path
// before the cursor in a go.work in dir, for each module directory below it.
func UseCompletions(dir, typed string) []string {
	abs := filepath.FromSlash(typed)
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(dir, abs)
	}
	// Unless typed names a directory, its last element is a prefix of the
	// names to search for in the parent.
	walkDir, base, prefix, depth := abs, "", typed, completionDepth
	if filepath.Clean(typed) != "." && !strings.HasSuffix(typed, "/") {
		walkDir, base = filepath.Split(abs)
		prefix, depth = typed[:strings.LastIndex(typed, "/")+1], depth+1
	}
	walkDir = filepath.Clean(walkDir)

	var out []string
	for _, rel := range modulesBelow(walkDir, base, depth) {
		module := joinSlash(prefix, rel)
		if !strings.HasPrefix(module, typed) || strings.HasSuffix(module, "/") {
			continue
		}
		suffix := module[len(typed):]
		if typed == "" && !strings.HasPrefix(suffix, "./") {
			suffix = "./" + suffix
		}
		if suffix != "" && suffix != "./" {
			out = append(out, suffix)
		}
	}
	slices.Sort(out)
	return out
}

// modulesBelow returns the module directories under dir, as slash-separated
// paths relative to it, that start with base and are at most depth deep.
func modulesBelow(dir, base string, depth int) []string {
	var out []string
	seen := 0
	// An unreadable directory only means nothing to offer from it.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip what cannot be read
		}
		seen++
		if seen > completionWalkLimit {
			return filepath.SkipAll
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return nil //nolint:nilerr // the walk yields only paths under dir
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			if !strings.HasPrefix(rel, base) || strings.Count(rel, "/") >= depth {
				return filepath.SkipDir
			}
		case d.Name() == goModName:
			out = append(out, strings.TrimSuffix(strings.TrimSuffix(rel, goModName), "/"))
		}
		return nil
	})
	return out
}

func joinSlash(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return strings.TrimSuffix(a, "/") + "/" + b
}
