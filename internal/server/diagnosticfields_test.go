package server

import (
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
)

// TestPublishDiagnostics_TypeErrorFields covers what a published type error
// carries besides its message, and that its quick fix is still found when the
// client sends all of it back.
func TestPublishDiagnostics_TypeErrorFields(t *testing.T) {
	const src = "package m\n\nimport \"fmt\"\n\nfunc G() {}\n\nfunc G() {}\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a.go": src})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	got := log.await(t, file, "with the type errors", hasSources("compiler", "compiler", "compiler"))

	codes := make(map[protocol.String]int)
	for i := range got.Diagnostics {
		d := &got.Diagnostics[i]
		code, _ := d.Code.(protocol.String)
		codes[code]++
		if want := errorCodeURL + string(code); string(d.CodeDescription.Href) != want {
			t.Errorf("%s: codeDescription = %q, want %q", code, d.CodeDescription.Href, want)
		}
		if d.Severity != protocol.DiagnosticSeverityError {
			t.Errorf("%s: severity = %v, want error", code, d.Severity)
		}
		unnecessary := code == "UnusedImport"
		if tags := d.Tags.Slice(); unnecessary != (len(tags) == 1 && tags[0] == protocol.DiagnosticTagUnnecessary) {
			t.Errorf("%s: tags = %v", code, tags)
		}
		if code == "DuplicateDecl" && len(d.RelatedInformation) != 1 {
			t.Errorf("%s: relatedInformation = %+v, want the other declaration", code, d.RelatedInformation)
		}
	}
	if codes["UnusedImport"] != 1 || codes["DuplicateDecl"] != 2 {
		t.Errorf("codes = %v, want one UnusedImport and two DuplicateDecl", codes)
	}

	if actions := codeActions(t, s, file, got.Diagnostics); len(actions) != 1 {
		t.Errorf("got %d quick fixes, want the one for the unused import: %+v", len(actions), actions)
	}
}
