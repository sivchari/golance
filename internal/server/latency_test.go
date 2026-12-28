package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sivchari/golance/internal/rpc"
)

// The dominant phase is the longest one, not the last one or a sum, whether
// the handler or xref, through StatsSink, entered it.
func TestPhaseTimer_DominantPhase(t *testing.T) {
	for name, enter := range map[string]func(*phaseTimer, string){
		"enter":      (*phaseTimer).enter,
		"EnterPhase": (*phaseTimer).EnterPhase,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pt := &phaseTimer{}
				enter(pt, "facts")
				time.Sleep(2 * time.Millisecond)
				enter(pt, "engine.Get")
				time.Sleep(10 * time.Millisecond)
				enter(pt, "depcheck.check")
				time.Sleep(2 * time.Millisecond)

				if name, dur := pt.dominant(); name != "engine.Get" || dur != 10*time.Millisecond {
					t.Errorf("dominant() = (%q, %s), want (%q, %s)", name, dur, "engine.Get", 10*time.Millisecond)
				}
			})
		})
	}
}

// A request that waits for the index is slow because of the wait, not because
// of what it did before.
func TestServerInstrument_NamesTheWaitForTheIndex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		s := New(rpc.NewServer(), Options{Logger: log.New(&buf, "", 0)})
		s.status.enter(indexOpening)

		h := s.instrument("textDocument/references", func(ctx context.Context, _ json.RawMessage) (any, error) {
			phaseTimerFrom(ctx).enter("engine.GetFile")
			time.Sleep(10 * time.Millisecond)
			_, _, err := s.view(ctx, needOpened)
			return nil, err
		})
		go func() {
			time.Sleep(slowRequestThreshold + 10*time.Millisecond)
			s.status.arrived()
		}()
		if _, err := h(t.Context(), nil); err != nil {
			t.Fatalf("instrument-wrapped handler returned error: %v", err)
		}

		if logged := buf.String(); !strings.Contains(logged, "dominant_phase=index.wait dominant_phase_duration=500ms") {
			t.Errorf("log line %q does not lay the time on the wait", logged)
		}
	})
}

// TestServerInstrument_LogsSlowRequestWithDominantPhase verifies instrument
// logs a slow (>= slowRequestThreshold) request's method, duration, and
// dominant phase, when the wrapped handler entered one via its ctx.
func TestServerInstrument_LogsSlowRequestWithDominantPhase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		s := New(rpc.NewServer(), Options{Logger: log.New(&buf, "", 0)})

		h := s.instrument("textDocument/definition", func(ctx context.Context, _ json.RawMessage) (any, error) {
			phaseTimerFrom(ctx).enter("depcheck.check")
			time.Sleep(slowRequestThreshold + 10*time.Millisecond)
			return "result", nil
		})

		result, err := h(context.Background(), nil)
		if err != nil {
			t.Fatalf("instrument-wrapped handler returned error: %v", err)
		}
		if result != "result" {
			t.Errorf("instrument-wrapped handler result = %v, want %q", result, "result")
		}

		logged := buf.String()
		if !strings.Contains(logged, "method=textDocument/definition") {
			t.Errorf("log line %q does not mention the method", logged)
		}
		if !strings.Contains(logged, "duration=510ms") {
			t.Errorf("log line %q does not report the exact duration", logged)
		}
		if !strings.Contains(logged, "dominant_phase=depcheck.check") {
			t.Errorf("log line %q does not mention the dominant phase", logged)
		}
		if !strings.Contains(logged, "dominant_phase_duration=510ms") {
			t.Errorf("log line %q does not report the exact dominant phase duration", logged)
		}
		// Only a handler that counts units logs counts.
		if strings.Contains(logged, "units_visited") {
			t.Errorf("log line %q reports counts nothing made", logged)
		}
	})
}

// TestServerInstrument_LogsReferencesCounts verifies instrument's slow-
// request log line includes the units_visited/bytes_read/records_scanned
// suffix (see phaseTimer.countsSuffix) when the wrapped handler reports
// AddUnit calls through its ctx's phaseTimer — the shape handleReferences
// installs itself as an xref.StatsSink for (see handlers_xref.go).
func TestServerInstrument_LogsReferencesCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		s := New(rpc.NewServer(), Options{Logger: log.New(&buf, "", 0)})

		h := s.instrument("textDocument/references", func(ctx context.Context, _ json.RawMessage) (any, error) {
			pt := phaseTimerFrom(ctx)
			pt.enter("closureWalk")
			pt.AddUnit(1024, 40)
			pt.AddUnit(512, 20)
			time.Sleep(slowRequestThreshold + 10*time.Millisecond)
			return "result", nil
		})

		if _, err := h(context.Background(), nil); err != nil {
			t.Fatalf("instrument-wrapped handler returned error: %v", err)
		}

		logged := buf.String()
		if !strings.Contains(logged, "units_visited=2 bytes_read=1536 records_scanned=60") {
			t.Errorf("log line %q does not contain the expected counts suffix", logged)
		}
	})
}

// TestServerInstrument_FastRequestNeverLogs verifies instrument stays
// silent for a request that finishes under slowRequestThreshold, so a
// user's ordinary session never accumulates log noise.
func TestServerInstrument_FastRequestNeverLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		s := New(rpc.NewServer(), Options{Logger: log.New(&buf, "", 0)})

		h := s.instrument("textDocument/hover", func(ctx context.Context, _ json.RawMessage) (any, error) {
			phaseTimerFrom(ctx).enter("engine.Get")
			return nil, nil
		})
		if _, err := h(context.Background(), nil); err != nil {
			t.Fatalf("instrument-wrapped handler returned error: %v", err)
		}

		if got := buf.String(); got != "" {
			t.Errorf("instrument logged for a fast request: %q", got)
		}
	})
}
