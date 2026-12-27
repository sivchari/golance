package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

func hasLabel(items []langfeat.CompletionItem, label string) bool {
	for _, it := range items {
		if it.Label == label {
			return true
		}
	}
	return false
}

// TestCompletion_CrossPackageGenericInstantiationOverlay completes a member of
// another package's instantiated generic type in a file that exists only in the
// editor.
func TestCompletion_CrossPackageGenericInstantiationOverlay(t *testing.T) {
	reader := overlay.New()
	content := "package auditfeat\n\n" +
		"import \"example.com/langfeatmod/auditfeat/auditsub\"\n\n" +
		"func useBoxCompletionOverlay() {\n" +
		"\tb := auditsub.Box[int]{Value: 42}\n" +
		"\t_ = b.\n" +
		"}\n"
	cp, path := newCheckedPackageOverlay(t, reader, "auditfeat", "zz_completion_scratch_overlay.go", content)

	items, err := complete(cp, []byte(content), path, mustIndex(t, []byte(content), "b.\n")+len("b."))
	if err != nil {
		t.Fatalf("Completion: %v", err)
	}
	if !hasLabel(items, "Value") {
		t.Errorf("Completion results = %+v, want Box[int]'s Value field", items)
	}
}

// A didChange can shrink the buffer between the read that validates a request's
// offset and the read completion makes, which used to panic.
func TestCompletion_OffsetPastEndOfText(t *testing.T) {
	cp, path, text := openFile(t, "unimported", "unimported.go")
	if _, err := complete(cp, text, path, len(text)+1000); err != nil {
		t.Fatalf("Completion with an out-of-range offset: %v", err)
	}
}
