package xref

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

// decodeFailureModule writes a module whose two types satisfy iface.Repo, so
// that asking which interfaces either of them implements decodes iface.
func decodeFailureModule(t *testing.T, module string) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module "+module+"\n\ngo 1.23\n")
	writeTestFile(t, dir, "iface/iface.go", `package iface

type Repo interface {
	Save() error
}
`)
	writeTestFile(t, dir, "impl/impl.go", `package impl

type Healthy struct{}

func (h Healthy) Save() error { return nil }

type Other struct{}

func (o Other) Save() error { return nil }
`)
	return dir
}

// TestResolveNamed_DecodeFailureLoggedOnce pins the field-report hardening
// in ReadExport/logDecodeFailureOnce: a package whose export data cannot
// be decoded fails the SAME way on every later query for as long as it
// stays unreindexed (see typecheck.ReadExport's doc for why r.cache
// serves the identical cached error instead of repeating the decode), and
// that must surface in the diagnostics log exactly once per package, not
// once per query -- otherwise a hot query path hitting the same broken
// package repeatedly would flood the log the same way the uncached decode
// itself used to repeat the ~1s cost on every call.
func TestResolveNamed_DecodeFailureLoggedOnce(t *testing.T) {
	dir := decodeFailureModule(t, "example.com/decodefaillog")
	r, snap, db, cas := newResolverAndStoreForDir(t, dir)
	corruptExportData(t, db, cas, "example.com/decodefaillog/iface")

	var logBuf bytes.Buffer
	r.SetLogger(log.New(&logBuf, "", 0))

	implFile := goFile(t, snap, "example.com/decodefaillog/impl", "impl.go")
	// The second type has a memo entry of its own, so its query reaches the
	// broken package again.
	for _, name := range []string{"Healthy", "Other", "Healthy"} {
		line, col := identOccurrence(t, implFile, name)
		locs, err := r.Implementation(context.Background(), implFile, line, col)
		if err != nil {
			t.Fatalf("Implementation(%s): %v", name, err)
		}
		if len(locs) != 1 {
			t.Fatalf("Implementation(%s) = %+v, want Repo, confirmed from the facts", name, locs)
		}
	}

	logged := logBuf.String()
	// Count LOG LINES, not substring occurrences: the wrapped error text
	// itself mentions the package path twice within a single
	// logDecodeFailureOnce call (once from ReadExport's own "decode export
	// data for %s" wrapper, once from gcimporter's inner "for path %s"), so
	// counting substrings would overcount even a single, correctly-deduped
	// log line.
	if got := countDecodeFailureLogLines(logged); got != 1 {
		t.Errorf("log has %d decode failure line(s) across 3 queries, want exactly 1 (deduped): log=%q", got, logged)
	}
	if got := r.cache.FailedLen(); got != 1 {
		t.Errorf("r.cache.FailedLen() = %d, want 1 (one negatively-cached package)", got)
	}
}

// TestResolveNamed_DecodeFailureLogResetsAfterInvalidate confirms
// Invalidate resets logDecodeFailureOnce's dedup state alongside
// r.cache's own negative-cache entry (see Invalidate's doc): a package
// that fails to decode, gets reindexed, and fails again must log again,
// not stay silent from the earlier dedup.
func TestResolveNamed_DecodeFailureLogResetsAfterInvalidate(t *testing.T) {
	dir := decodeFailureModule(t, "example.com/decodefailreset")
	r, snap, db, cas := newResolverAndStoreForDir(t, dir)
	corruptExportData(t, db, cas, "example.com/decodefailreset/iface")

	var logBuf bytes.Buffer
	r.SetLogger(log.New(&logBuf, "", 0))

	implFile := goFile(t, snap, "example.com/decodefailreset/impl", "impl.go")
	line, col := identOccurrence(t, implFile, "Healthy")

	if _, err := r.Implementation(context.Background(), implFile, line, col); err != nil {
		t.Fatalf("Implementation(Healthy) first call: %v", err)
	}
	if got := countDecodeFailureLogLines(logBuf.String()); got != 1 {
		t.Fatalf("logDecodeFailureOnce lines after first call = %d, want 1: log=%q", got, logBuf.String())
	}

	r.Invalidate([]string{"example.com/decodefailreset/iface"})
	if got := r.cache.FailedLen(); got != 0 {
		t.Fatalf("r.cache.FailedLen() after Invalidate = %d, want 0", got)
	}

	if _, err := r.Implementation(context.Background(), implFile, line, col); err != nil {
		t.Fatalf("Implementation(Healthy) second call: %v", err)
	}
	if got := countDecodeFailureLogLines(logBuf.String()); got != 2 {
		t.Errorf("logDecodeFailureOnce lines after Invalidate + second call = %d, want 2 (fresh failure logs again): log=%q", got, logBuf.String())
	}
}

// countDecodeFailureLogLines counts logDecodeFailureOnce's own log lines
// within s, by exact line prefix rather than substring search.
func countDecodeFailureLogLines(s string) int {
	const prefix = "xref: typecheck: decode export data for"
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}
