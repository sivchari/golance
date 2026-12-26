package index

import (
	"math"
	"os"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/store"
)

// modTimeCutoff is how old a modification time has to be when it is recorded
// for an equal one later to prove the content unchanged: a file written again
// within the file system's timestamp granularity keeps it. The go command
// draws the same line for test inputs and its module index.
const modTimeCutoff = 2 * time.Second

// unprovenSize is recorded for a file modified too recently. It is the size of
// no file, so the content is read again.
const unprovenSize = math.MaxInt64

// proven returns stats, taken at the time at, with those that prove nothing
// marked so.
func proven(stats []store.FileStat, at time.Time) []store.FileStat {
	for i := range stats {
		if at.UnixNano()-stats[i].ModTimeNanos < int64(modTimeCutoff) {
			stats[i].Size = unprovenSize
		}
	}
	return stats
}

// sources reads each file of one unit at most once, so that what is hashed is
// what is checked, and keeps the stat each had before it was read, so that a
// file written since differs from what is recorded.
type sources struct {
	reader FileReader

	mu    sync.Mutex
	files map[string]*sourceFile
}

type sourceFile struct {
	stat    []store.FileStat // one entry, taken before the content was read
	statErr error

	read    bool
	content []byte
	err     error
}

func newSources(reader FileReader) *sources {
	return &sources{reader: reader, files: make(map[string]*sourceFile)}
}

// fileLocked returns path's entry, taking its stat if there is none yet.
func (s *sources) fileLocked(path string) *sourceFile {
	f, ok := s.files[path]
	if !ok {
		f = &sourceFile{}
		f.stat, f.statErr = statFiles([]string{path}, "", false)
		if f.statErr == nil {
			proven(f.stat, time.Now())
		}
		s.files[path] = f
	}
	return f
}

// read is the FileReader over s.
func (s *sources) read(path string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fileLocked(path)
	if !f.read {
		f.content, f.err = s.reader(path)
		f.read = true
	}
	return f.content, f.err
}

// stats returns what to record for paths, as statFiles does but with the stats
// taken before their content was read.
func (s *sources) stats(paths []string, root string, relative bool) ([]store.FileStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.FileStat, len(paths))
	for i, path := range paths {
		f := s.fileLocked(path)
		if f.statErr != nil {
			return nil, f.statErr
		}
		out[i] = f.stat[0]
		if relative {
			out[i].Path = relPath(root, path)
		}
	}
	return out, nil
}

// diskRead reads what is on disk; tests change files under it, and so must not
// run in parallel.
var diskRead = os.ReadFile
