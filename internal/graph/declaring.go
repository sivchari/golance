package graph

import "path/filepath"

// DeclaringPath returns the import path of the package in filename's directory
// among from and what it imports, directly or not, "" if none is there.
func (s *Snapshot) DeclaringPath(from, filename string) string {
	dir := filepath.Dir(filename)
	seen := map[string]bool{from: true}
	for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
		pkg, ok := s.Packages[queue[0]]
		if !ok {
			continue
		}
		if pkg.Dir == dir {
			return pkg.ImportPath
		}
		for _, imp := range pkg.Imports {
			if !seen[imp] {
				seen[imp] = true
				queue = append(queue, imp)
			}
		}
	}
	return ""
}
