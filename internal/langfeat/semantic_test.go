package langfeat_test

import (
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// tokenAt returns the Token whose Range starts at the byte offset of the
// first occurrence of substr in text, failing the test if none is found.
func tokenAt(t *testing.T, toks []langfeat.Token, text []byte, substr string) langfeat.Token {
	t.Helper()
	offset := mustIndex(t, text, substr)
	for _, tok := range toks {
		if tok.Range.StartOffset == offset {
			return tok
		}
	}
	t.Fatalf("no token starts at offset %d (%q); tokens: %+v", offset, substr, toks)
	return langfeat.Token{}
}

func semanticTokens(t *testing.T, pkgDir, file string) ([]langfeat.Token, []byte) {
	t.Helper()
	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, pkgDir, file)
	text, err := reader.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	toks, err := langfeat.SemanticTokens(cp, path, text)
	if err != nil {
		t.Fatalf("SemanticTokens: %v", err)
	}
	return toks, text
}

// TestSemanticTokens_Fixtures pins the token that starts where each row's
// text first appears in a fixture.
func TestSemanticTokens_Fixtures(t *testing.T) {
	type want struct {
		at   string
		kind langfeat.TokenKind
		mods langfeat.TokenModifier
	}
	const def = langfeat.ModDefinition
	fixtures := []struct {
		name string // of the fixture's package and file
		want []want
	}{
		{name: "semantic", want: []want{
			{"semantic\n\nimport", langfeat.TokenNamespace, 0},
			{"Shape interface", langfeat.TokenType, def | langfeat.ModInterface},
			{"Rect struct", langfeat.TokenType, def | langfeat.ModStruct},
			{"Width, Height", langfeat.TokenProperty, def | langfeat.ModNumber},
			{"r Rect) Area", langfeat.TokenParameter, def | langfeat.ModStruct},
			{"Area() float64", langfeat.TokenMethod, def | langfeat.ModSignature},
			// Uses of the receiver and of a field are not definitions.
			{"r.Width * r.Height", langfeat.TokenParameter, langfeat.ModStruct},
			{"Width * r.Height", langfeat.TokenProperty, langfeat.ModNumber},
			// gopls makes a package-level var static, never a const.
			{"MaxShapes = 16", langfeat.TokenVariable, def | langfeat.ModReadonly | langfeat.ModNumber},
			{"count int", langfeat.TokenVariable, def | langfeat.ModStatic | langfeat.ModNumber},
			{"msg := fmt.Sprintf", langfeat.TokenVariable, def | langfeat.ModString},
			{"T any]", langfeat.TokenTypeParameter, def},
			{"any](xs", langfeat.TokenType, langfeat.ModDefaultLibrary | langfeat.ModInterface},
			{"T {\n\treturn", langfeat.TokenTypeParameter, 0},
			// Only predeclared names are defaultLibrary.
			{"fmt.Sprintf", langfeat.TokenNamespace, 0},
			{"Sprintf(\"rect", langfeat.TokenFunction, langfeat.ModSignature},
			{"len(s)", langfeat.TokenFunction, langfeat.ModDefaultLibrary},
			{"Describe(r Rect)", langfeat.TokenFunction, def | langfeat.ModSignature | langfeat.ModDeprecated},
			{"lengthOf(s string)", langfeat.TokenFunction, def | langfeat.ModSignature},
			{"s string) int", langfeat.TokenParameter, def | langfeat.ModString},
			{"package semantic", langfeat.TokenKeyword, 0},
			{"// Package semantic", langfeat.TokenComment, 0},
			{`"rect `, langfeat.TokenString, 0},
			{"16", langfeat.TokenNumber, 0},
			{"* r.Height", langfeat.TokenOperator, 0},
		}},
		// A file with type errors and a dangling "." still has its tokens.
		{name: "broken", want: []want{
			{"type Foo struct", langfeat.TokenKeyword, 0},
			{"// Foo has a Bar field.", langfeat.TokenComment, 0},
			{"strings\"\n", langfeat.TokenNamespace, 0},
		}},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			toks, text := semanticTokens(t, f.name, f.name+".go")
			for _, w := range f.want {
				if tok := tokenAt(t, toks, text, w.at); tok.Kind != w.kind || tok.Modifiers != w.mods {
					t.Errorf("token at %q = kind %v modifiers %#x, want kind %v modifiers %#x", w.at, tok.Kind, tok.Modifiers, w.kind, w.mods)
				}
			}
		})
	}
}

func TestSemanticTokens_SortedAndNonOverlapping(t *testing.T) {
	toks, text := semanticTokens(t, "semantic", "semantic.go")
	if len(toks) == 0 {
		t.Fatal("SemanticTokens returned no tokens")
	}
	for i, tok := range toks {
		if tok.Range.StartOffset >= tok.Range.EndOffset {
			t.Errorf("toks[%d] = %+v, has a non-positive-length range", i, tok)
		}
		for j := tok.Range.StartOffset; j < tok.Range.EndOffset; j++ {
			if text[j] == '\n' {
				t.Errorf("toks[%d] = %+v, spans a line break", i, tok)
			}
		}
		if i == 0 {
			continue
		}
		prev := toks[i-1]
		if tok.Range.StartOffset < prev.Range.EndOffset {
			t.Errorf("toks[%d] = %+v overlaps toks[%d] = %+v", i, tok, i-1, prev)
		}
	}
}

func TestSemanticTokens_MultilineTokensAreOnePerLine(t *testing.T) {
	content := "package semantic\n\n/*\nfirst\n\nthird\n*/\nvar raw = `a\n\n\tb`\n"
	reader := overlay.New()
	cp, path := newCheckedPackageOverlay(t, reader, "semantic", "semantic.go", content)
	toks, err := langfeat.SemanticTokens(cp, path, []byte(content))
	if err != nil {
		t.Fatalf("SemanticTokens: %v", err)
	}

	got := make([]string, 0, len(toks))
	for _, tok := range toks {
		got = append(got, content[tok.Range.StartOffset:tok.Range.EndOffset])
	}
	want := []string{"package", "semantic", "/*", "first", "third", "*/", "var", "raw", "`a", "\tb`"}
	if !slices.Equal(got, want) {
		t.Errorf("tokens = %q, want %q", got, want)
	}
}
