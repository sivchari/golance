package main

import (
	"math"
	"slices"
	"strings"
	"time"
)

// schemaVersion identifies the layout of the JSON results.
const schemaVersion = 1

// Names of the latency series of a run. The request methods are also the
// method names of the recorded answers.
const (
	sInitialize = "initialize"
	sFirstHover = "first_hover"
	sFirstDiag  = "first_diagnostics"
	sFirstRefs  = "first_references"
	// sFirstClear is the time until the startup error disappears after its removal.
	sFirstClear = "first_edit_clear"

	mHover           = "hover"
	mDefinition      = "definition"
	mReferences      = "references"
	mImplementation  = "implementation"
	mHighlight       = "highlight"
	mCompletion      = "completion"
	mWorkspaceSymbol = "workspace_symbol"
	mDocumentSymbol  = "document_symbol"
	mSemantic        = "semantic_tokens"
	mCodeAction      = "code_action"

	// sEditDiag is the time until the edited file shows the error an edit
	// makes, and sEditPackage until another file of its package does, which
	// takes a check of the whole package.
	sEditDiag    = "edit_diagnostics"
	sEditPackage = "edit_package_diagnostics"
	sEditClear   = "edit_clear"
	// sComplTyped is completion of a declaration the preceding edit added, and
	// sComplKey completion after a keystroke inside a function body. Neither
	// waits for diagnostics.
	sComplTyped = "completion_after_edit"
	sComplKey   = "completion_after_keystroke"

	// firstPrefix marks the series of requests that were the first in their package.
	firstPrefix = "first/"
	// sFirstInPackage merges every series with firstPrefix.
	sFirstInPackage = "first_in_package"

	// aFinalRefs is the answer to the startup references query repeated at the end.
	aFinalRefs = "final_references"
)

// Series holds the latencies of one kind of request.
//
// Requests that timed out or failed are counted and are not samples.
type Series struct {
	Samples  []float64 `json:"samples,omitempty"`
	Timeouts int       `json:"timeouts,omitempty"`
	Errors   int       `json:"errors,omitempty"`
}

func (s *Series) add(o outcome, d time.Duration) {
	switch o {
	case outcomeOK:
		s.Samples = append(s.Samples, milliseconds(d))
	case outcomeTimeout:
		s.Timeouts++
	case outcomeError:
		s.Errors++
	}
}

func milliseconds(d time.Duration) float64 {
	return math.Round(float64(d)/float64(time.Millisecond)*1000) / 1000
}

// percentile returns the nearest-rank q-quantile of samples, for q in (0, 1].
// It returns 0 for no samples.
func percentile(samples []float64, q float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(samples))
	// The epsilon keeps q*n from rounding up past an exact rank.
	i := int(math.Ceil(q*float64(len(sorted))-1e-9)) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

// Answer is what a server returned for one request, reduced to what servers
// are compared by.
type Answer struct {
	// Pos indexes Plan.Positions; -1 stands for the startup position.
	Pos     int     `json:"pos"`
	Method  string  `json:"method"`
	Outcome outcome `json:"outcome"`
	Error   string  `json:"error,omitempty"`
	// Locations are sorted and unique.
	Locations []string `json:"locations,omitempty"`
	// Present reports a non-empty hover, or that completion after an edit
	// offered the function that the edit declared.
	Present bool `json:"present,omitempty"`
	// Rank is the zero-based rank of the real identifier among the completion
	// items, or -1 if it was not offered.
	Rank int `json:"rank,omitempty"`
	// Count is the number of items of a list result.
	Count int `json:"count,omitempty"`
}

// Memory is the resident memory of a server and its children, in MiB.
type Memory struct {
	Ready float64 `json:"ready_mb"`
	End   float64 `json:"end_mb"`
	Peak  float64 `json:"peak_mb"`
}

// Run is the measurement of one server in one mode.
type Run struct {
	Server  string `json:"server"`
	Mode    string `json:"mode"`
	Command string `json:"command"`
	Version string `json:"version,omitempty"`
	// Failure says why the run did not finish; it is empty for a complete run.
	Failure string             `json:"failure,omitempty"`
	Series  map[string]*Series `json:"series"`
	Memory  Memory             `json:"memory"`
	// Unsettled reports that background work was still running when the
	// server was shut down.
	Unsettled bool `json:"unsettled,omitempty"`
	// Costs are what the repeated requests of each group cost.
	Costs   map[string]Cost `json:"costs,omitempty"`
	Answers []Answer        `json:"answers,omitempty"`
	Seconds float64         `json:"seconds"`
}

func (r *Run) series(name string) *Series {
	if r.Series == nil {
		r.Series = map[string]*Series{}
	}
	s := r.Series[name]
	if s == nil {
		s = &Series{}
		r.Series[name] = s
	}
	return s
}

// lookup returns the named series, or nil if the run never measured it.
// sFirstInPackage is the merge of every series of first requests.
func (r *Run) lookup(name string) *Series {
	if name != sFirstInPackage {
		return r.Series[name]
	}
	var merged *Series
	for key, s := range r.Series {
		if !strings.HasPrefix(key, firstPrefix) {
			continue
		}
		if merged == nil {
			merged = &Series{}
		}
		merged.Samples = append(merged.Samples, s.Samples...)
		merged.Timeouts += s.Timeouts
		merged.Errors += s.Errors
	}
	return merged
}

// Report is the content of a results file.
type Report struct {
	Schema    int    `json:"schema"`
	Corpus    string `json:"corpus"`
	Seed      uint64 `json:"seed"`
	Date      string `json:"date"`
	GoVersion string `json:"go_version"`
	Plan      Plan   `json:"plan"`
	Runs      []Run  `json:"runs"`
}
