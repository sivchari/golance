package server

// This file lets go of what answered for the open files while there was no
// index, once there is one or none is coming.

import (
	"go/token"

	"github.com/sivchari/golance/internal/typecheck"
)

// localDropper is an export source that keeps in memory export data it can do
// without.
type localDropper interface{ DropLocal() }

// handOver drops the closure and, if anything was decoded from it, the decoded
// packages, so that what is checked from here on is checked against what the
// build persisted. The pair is replaced whole, since one cache must hold one
// identity of each package. It reports whether anything had been decoded.
func (d *depCacheHolder) handOver() bool {
	d.cold.drop()
	d.mu.Lock()
	decoded := d.fromClosure
	if decoded {
		d.fromClosure = false
		d.fset, d.cache = token.NewFileSet(), typecheck.NewCache()
	}
	d.mu.Unlock()
	if !decoded {
		return false
	}
	if local, ok := d.exports.(localDropper); ok {
		local.DropLocal()
	}
	d.notifyReplaced()
	return true
}
