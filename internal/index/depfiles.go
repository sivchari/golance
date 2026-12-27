package index

import "path/filepath"

// newDepReader returns the reader one Build or ReindexPackages run has for the files
// of what it checks against.
//
// A file in a mutable directory is read once, so that what localDeps hashes
// into a unit key and what the export data is made from are the same bytes.
// A file in GOROOT or the module cache never changes, so it is not kept.
func newDepReader() FileReader {
	// Bound here: a check a canceled run no longer waits for may still read
	// after the run has returned.
	immutable, disk := immutableDir, diskRead
	read := func(path string) ([]byte, error) { return disk(filepath.Clean(path)) }
	once := newSources(read)
	return func(path string) ([]byte, error) {
		if immutable(filepath.Dir(path)) {
			return read(path)
		}
		return once.read(path)
	}
}
