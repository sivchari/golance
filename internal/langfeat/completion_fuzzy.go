package langfeat

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Match scores, best first. A fuzzy match scores below maxFuzzyScore, so
// that any prefix match outranks it.
// maxFuzzyScore stays so far below the prefix scores that a scattered
// match never outranks a name starting with the typed text, even one of the
// expected type competing with a name that is not.
const (
	exactScore      = 1.1
	prefixScore     = 1.0
	foldPrefixScore = 0.9
	maxFuzzyScore   = 0.08
)

// matchScore rates how well name matches the typed pattern, or 0 if it does
// not match. A pattern that is not a prefix matches fuzzily if its runes
// occur in order in name and the first one starts a word of name, a word
// starting at a camel-case hump or after "_" or ".".
func matchScore(pattern, name string) float64 {
	switch {
	case pattern == "":
		return prefixScore
	case pattern == name:
		return exactScore
	case strings.HasPrefix(name, pattern):
		return prefixScore
	case len(name) >= len(pattern) && strings.EqualFold(name[:len(pattern)], pattern):
		return foldPrefixScore
	}
	return fuzzyScore(pattern, name)
}

// maxFuzzyRunes bounds the names and patterns fuzzy matching considers, so
// that it can work in fixed-size buffers.
const maxFuzzyRunes = 128

func fuzzyScore(pattern, name string) float64 {
	if len(pattern) > len(name) || len(name) > maxFuzzyRunes {
		return 0
	}
	var nameBuf [maxFuzzyRunes]rune
	var startBuf [maxFuzzyRunes]bool
	n := 0
	for _, r := range name {
		nameBuf[n] = r
		n++
	}
	runes := nameBuf[:n]
	starts := startBuf[:n]
	for i := range runes {
		starts[i] = isWordStart(runes, i)
	}

	// prev[j] is the best score of the pattern so far with its last rune
	// matched at name rune j, or negative if there is no such match.
	var rows [2][maxFuzzyRunes]float64
	prev, cur := rows[0][:n], rows[1][:n]
	length := 0
	for _, p := range pattern {
		matchRow(cur, prev, runes, starts, p, length == 0)
		prev, cur = cur, prev
		length++
	}

	best := slices.Max(prev)
	if best <= 0 {
		return 0
	}
	quality := best / float64(length)
	coverage := float64(utf8.RuneCountInString(pattern)) / float64(n)
	return maxFuzzyScore * quality * (0.9 + 0.1*coverage)
}

// matchRow fills cur with the best scores of matching pattern rune p at each
// name rune, given prev, those of the pattern rune before it.
func matchRow(cur, prev []float64, runes []rune, starts []bool, p rune, first bool) {
	lower := unicode.ToLower(p)
	best := -1.0 // best of prev[:j-1]
	for j := range runes {
		if j >= 2 {
			best = max(best, prev[j-2])
		}
		cur[j] = -1
		if unicode.ToLower(runes[j]) != lower {
			continue
		}
		score := 0.3
		if starts[j] {
			score = 1
		}
		if runes[j] != p {
			score -= 0.1
		}
		switch {
		case first:
			if starts[j] {
				cur[j] = score
			}
			continue
		case best >= 0:
			cur[j] = best + score
		}
		if j >= 1 && prev[j-1] >= 0 {
			// A rune continuing a run counts like a word start.
			cur[j] = max(cur[j], prev[j-1]+max(score, 0.9))
		}
	}
}

// isWordStart reports whether runes[i] begins a word of an identifier.
func isWordStart(runes []rune, i int) bool {
	if i == 0 {
		return true
	}
	r, prev := runes[i], runes[i-1]
	switch {
	case r == '_' || r == '.':
		return false
	case prev == '_' || prev == '.':
		return true
	case unicode.IsUpper(r):
		// "aB" starts a word at B, and so does the last capital of an
		// acronym followed by a lower-case rune, as in "HTTPServer".
		return !unicode.IsUpper(prev) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))
	case unicode.IsDigit(r):
		return !unicode.IsDigit(prev)
	default:
		return false
	}
}
