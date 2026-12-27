package sigmatch

import "testing"

func TestUnify_Signatures(t *testing.T) {
	p0, p1 := Param(0), Param(1)
	tests := []struct {
		name, a, b string
		want       bool
	}{
		{"parameter against a type", "(" + p0 + ")()", "(string)()", true},
		{"parameters of different sides are apart", "(" + p0 + ")(" + p0 + ")", "(" + p0 + ")(int)", true},
		{"one binding throughout", "(" + p0 + "," + p0 + ")()", "(int,string)()", false},
		{"two parameters", "(" + p0 + "," + p1 + ")()", "(int,string)()", true},
		{"count of parameters", "(" + p0 + ")()", "(int,int)()", false},
		{"count of results", "()(" + p0 + ")", "()()", false},
		{"instantiation", "(...example.com/a.Set[" + p0 + "])()", "(...example.com/a.Set[int])()", true},
		{"composite", "(map[" + p0 + "]*[]" + p1 + ")(func(" + p0 + ")(error))", "(map[string]*[]int)(func(string)(error))", true},
		{"composite mismatch", "([4]" + p0 + ")()", "([]int)()", false},
		{"channel direction", "(<-chan " + p0 + ")()", "(chan int)()", false},
		{"struct", "(struct{A " + p0 + ` "tag:\"x\"";b.C})()`, `(struct{A int "tag:\"x\"";b.C})()`, true},
		{"interface", "(interface{Get()(" + p0 + ")})()", "(interface{Get()(int)})()", true},
		{"a type cannot contain itself", "(" + p0 + "," + p0 + ")()", "(" + p0 + ",[]" + p0 + ")()", false},
		{"unreadable", "(", "(" + p0 + ")()", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Unify(tt.a, tt.b); got != tt.want {
				t.Errorf("Unify(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestFingerprint_MarksGeneric(t *testing.T) {
	if Generic(Fingerprint("(int)()")) {
		t.Error("a concrete signature is marked generic")
	}
	if !Generic(Fingerprint("(" + Param(0) + ")()")) {
		t.Error("a signature with a type parameter is not marked generic")
	}
}
