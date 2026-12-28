package xref

import (
	"go/token"
	"testing"
)

const (
	pkgSpeaker     = "example.com/xrefmod/speaker"
	pkgSpeakerImpl = "example.com/xrefmod/speakerimpl"
	pkgSpeakerUse  = "example.com/xrefmod/speakeruse"
	pkgGreeterUse  = "example.com/xrefmod/greeteruse"
)

// wantLoc checks for the first occurrence of name in file.
func wantLoc(t *testing.T, locs []Location, file, name string) {
	t.Helper()
	wantLine, wantCol := identOccurrence(t, file, name)
	for _, l := range locs {
		if l.File == file && int(l.Line) == wantLine && int(l.Col) == wantCol {
			return
		}
	}
	t.Errorf("locations %+v missing %s at %s:%d:%d", locs, name, file, wantLine, wantCol)
}

func TestImplementation_Workspace(t *testing.T) {
	_, snap, db, cas := newResolverAndStoreForDir(t, testModule)
	greeter := identOccurrences(t, goFile(t, snap, pkgIface, "iface.go"), "Greeter")[0]
	person := identOccurrences(t, goFile(t, snap, pkgImpl, "impl.go"), "Person")[0]
	use := identOccurrences(t, goFile(t, snap, pkgGreeterUse, "greeteruse.go"), "Greeter")[0]
	speak := identOccurrences(t, goFile(t, snap, pkgSpeaker, "speaker.go"), "Speak")[0]
	methods := identOccurrences(t, goFile(t, snap, pkgSpeakerImpl, "speakerimpl.go"), "Speak")
	calls := identOccurrences(t, goFile(t, snap, pkgSpeakerUse, "speakeruse.go"), "Speak")
	if len(methods) != 2 || len(calls) < 2 {
		t.Fatalf("Speak declarations = %v, calls = %v", methods, calls)
	}

	for _, tt := range []struct {
		name string
		from token.Position
		want []token.Position
	}{
		{"interface declaration", greeter, []token.Position{person}},
		{"concrete type", person, []token.Position{greeter}},
		{"interface use", use, []token.Position{person}},
		{"interface method", speak, methods},
		{"concrete method", methods[0], []token.Position{speak}},
		{"concrete method call", calls[1], []token.Position{speak}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := New(db, cas, snap, false)
			got, err := r.Implementation(t.Context(), tt.from.Filename, tt.from.Line, tt.from.Column)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Implementation(%v) = %v, want %v", tt.from, got, tt.want)
			}
			for i, want := range tt.want {
				if got[i].File != want.Filename || int(got[i].Line) != want.Line || int(got[i].Col) != want.Column {
					t.Errorf("Implementation(%v)[%d] = %v, want %v", tt.from, i, got[i], want)
				}
			}
		})
	}
}
