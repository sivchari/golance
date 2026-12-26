package langfeat_test

// This file drives a real gopls (skipped if not on PATH) as the parity oracle
// for langfeat.FoldingRanges, over testdata/module/parityaudit/parityaudit.go.

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// runGoplsFoldingRanges runs `gopls folding_ranges path` and returns its
// "line:col-line:col" lines. The command folds with character precision.
func runGoplsFoldingRanges(t *testing.T, path string) []string {
	t.Helper()
	cmd := exec.Command("gopls", "folding_ranges", path) //nolint:gosec // a fixture's path
	cmd.Env = append(os.Environ(), "GOCACHE="+t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("gopls folding_ranges %s: %v", path, err)
	}
	var spans []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		spans = append(spans, sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan gopls folding_ranges output: %v", err)
	}
	return spans
}

// TestFoldingRanges_GoplsParity asserts langfeat.FoldingRanges reports the
// ranges gopls does, in its order.
func TestFoldingRanges_GoplsParity(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not on PATH")
	}

	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, "parityaudit", "parityaudit.go")
	text, err := reader.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	ranges, err := langfeat.FoldingRanges(cp, path)
	if err != nil {
		t.Fatalf("FoldingRanges: %v", err)
	}
	got := make([]string, len(ranges))
	for i, r := range ranges {
		startLine, startCol := lineCol(text, r.Range.StartOffset)
		endLine, endCol := lineCol(text, r.Range.EndOffset)
		got[i] = fmt.Sprintf("%d:%d-%d:%d", startLine, startCol, endLine, endCol)
	}

	if want := runGoplsFoldingRanges(t, path); !slices.Equal(got, want) {
		t.Errorf("FoldingRanges = %q, gopls has %q", got, want)
	}
}
