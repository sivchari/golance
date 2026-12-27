package graph

import "testing"

// TestBuildFlagsFingerprint_ChangesWithTrackedEnvVars verifies each of
// GOFLAGS/GOOS/GOARCH/CGO_ENABLED independently changes the fingerprint,
// since any of them can change how the same file set type-checks (see H3's
// CGO_ENABLED/GOOS/GOARCH example).
func TestBuildFlagsFingerprint_ChangesWithTrackedEnvVars(t *testing.T) {
	base := buildFlagsFingerprint(nil, []string{"GOFLAGS=", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"})

	tests := []struct {
		name string
		env  []string
	}{
		{"GOFLAGS changes", []string{"GOFLAGS=-tags=x", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"}},
		{"GOOS changes", []string{"GOFLAGS=", "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0"}},
		{"GOARCH changes", []string{"GOFLAGS=", "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0"}},
		{"CGO_ENABLED changes", []string{"GOFLAGS=", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildFlagsFingerprint(nil, tt.env)
			if got == base {
				t.Errorf("buildFlagsFingerprint unchanged after %s: %q", tt.name, got)
			}
		})
	}
}
