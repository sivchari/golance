package server

import (
	"bytes"
	"sync"
	"weak"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

// answerKind is a kind of answer kept for an open document.
type answerKind uint8

const (
	answerSemanticTokens answerKind = iota
	answerInlayHints
	answerDocumentSymbols
	answerFoldingRanges
	answerURLLinks
	answerCodeLenses
	answerKinds
)

// maxAnswerBytes bounds what the kept answers of all documents hold together.
const maxAnswerBytes = 16 << 20

// answerSource is what an answer was computed from: the check or the text,
// and the parts of the request that shape the answer.
type answerSource struct {
	check      weak.Pointer[check.CheckedPackage]
	text       []byte
	start, end int
	// hints is the enabled inlay hint kinds, which a configuration change
	// replaces as a whole.
	hints *map[langfeat.HintKind]bool
	// lenses is the enabled code lens sources, replaced as a whole like hints.
	lenses *map[codeLensSource]bool
}

func (a *answerSource) same(b *answerSource) bool {
	return a.check == b.check && a.start == b.start && a.end == b.end && a.hints == b.hints && a.lenses == b.lenses && bytes.Equal(a.text, b.text)
}

// keptAnswer is one answer. It is shared by every request it serves and must
// not be changed.
type keptAnswer struct {
	from   answerSource
	result any
	size   int
}

// keptDocument is the answers kept for one document.
type keptDocument struct {
	answers [answerKinds]keptAnswer
	used    uint64
}

func (d *keptDocument) size() int {
	n := 0
	for i := range d.answers {
		n += d.answers[i].size
	}
	return n
}

// answerCache keeps the last answer of each kind for each open document. An
// editor asks again for every visible document whenever it regains focus or
// is told to refresh, mostly over content that has not changed.
type answerCache struct {
	mu    sync.Mutex
	docs  map[string]*keptDocument
	bytes int
	clock uint64
}

// load returns the answer of kind kept for path, if it was computed from from.
func (c *answerCache) load(path string, kind answerKind, from *answerSource) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.docs[path]
	if d == nil || d.answers[kind].result == nil || !d.answers[kind].from.same(from) {
		return nil, false
	}
	c.clock++
	d.used = c.clock
	return d.answers[kind].result, true
}

// store keeps a for path in place of the previous answer of its kind, if open
// reports that the document still is. The documents used longest ago are
// forgotten while the answers exceed maxAnswerBytes.
func (c *answerCache) store(path string, kind answerKind, a *keptAnswer, open func(string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Asked under the lock: drop, which follows the closing, waits for it.
	if !open(path) {
		return
	}
	d := c.docs[path]
	if d == nil {
		d = &keptDocument{}
		if c.docs == nil {
			c.docs = make(map[string]*keptDocument)
		}
		c.docs[path] = d
	}
	c.clock++
	d.used = c.clock
	kept := &d.answers[kind]
	c.bytes -= kept.size
	*kept = *a
	// The text is held too, after an edit has replaced it everywhere else.
	kept.size += len(kept.from.text)
	c.bytes += kept.size
	for c.bytes > maxAnswerBytes {
		oldest := ""
		for other, o := range c.docs {
			if oldest == "" || o.used < c.docs[oldest].used {
				oldest = other
			}
		}
		c.dropLocked(oldest)
	}
}

// drop forgets the answers kept for path.
func (c *answerCache) drop(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked(path)
}

func (c *answerCache) dropLocked(path string) {
	d := c.docs[path]
	if d == nil {
		return
	}
	c.bytes -= d.size()
	delete(c.docs, path)
}
