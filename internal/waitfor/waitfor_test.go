package waitfor

import "testing"

// TestGraph_Wait refuses exactly the waits that would close a circle.
func TestGraph_Wait(t *testing.T) {
	var g Graph[string]
	wait := func(from, to string, want bool) func() {
		t.Helper()
		done, ok := g.Wait(from, to)
		if ok != want {
			t.Fatalf("Wait(%s, %s) = %v, want %v", from, to, ok, want)
		}
		return done
	}

	wait("a", "a", false)
	ab := wait("a", "b", true)
	bc := wait("b", "c", true)
	wait("c", "a", false)
	wait("b", "a", false)
	wait("d", "a", true)
	ac := wait("a", "c", true)

	again := wait("a", "b", true)
	ab()
	wait("b", "a", false)
	again()
	ac()
	wait("b", "a", true)
	bc()
	wait("c", "b", true)
}

// TestGraph_Wait_IsOverWhenAChannelCloses allows what a waiter that has been
// answered, but has not called done, would otherwise refuse.
func TestGraph_Wait_IsOverWhenAChannelCloses(t *testing.T) {
	var g Graph[string]
	answered, abandoned := make(chan struct{}), make(chan struct{})
	if _, ok := g.Wait("a", "b", answered, abandoned); !ok {
		t.Fatal("Wait(a, b) refused")
	}
	if _, ok := g.Wait("b", "a"); ok {
		t.Fatal("Wait(b, a) allowed while a waits for b")
	}
	close(abandoned)
	done, ok := g.Wait("b", "a")
	if !ok {
		t.Fatal("Wait(b, a) refused after a gave up waiting")
	}
	done()
}
