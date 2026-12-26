package typecheck

import "go/types"

// Add records pkg, a complete package checked from source against c's packages,
// so that a later decode against c resolves references to it. It reports false,
// and records nothing, if c already has pkg's path: what refers to that one
// would not have the same types as what refers to pkg.
func (c *Cache) Add(pkg *types.Package) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.pkgs[pkg.Path()]; ok {
		return false
	}
	c.pkgs[pkg.Path()] = pkg
	return true
}
