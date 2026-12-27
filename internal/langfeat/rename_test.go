package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

func TestPrepareRename_LocalVar(t *testing.T) {
	cp, path, _, offset := openAt(t, "rename", "rename.go", "‸msg := fmt")

	got, err := langfeat.PrepareRename(cp, path, offset)
	if err != nil {
		t.Fatalf("PrepareRename: %v", err)
	}
	if got == nil {
		t.Fatal("PrepareRename returned nil, want a range")
	}
	if got.StartOffset != offset {
		t.Errorf("StartOffset = %d, want %d", got.StartOffset, offset)
	}
}

func TestPrepareRename_PackageName(t *testing.T) {
	cp, path, _, offset := openAt(t, "rename", "rename.go", "‸fmt.Sprintf")

	got, err := langfeat.PrepareRename(cp, path, offset)
	if err != nil {
		t.Fatalf("PrepareRename: %v", err)
	}
	if got == nil || got.StartOffset != offset {
		t.Errorf("PrepareRename = %+v, want the qualifier's range", got)
	}
}

func TestPrepareRename_Keyword(t *testing.T) {
	cp, path, _, offset := openAt(t, "rename", "rename.go", "‸return msg")

	got, err := langfeat.PrepareRename(cp, path, offset)
	if err != nil {
		t.Fatalf("PrepareRename: %v", err)
	}
	if got != nil {
		t.Errorf("PrepareRename = %+v, want nil (cursor is on the \"return\" keyword)", got)
	}
}
