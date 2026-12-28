package server

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
)

// Runs never overlap, and nothing asked for is left unread: neither what
// arrives during a run, up to the step in which its worker ends, nor what
// arrives after that.
func TestReindexQueue_RunsWhatArrivesDuringARunInOneMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q reindexQueue
		spawn := func(f func(context.Context)) bool {
			go f(t.Context())
			return true
		}
		runs := make(chan []string)
		done := make(chan struct{})
		run := func(_ context.Context, pkgPaths []string) {
			runs <- pkgPaths
			<-done
		}
		next := func(want ...string) {
			t.Helper()
			synctest.Wait()
			select {
			case got := <-runs:
				if !slices.Equal(got, want) {
					t.Errorf("run reads %q, want %q", got, want)
				}
			default:
				t.Fatalf("no run is under way, want one reading %q", want)
			}
		}
		idle := func() {
			t.Helper()
			synctest.Wait()
			select {
			case got := <-runs:
				t.Fatalf("a run reads %q, want none under way", got)
			default:
			}
		}

		q.request("a", spawn, run)
		next("a")
		q.request("c", spawn, run)
		q.request("b", spawn, run)
		q.request("c", spawn, run)
		idle() // until the run of a is over
		done <- struct{}{}
		next("b", "c")
		done <- struct{}{}
		idle()

		// The worker has ended.
		q.request("d", spawn, run)
		next("d")
		done <- struct{}{}
		idle()
	})
}
