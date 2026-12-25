package typecheck

import (
	"bytes"
	"runtime/debug"
)

// RetryTornImports calls check, which type-checks with go/types, and calls it
// once more if it panicked following import lists. check must start afresh on
// each call.
//
// The first error that names a type of another package makes go/types walk the
// import lists of everything the checked package imports, directly or not. A
// package only referred to so far gets its list from the decode that completes
// it, and nothing keeps a walk in another check from reading it half written.
// The list goes from nil to filled, so what can be read is nil with the new
// length or entries not yet visible: a nil dereference and nothing worse, with
// the decode done by the second call.
func RetryTornImports(check func()) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if !bytes.Contains(debug.Stack(), []byte("go/types.(*Checker).markImports")) {
			panic(r)
		}
		check()
	}()
	check()
}
