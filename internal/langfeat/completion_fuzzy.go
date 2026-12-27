package langfeat

import (
	"bytes"
	"math"
	"strings"
)

// The scoring rules here are those of gopls's default "Fuzzy" matcher, so
// that the candidates of a position compare as they do there. The rules and
// their constants are adapted from golang.org/x/tools/gopls/internal/fuzzy:
//
// Copyright 2009 The Go Authors.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are
// met:
//
//   - Redistributions of source code must retain the above copyright
//     notice, this list of conditions and the following disclaimer.
//   - Redistributions in binary form must reproduce the above
//     copyright notice, this list of conditions and the following disclaimer
//     in the documentation and/or other materials provided with the
//     distribution.
//   - Neither the name of Google LLC nor the names of its
//     contributors may be used to endorse or promote products derived from
//     this software without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
// "AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
// LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
// A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
// OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
// SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
// LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
// DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
// THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
// (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
// OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

// Bytes of a name and of a pattern beyond these are not scored.
const (
	maxMatchName    = 127
	maxMatchPattern = 63
)

// runeRole is what a byte is within the words of a name.
type runeRole uint8

const (
	roleNone runeRole = iota
	roleSeparator
	roleTail
	roleUpperTail // the last capital of an acronym
	roleHead      // the first byte of a word
)

type runeClass uint8

const (
	classNone runeClass = iota
	classPunct
	classLower // digits and non-ASCII bytes too
	classUpper
)

func classOf(b byte) runeClass {
	switch {
	case b >= 'a' && b <= 'z', b >= '0' && b <= '9', b >= 0x80:
		return classLower
	case b >= 'A' && b <= 'Z':
		return classUpper
	case b == '.' || b == '/' || b == ':':
		return classPunct
	}
	return classNone
}

// runeRoles fills roles with the role of every byte of s.
func runeRoles(s []byte, roles []runeRole) {
	prev, prev2 := classNone, classNone
	for i, b := range s {
		class := classOf(b)
		// A capital no lower-case byte follows does not start a word.
		if class != classLower && i > 1 && roles[i-1] == roleHead && prev2 == classUpper &&
			(roles[i-2] == roleHead || roles[i-2] == roleUpperTail) {
			roles[i-1] = roleUpperTail
		}
		roles[i] = roleOf(b, prev, i+1 == len(s))
		prev2, prev = prev, class
	}
}

// roleOf returns the role of a byte following one of class prev.
func roleOf(b byte, prev runeClass, last bool) runeRole {
	switch classOf(b) {
	case classLower:
		if prev == classNone || prev == classPunct {
			return roleHead
		}
		return roleTail
	case classUpper:
		if prev == classUpper && last {
			return roleUpperTail
		}
		return roleHead
	case classPunct:
		if b == '.' || b == ':' {
			return roleSeparator
		}
	}
	return roleNone
}

func lowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return b
}

func lowerASCII(dst, src []byte) []byte {
	for i, b := range src {
		dst[i] = lowerByte(b)
	}
	return dst[:len(src)]
}

// advance returns how much of pattern is held in order once s follows a
// string that held its first n bytes, ignoring case.
func advance(pattern string, n int, s string) int {
	for i := 0; i < len(s) && n < len(pattern); i++ {
		if lowerByte(s[i]) == lowerByte(pattern[n]) {
			n++
		}
	}
	return n
}

// noMatch is a score no real alignment comes near.
const noMatch = -10000

// matchCell is the best score of aligning a prefix of the pattern with a
// prefix of the name, and whether the step before it matched.
type matchCell struct {
	score int32
	prev  uint8
}

// fuzzyMatcher scores names against one typed pattern. It is not safe for
// concurrent use.
type fuzzyMatcher struct {
	pattern   string
	lower     []byte
	roles     []runeRole
	short     []byte // what a match starting inside a word must begin with
	mixedCase bool
	scale     float32
	table     [][2]matchCell // (len(name)+1) rows of len(pattern)+1; [1] ends in a match
	nameBuf   [maxMatchName]byte
	lowerBuf  [maxMatchName]byte
	nameRoles [maxMatchName]runeRole
}

func newFuzzyMatcher(pattern string) *fuzzyMatcher {
	pattern = pattern[:min(len(pattern), maxMatchPattern)]
	m := &fuzzyMatcher{pattern: pattern}
	m.lower = lowerASCII(make([]byte, len(pattern)), []byte(pattern))
	m.mixedCase = !bytes.Equal(m.lower, []byte(pattern))
	m.short = m.lower[:min(len(m.lower), 3)]
	m.roles = make([]runeRole, len(pattern))
	runeRoles([]byte(pattern), m.roles)
	if pattern != "" {
		m.scale = 1 / float32(4*len(pattern))
	}
	return m
}

// score rates name against the pattern, from 0 for no match to 1. An empty
// pattern matches every name fully.
func (m *fuzzyMatcher) score(name string) float64 {
	if m.pattern == "" {
		return 1
	}
	n := copy(m.nameBuf[:], name)
	text := m.nameBuf[:n]
	// Most names do not even hold the pattern in order, which is cheap to
	// tell.
	if advance(m.pattern, 0, name[:n]) != len(m.pattern) {
		return 0
	}
	lower := lowerASCII(m.lowerBuf[:], text)
	roles := m.nameRoles[:n]
	runeRoles(text, roles)
	score := m.align(text, lower, roles)
	if score <= noMatch/2 || m.scattered(roles) {
		return 0
	}
	if len(m.pattern) == n {
		return 1
	}
	return float64(float32(math.Min(float64(float32(max(score, 0))*m.scale), 1)))
}

