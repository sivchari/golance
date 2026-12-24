//go:build go1.27

package analysis

import "testing"

// Embedded fields can be set directly from go1.27 on, so the fixture needs a
// toolchain that new.
func TestAnalyze_EmbedLit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		"go.mod": "module " + fixtureModule + "\n\ngo 1.27\n",
		"a.go": "package m\n\ntype Inner struct{ A int }\n\ntype Deep struct{ B int }\n\n" +
			"type Mid struct{ Deep }\n\ntype T struct {\n\tInner\n\tMid\n}\n\n" +
			"var v = T{\n\tInner: Inner{\n\t\tA: 1,\n\t},\n\tMid: Mid{Deep: Deep{B: 2}},\n}\n",
	})
	diags := analyze(t, newTestDriver(t, f), f.check(""), "embedlit")

	// One per field type that can go, on the field, as gopls reports it.
	assertDiagnostics(t, diags, []string{
		"15: embedded field type can be removed",
		"18: embedded field type can be removed",
		"18: embedded field type can be removed",
	})
	for _, d := range diags {
		if d.Start.Line != d.End.Line {
			t.Errorf("diagnostic spans lines %d to %d, want the field's line", d.Start.Line+1, d.End.Line+1)
		}
	}
}
