package depexport

// DropLocal forgets the export data kept in memory for the packages never
// persisted, for a caller that is not about to ask for them again: the next one
// that does has them checked anew.
func (c *Cache) DropLocal() {
	c.localMu.Lock()
	defer c.localMu.Unlock()
	clear(c.local)
	c.localBytes = 0
}
