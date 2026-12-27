package langfeat_test

// This closes audit-informational.md's rangeFormatting entry in the
// "UNVERIFIABLE this pass" finding: gopls has no CLI subcommand for
// rangeFormatting, and textDocument/rangeFormatting (handlers_nav.go's
// handleDocumentRangeFormatting) formats through langfeat.Format alone
// (never langfeat.OrganizeImports' goimports-derived import management),
// so the feature's correctness reduces to Format being exactly
// go/format.Source, the formatter gopls's own rangeFormatting/formatting
// handlers call.

import (
	"bytes"
	"go/format"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestFormat_MatchesGoFormatSource asserts langfeat.Format's output is
// byte-for-byte identical to go/format.Source's own — the same formatter
// gopls itself uses — for both an already-formatted and an unformatted
// input.
func TestFormat_MatchesGoFormatSource(t *testing.T) {
	for name, src := range map[string]string{
		"AlreadyFormatted": "package p\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
		"Unformatted":      "package p\n\nfunc Add(a,b int) int {\n\treturn   a+b\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := langfeat.Format([]byte(src))
			if err != nil {
				t.Fatalf("Format: %v", err)
			}
			want, err := format.Source([]byte(src))
			if err != nil {
				t.Fatalf("format.Source: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("Format(%q) = %q, want %q (go/format.Source)", src, got, want)
			}
		})
	}
}
