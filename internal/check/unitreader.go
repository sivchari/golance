package check

import (
	"os"
	"path/filepath"
	"time"
)

// unitFile is one file as a unitReader found it. modTime is zero for a file
// whose content may differ from what is on disk.
type unitFile struct {
	data    []byte
	err     error
	modTime time.Time
}

// unitReader looks each file of one directory listing up once. Whether build
// constraints admit a file, its package clause and its content are all asked
// of the same look, and every request asks them of every file of its package.
type unitReader struct {
	e     *Engine
	files map[string]unitFile
}

func (e *Engine) newUnitReader() *unitReader {
	return &unitReader{e: e, files: make(map[string]unitFile)}
}

// load returns path's state, looking it up the first time.
func (r *unitReader) load(path string) unitFile {
	f, ok := r.files[path]
	if !ok {
		f = r.e.lookFile(path)
		r.files[path] = f
	}
	return f
}

// read returns path's content.
func (r *unitReader) read(path string) ([]byte, error) {
	f := r.load(path)
	return f.data, f.err
}

// excluded reports whether build constraints keep path out of its directory's
// package.
func (r *unitReader) excluded(path string) bool {
	src, ok := r.e.snap.(constraintSource)
	return ok && src.FileExcludedAt(path, r.load(path).modTime, r.read)
}

// clauseName returns the name in path's package clause.
func (r *unitReader) clauseName(path string) (string, bool) {
	data, err := r.read(path)
	if err != nil {
		return "", false
	}
	return r.e.clauseNameOf(filepath.Clean(path), data)
}

// lookFile reads path through e.reader, memoizing by its modification time
// and size a file that is not open (see openChecker).
func (e *Engine) lookFile(path string) unitFile {
	if oc, ok := e.reader.(openChecker); ok && oc.IsOpen(path) {
		data, err := e.reader.ReadFile(path)
		return unitFile{data: data, err: err}
	}
	info, err := os.Stat(path)
	if err != nil {
		data, err := e.reader.ReadFile(path)
		return unitFile{data: data, err: err}
	}
	data, err := e.readStatted(path, info)
	return unitFile{data: data, err: err, modTime: info.ModTime()}
}
