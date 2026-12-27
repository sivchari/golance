package typecheck

import (
	"go/build"
	"go/types"
	"go/version"
)

// Option adjusts the configuration CheckPackage type-checks with.
type Option func(*types.Config)

// WithGoVersion limits the language features the checked files may use to
// those of version, such as "go1.21", and records it on the package. A file's
// own build constraint still overrides it, as go/types does. An empty version
// sets no limit.
func WithGoVersion(version string) Option {
	return func(conf *types.Config) { conf.GoVersion = version }
}

// LangVersion returns the version to type-check a module declaring goVersion,
// such as "go1.21", with: goVersion itself, or "" if it is not a version.
//
// A module newer than this binary gets the binary's own version: go/types
// cannot know a newer language, and rejects the package outright if asked to
// check it as one.
func LangVersion(goVersion string) string {
	if !version.IsValid(goVersion) {
		return ""
	}
	tags := build.Default.ReleaseTags
	current := tags[len(tags)-1]
	if version.Compare(version.Lang(goVersion), current) > 0 {
		return current
	}
	return goVersion
}
