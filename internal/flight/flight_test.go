package flight_test

import (
	"testing"

	"github.com/sivchari/golance/internal/flight"
)

// A key left under way by a panic would hand that panic to every later caller.
func TestGroup_Do_PanickedKeyRunsAgain(t *testing.T) {
	var g flight.Group[int]
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recovered %v, want boom", r)
			}
		}()
		_, _ = g.Do("k", func() (int, error) { panic("boom") })
	}()

	got, err := g.Do("k", func() (int, error) { return 1, nil })
	if got != 1 || err != nil {
		t.Errorf("Do after a panic = %d, %v, want 1, nil", got, err)
	}
}
