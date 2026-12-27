package modfeat

import (
	"slices"
	"strings"
	"testing"
)

const required = `module example.com/m

go 1.26

require (
	example.com/a v1.0.0
	example.com/local v0.0.0
)

replace example.com/local => ./local
`

func TestSumDiagnostics(t *testing.T) {
	tests := []struct {
		name, sum string
		want      int
	}{
		{"listed", "example.com/a v1.0.0/go.mod h1:x=\n", 0},
		{"lacking", "example.com/a v1.0.0 h1:x=\n", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SumDiagnostics(parse(t, required), []byte(tt.sum)); len(got) != tt.want {
				t.Errorf("SumDiagnostics = %+v, want %d", got, tt.want)
			}
		})
	}
}

func TestVendorDiagnostics(t *testing.T) {
	all := "# example.com/a v1.0.0\n## explicit\n# example.com/local v0.0.0 => ./local\n"
	if got := VendorDiagnostics(parse(t, required), []byte(all)); got != nil {
		t.Errorf("VendorDiagnostics(consistent) = %+v", got)
	}
	got := VendorDiagnostics(parse(t, required), []byte("# example.com/a v0.9.0\n"))
	if len(got) != 1 || got[0].Fixes[0].Command.Action != ActionVendor || !strings.HasPrefix(got[0].Message, "inconsistent vendoring") {
		t.Errorf("VendorDiagnostics(stale) = %+v", got)
	}
}

const vulnOutput = `{"config":{}}
{"finding":{"osv":"GO-1","fixed_version":"v1.1.0","trace":[{"module":"example.com/a"}]}}
{"finding":{"osv":"GO-1","fixed_version":"v1.1.0","trace":[{"module":"example.com/a","function":"F"}]}}
{"finding":{"osv":"GO-2","fixed_version":"v0.9.0","trace":[{"module":"example.com/a"}]}}
`

func TestVulnDiagnostics(t *testing.T) {
	found, err := ParseVulncheck(strings.NewReader(vulnOutput))
	if err != nil {
		t.Fatalf("ParseVulncheck: %v", err)
	}
	diags := VulnDiagnostics(parse(t, required), found)
	var got []string
	for _, d := range diags {
		got = append(got, d.Message)
	}
	want := []string{"example.com/a has a vulnerability called by the code: GO-1"}
	if !slices.Equal(got, want) {
		t.Errorf("VulnDiagnostics = %q, want %q", got, want)
	}
	if _, err := ParseVulncheck(strings.NewReader("oops")); err == nil {
		t.Error("ParseVulncheck accepted bad output")
	}
}
