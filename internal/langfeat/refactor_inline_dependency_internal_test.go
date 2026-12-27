package langfeat

import "testing"

func TestDependency_copyable(t *testing.T) {
	tests := []struct {
		name, path     string
		standard, want bool
	}{
		{"standard package", "os", true, true},
		{"cgo", "C", false, false},
		{"vendored by its full path", "vendor/golang.org/x/net/dns/dnsmessage", true, false},
		{"vendored by the standard library", "golang.org/x/net/dns/dnsmessage", true, false},
		{"module of a dependency", "golang.org/x/net/dns/dnsmessage", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep := &Dependency{Standard: tt.standard}
			if got := dep.copyable(tt.path); got != tt.want {
				t.Errorf("copyable(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}
