// Copyright 2021 The Go Authors. All rights reserved.
//
// The fuzzy matcher in this file (fuzzy and its methods) follows the algorithm
// and scoring values of gopls's internal/fuzzy/symbol.go, used under the
// license below.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are
// met:
//
//    * Redistributions of source code must retain the above copyright
// notice, this list of conditions and the following disclaimer.
//    * Redistributions in binary form must reproduce the above
// copyright notice, this list of conditions and the following disclaimer
// in the documentation and/or other materials provided with the
// distribution.
//    * Neither the name of Google LLC nor the names of its
// contributors may be used to endorse or promote products derived from
// this software without specific prior written permission.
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

package symbols

import (
	"strings"
	"unicode"
)

// matcher scores a symbol given as the chunks of its qualified name, the way
// gopls's default symbolMatcher ("fastFuzzy") does, so that the same query
// ranks the same symbols first. It returns the offset the match starts at
// and a score in (0, 1], or a score of 0 for no match. It is not safe for
// concurrent use.
type matcher func(chunks []string) (start int, score float64)

// term is one space-separated field of a query.
type term struct {
	match matcher
	// text is the term's characters, lower-cased: all of them must be in a
	// matching symbol.
	text string
	// fuzzy says the characters need only be in order.
	fuzzy bool
}

// parseQuery splits query into its terms: "^abc" matches a prefix, "'abc" a
// substring and "abc$" a suffix, case-sensitively only if the term has an
// upper-case letter; any other term matches fuzzily.
func parseQuery(query string) []term {
	var terms []term
	for _, field := range strings.Fields(query) {
		var t term
		switch {
		case strings.HasPrefix(field, "^"):
			t = exactTerm(field[1:], func(s, sub string) int {
				if strings.HasPrefix(s, sub) {
					return 0
				}
				return -1
			})
		case strings.HasPrefix(field, "'"):
			t = exactTerm(field[1:], strings.LastIndex)
		case strings.HasSuffix(field, "$"):
			t = exactTerm(field[:len(field)-1], func(s, sub string) int {
				if strings.HasSuffix(s, sub) {
					return len(s) - len(sub)
				}
				return -1
			})
		default:
			t = term{text: strings.ToLower(field), fuzzy: true}
			t.match = newFuzzy(t.text).match
		}
		terms = append(terms, t)
	}
	return terms
}

func exactTerm(sub string, index func(s, sub string) int) term {
	folded := strings.ToLower(sub) == sub
	return term{
		text: strings.ToLower(sub),
		match: func(chunks []string) (int, float64) {
			s := strings.Join(chunks, "")
			if folded {
				s = strings.ToLower(s)
			}
			if i := index(s, sub); i >= 0 {
				return i, 1
			}
			return -1, 0
		},
	}
}

// combine returns the matcher requiring every one of terms.
func combine(terms []term) matcher {
	if len(terms) == 1 {
		return terms[0].match
	}
	return func(chunks []string) (int, float64) {
		first, score := 0, 1.0
		for _, t := range terms {
			i, s := t.match(chunks)
			first = min(first, i)
			score *= s
		}
		return first, score
	}
}

// maxInput bounds the runes of a symbol, and of a pattern, that are matched.
const maxInput = 255

// The roles of a rune of the input.
const (
	startsSegment = 1 << iota // after a '.' or a '/', or first
	startsWord                // starts a segment or a camel-case word
	separates                 // is a '.' or a '/'
	upperCase
)

// fuzzy is a matcher of a pattern whose characters appear in order.
type fuzzy struct {
	pattern []rune
	text    [maxInput]rune
	role    [maxInput]uint8
	depth   [maxInput]uint8 // segments between the rune and the end, at most 3
	n       int
}

func newFuzzy(pattern string) *fuzzy {
	runes := []rune(pattern)
	return &fuzzy{pattern: runes[:min(len(runes), maxInput)]}
}

func (m *fuzzy) load(chunks []string) {
	m.n = 0
	next := uint8(startsSegment | startsWord)
	for _, chunk := range chunks {
		for _, r := range chunk {
			if m.n == maxInput {
				return
			}
			role := next
			if r == '.' || r == '/' {
				role |= separates
			}
			lower := unicode.ToLower(r)
			if lower != r {
				if m.n == 0 || m.role[m.n-1]&upperCase == 0 {
					role |= startsWord
				}
				role |= upperCase
			}
			m.text[m.n], m.role[m.n] = lower, role
			m.n++
			next = 0
			if role&separates != 0 {
				next = startsSegment | startsWord
			}
		}
	}
}

// rightmost returns where the last occurrence of the pattern starts, or -1,
// and records how many segments from the end each rune it passed is.
func (m *fuzzy) rightmost() int {
	pi := len(m.pattern) - 1
	depth := uint8(0)
	for i := m.n - 1; i >= 0; i-- {
		if depth < 3 && m.role[i]&separates != 0 {
			depth++
		}
		m.depth[i] = depth
		if m.text[i] == m.pattern[pi] {
			if pi == 0 {
				return i
			}
			pi--
		}
	}
	return -1
}

// match scores the leftmost occurrence within the rightmost one: each matched
// rune counts for more when it starts a segment or a word, or follows the
// previous one, and for less the further its segment is from the end.
func (m *fuzzy) match(chunks []string) (int, float64) {
	m.load(chunks)
	start := m.rightmost()
	if start < 0 {
		return -1, 0
	}
	total, last, pi := 0.0, -2, 0
	for i := start; i < m.n && pi < len(m.pattern); i++ {
		if m.text[i] != m.pattern[pi] {
			continue
		}
		pi++
		total += m.runeScore(i, last == i-1, pi == len(m.pattern)) * (1 - 0.1*float64(m.depth[i]))
		last = i
	}
	return start, total / float64(len(m.pattern))
}

func (m *fuzzy) runeScore(i int, follows, final bool) float64 {
	switch {
	case m.role[i]&startsSegment != 0:
		return 1
	case m.role[i]&startsWord != 0:
		return 0.9
	case !follows:
		return 0.6
	// A run ending inside a word counts for less than a whole one.
	case !final || i == m.n-1 || m.role[i+1]&separates != 0:
		return 0.9
	case m.role[i+1]&startsWord != 0:
		return 0.8
	default:
		return 0.7
	}
}
