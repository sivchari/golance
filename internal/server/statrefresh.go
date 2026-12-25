package server

import "github.com/sivchari/golance/internal/index"

// writeStatRefresh records what a comparison found out of date in the stats of
// unchanged files. s.idxMu must be held, which keeps the database open.
func (s *Server) writeStatRefresh(refresh *index.StatRefresh) {
	if _, err := refresh.Write(); err != nil && !reindexDBClosedUnderfoot(err) {
		s.logger.Printf("golance: record file stats: %v", err)
	}
}
