package analysis

import (
	"slices"
	"testing"
)

// Only the findings of an analyzer gopls does not have are left out of the
// comparison, and they are not lost.
func TestParityDiff_LeavesOutOnlyWhatGoplsCannotReport(t *testing.T) {
	diagnostic := func(analyzer string) Diagnostic {
		return Diagnostic{Analyzer: analyzer, Message: "found", Severity: SeverityWarning}
	}
	got := []Diagnostic{diagnostic("ptrtoerror"), diagnostic("printf"), diagnostic("compiler")}

	diff, uncompared := parityDiff(got, nil, map[string]bool{"printf": true})

	if len(uncompared) != 1 || uncompared[0] != parityOf(&got[0]) {
		t.Errorf("uncompared = %q, want the ptrtoerror finding", uncompared)
	}
	want := []string{"only golance: " + parityOf(&got[2]), "only golance: " + parityOf(&got[1])}
	slices.Sort(diff)
	slices.Sort(want)
	if !slices.Equal(diff, want) {
		t.Errorf("diff = %q, want %q", diff, want)
	}
}

func TestOlderGo(t *testing.T) {
	cases := []struct {
		built, toolchain string
		want             bool
	}{
		{"go1.26.4", "go1.27.4", true},
		{"go1.27.4", "go1.28-devel_8b66a5f510 Fri Dec 11 16:23:03 2026 -0800", true},
		{"go1.26.4", "go1.26.12", false},
		{"go1.27.4", "go1.26.4", false},
		{"", "go1.27.4", false},
	}
	for _, tc := range cases {
		if got := olderGo(tc.built, tc.toolchain); got != tc.want {
			t.Errorf("olderGo(%q, %q) = %v, want %v", tc.built, tc.toolchain, got, tc.want)
		}
	}
}
