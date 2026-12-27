package xref

// WithUnitCacheBytes bounds the unit cache at n bytes, for a fixture far too
// small to reach the default.
func WithUnitCacheBytes(n int64) Option {
	return func(r *Resolver) {
		r.units = newUnitCache(n)
	}
}

// WithExportCacheBytes bounds the decoded export data at n bytes.
func WithExportCacheBytes(n int64) Option {
	return func(r *Resolver) {
		r.exportCacheBytes = n
	}
}

// WithConfirmMemoCapacity bounds each confirmation memo at n entries.
func WithConfirmMemoCapacity(n int) Option {
	return func(r *Resolver) {
		r.implementingTypesMemo = newConfirmMemo[candidateKey, candidateOccurrences](n)
		r.embeddingInterfacesMemo = newConfirmMemo[candidateKey, candidateOccurrences](n)
		r.implementedInterfacesMemo = newConfirmMemo[candidateKey, candidateOccurrences](n)
		r.interfacesSatisfiedByMethodMemo = newConfirmMemo[methodMemoKey, []resolvedSymbol](n)
	}
}

// exportCacheResetCount returns how often the export cache has been
// discarded for crossing its bound, after which Decodes starts over at zero.
func (r *Resolver) exportCacheResetCount() int64 {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	return r.exportCacheResets
}

// confirmRunCount returns how many candidate confirmations have run rather
// than been served from a memo.
func (r *Resolver) confirmRunCount() int64 {
	return r.confirmRuns.Load()
}

// stats returns the hits and misses of every get so far.
func (c *unitCache) stats() (hits, misses int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

func (m *confirmMemo[K, V]) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.index)
}
