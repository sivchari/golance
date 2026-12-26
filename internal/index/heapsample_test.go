package index

import (
	"runtime"
	"testing"
	"time"
)

func TestHeapSampler_ReportsPeakAndStops(t *testing.T) {
	s := startHeapSampler(time.Millisecond)
	// Keep something allocated so the live heap is observably non-zero.
	keep := make([]byte, 8<<20)
	// The live heap is what the last collection marked: without one since the
	// allocation, the samples may all predate it.
	runtime.GC()
	for deadline := time.Now().Add(10 * time.Second); s.peak.Load() < uint64(len(keep)) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	peak := s.stopAndPeak()
	runtime.KeepAlive(keep)
	if peak == 0 {
		t.Fatal("peak live heap = 0, want > 0")
	}
	if uint64(len(keep)) > peak {
		t.Fatalf("peak %d smaller than a live %d-byte allocation", peak, len(keep))
	}
	select {
	case <-s.done:
	default:
		t.Fatal("sampler goroutine still running after stopAndPeak")
	}
}
