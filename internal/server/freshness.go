package server

import (
	"context"
	"strings"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/filestat"
)

// changeTypes are the watched-file events that stand for what a check of the
// file cache found.
var changeTypes = map[filestat.Kind]protocol.FileChangeType{
	filestat.Created: protocol.FileChangeTypeCreated,
	filestat.Changed: protocol.FileChangeTypeChanged,
	filestat.Removed: protocol.FileChangeTypeDeleted,
}

// watchedName reports whether a file called name is one registerWatchedFiles
// asks about and requests look at.
func watchedName(name string) bool {
	return strings.HasSuffix(name, ".go") || isModuleFile(name)
}

// newFileCache returns the cache of file states that requests are answered
// from once the client watches its workspace folders.
func (s *Server) newFileCache(opts ...filestat.Option) *filestat.Cache {
	return filestat.New(watchedName, append([]filestat.Option{
		filestat.WithSpawn(func(check func()) bool {
			return s.spawn(func(context.Context) { check() })
		}),
		filestat.OnChange(s.unreportedChanges),
	}, opts...)...)
}

// unreportedChanges handles changes the client had not reported as the
// watched-file events it should have sent.
func (s *Server) unreportedChanges(changes []filestat.Change) {
	events := make([]protocol.FileEvent, len(changes))
	for i, c := range changes {
		events[i] = protocol.FileEvent{URI: uri.File(c.Path), Type: changeTypes[c.Kind]}
	}
	s.routeWatchedFiles(events)
}
