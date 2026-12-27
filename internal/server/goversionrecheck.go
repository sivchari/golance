package server

// recheckGoVersionChanges checks again the packages whose module declares
// another Go version than they were checked with, such as after an edit of the
// go line of go.mod, which changes no file of theirs.
func (s *Server) recheckGoVersionChanges() {
	ws := s.workspace()
	if ws == nil {
		return
	}
	var open, closed []string
	for _, dir := range ws.engine.OutdatedGoVersions() {
		if len(s.overlay.OpenFilesInDir(dir)) > 0 {
			open = append(open, dir)
		} else {
			closed = append(closed, dir)
		}
	}
	ws.engine.Forget(closed)
	s.analyzers.dependenciesChanged(open)
	ws.engine.InvalidateDependency(open)
}