// align fills the table and returns the score of the best alignment.
func (m *fuzzyMatcher) align(name, lower []byte, roles []runeRole) int32 {
	cols := len(m.pattern) + 1
	size := (len(name) + 1) * cols
	if cap(m.table) < size {
		m.table = make([][2]matchCell, size)
	}
	table := m.table[:size]
	for j := range cols {
		table[j] = [2]matchCell{{score: noMatch}, {score: noMatch}}
	}
	table[0][0] = matchCell{}

	segments, lastSegment := 1, 0
	for i, role := range roles {
		if role == roleSeparator {
			segments++
			lastSegment = i + 1
		}
	}
	for i := 1; i <= len(name); i++ {
		role := roles[i-1]
		if role == roleSeparator && segments > 1 {
			segments--
		}
		// Skipping the start of the name or of its last segment costs.
		var skip int32
		if i == 1 || i-1 == lastSegment {
			skip = 1
		}
		above, row := table[(i-1)*cols:i*cols], table[i*cols:(i+1)*cols]
		at := matchPoint{b: name[i-1], lower: lower[i-1], rest: lower[i-1:], role: role, last: segments <= 1, aligned: i-1 == 0 || i-1 == lastSegment}
		for j := range cols {
			from := better(above[j])
			skipped := above[j][from].score
			if j != cols-1 {
				skipped -= skip
			}
			row[j] = [2]matchCell{{score: skipped, prev: from}, {score: noMatch}}
			if j > 0 {
				if char, ok := m.charScore(&at, j); ok {
					row[j][1] = at.extend(above[j-1], char)
				}
			}
		}
	}
	end := table[len(name)*cols+cols-1]
	return end[better(end)].score
}

// matchPoint is what aligning a pattern byte with a name byte depends on.
type matchPoint struct {
	b, lower byte
	rest     []byte // the lower-cased name from this byte on
	role     runeRole
	last     bool // the byte is in the name's last segment
	aligned  bool // the byte starts the name or its last segment
}

// charScore rates matching the j'th byte of the pattern, counting from 1,
// with the name byte at, and reports whether they can be matched at all.
func (m *fuzzyMatcher) charScore(at *matchPoint, j int) (int32, bool) {
	if at.lower != m.lower[j-1] {
		return 0, false
	}
	wantsHead := m.roles[j-1] == roleHead
	if at.role == roleTail && wantsHead && (j > 1 || !bytes.HasPrefix(at.rest, m.short)) {
		return 0, false
	}
	var score int32
	if at.last {
		score++
	}
	if at.b == m.pattern[j-1] || at.role == roleHead && !m.mixedCase {
		score++
	}
	if at.role == roleTail && wantsHead {
		score--
	}
	if j == 1 && at.role == roleTail {
		score -= 4
	}
	return score, true
}

// extend returns the best alignment ending in a match worth char at this
// point, after one of the two in before.
func (at *matchPoint) extend(before [2]matchCell, char int32) matchCell {
	best := matchCell{score: noMatch}
	for matched := range uint8(2) {
		score := before[matched].score + char
		if matched == 1 || at.aligned {
			score += 2 // consecutive
		}
		if matched == 0 && (at.role == roleTail || at.role == roleUpperTail) {
			score -= 3 // starting inside a word
		}
		if score > best.score {
			best = matchCell{score: score, prev: matched}
		}
	}
	return best
}

// better returns which of the two alignments in c scores higher.
func better(c [2]matchCell) uint8 {
	if c[0].score < c[1].score {
		return 1
	}
	return 0
}

// scattered reports whether the best alignment takes more than one short
// piece from inside words.
func (m *fuzzyMatcher) scattered(roles []runeRole) bool {
	if len(m.pattern) < 2 {
		return false
	}
	cols := len(m.pattern) + 1
	i, j := len(roles), len(m.pattern)
	k := better(m.table[i*cols+j])
	pieces, run := 0, 0
	for i > 0 {
		take := k == 1
		k = m.table[i*cols+j][k].prev
		if take {
			run++
			if k == 0 && run < 3 && roles[i-1] == roleTail {
				pieces++
				if pieces > 1 {
					return true
				}
			}
			j--
		} else {
			run = 0
		}
		i--
	}
	return false
}

// How a name starting with the typed text rates, and one only holding its
// letters. A scattered match stays so far below that it never outranks a
// name starting with the text, even one of the expected type.
const (
	exactScore      = 1.1
	prefixScore     = 1.0
	foldPrefixScore = 0.8
	scatteredScore  = 0.08
)

// match rates name against the text typed before the cursor, or returns 0 if
// it does not match.
func (c *completer) match(name string) float64 {
	switch n := len(c.prefix); {
	case n == 0:
		return prefixScore
	case name == c.prefix:
		return exactScore
	case strings.HasPrefix(name, c.prefix):
		return prefixScore
	case hasPrefixFold(name, c.prefix):
		return foldPrefixScore
	}
	if c.matcher == nil || c.matcher.pattern != c.prefix {
		c.matcher = newFuzzyMatcher(c.prefix)
	}
	return c.matcher.score(name) * scatteredScore
}

// hasPrefixFold reports whether name starts with prefix, whatever the case.
func hasPrefixFold(name, prefix string) bool {
	return len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}
