package langfeat_test

import (
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// tok is a shorthand for building a langfeat.Token in these tests.
func tok(start, end int, kind langfeat.TokenKind, mods langfeat.TokenModifier) langfeat.Token {
	return langfeat.Token{Range: langfeat.Range{StartOffset: start, EndOffset: end}, Kind: kind, Modifiers: mods}
}

// TestEncode pins LSP's relative encoding: for each token the lines since the
// previous one, the column (from the previous one's on the same line), the
// length, the kind and the modifiers, columns and lengths in UTF-16 units.
func TestEncode(t *testing.T) {
	const (
		keyword  = langfeat.TokenKeyword
		variable = langfeat.TokenVariable
		mods     = langfeat.ModDefinition | langfeat.ModStatic | langfeat.ModReadonly
	)
	tests := []struct {
		name string
		text string
		toks []langfeat.Token
		want []uint32
	}{
		{name: "no tokens", text: "anything"},
		{
			name: "modifiers pass through",
			text: "abc",
			toks: []langfeat.Token{tok(0, 3, variable, mods)},
			want: []uint32{0, 0, 3, uint32(variable), uint32(mods)},
		},
		{
			name: "adjacent tokens on one line",
			text: "a+b",
			toks: []langfeat.Token{tok(0, 1, variable, 0), tok(1, 2, langfeat.TokenOperator, 0), tok(2, 3, variable, 0)},
			want: []uint32{
				0, 0, 1, uint32(variable), 0,
				0, 1, 1, uint32(langfeat.TokenOperator), 0,
				0, 1, 1, uint32(variable), 0,
			},
		},
		{
			name: "a gap on one line",
			text: "ab cd",
			toks: []langfeat.Token{tok(0, 2, variable, 0), tok(3, 5, variable, 0)},
			want: []uint32{0, 0, 2, uint32(variable), 0, 0, 3, 2, uint32(variable), 0},
		},
		{
			name: "each new line restarts the column",
			text: "a\nb\n  c",
			toks: []langfeat.Token{tok(0, 1, keyword, 0), tok(2, 3, keyword, 0), tok(6, 7, keyword, 0)},
			want: []uint32{
				0, 0, 1, uint32(keyword), 0,
				1, 0, 1, uint32(keyword), 0,
				1, 2, 1, uint32(keyword), 0,
			},
		},
		{
			name: "text before the first token",
			text: "  x",
			toks: []langfeat.Token{tok(2, 3, variable, 0)},
			want: []uint32{0, 2, 1, uint32(variable), 0},
		},
		{
			// Three UTF-8 bytes and one UTF-16 unit each.
			name: "runes of the basic plane",
			text: "日本語 x",
			toks: []langfeat.Token{tok(0, 9, langfeat.TokenComment, 0), tok(10, 11, variable, 0)},
			want: []uint32{0, 0, 3, uint32(langfeat.TokenComment), 0, 0, 4, 1, uint32(variable), 0},
		},
		{
			// Four UTF-8 bytes, two UTF-16 units, one rune.
			name: "a surrogate pair",
			text: "😀x",
			toks: []langfeat.Token{tok(0, 4, langfeat.TokenString, 0), tok(4, 5, variable, 0)},
			want: []uint32{0, 0, 2, uint32(langfeat.TokenString), 0, 0, 2, 1, uint32(variable), 0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := langfeat.Encode([]byte(tt.text), tt.toks); !slices.Equal(got, tt.want) {
				t.Errorf("Encode = %v, want %v", got, tt.want)
			}
		})
	}
}
