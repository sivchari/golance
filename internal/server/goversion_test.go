package server

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

func TestNewerGo_Warning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, built, project string
		want                 bool
	}{
		{name: "newer language version", built: "go1.26.12", project: "go1.27.4", want: true},
		{name: "newer patch release only", built: "go1.27.4", project: "go1.27.5"},
		{name: "older project", built: "go1.27.4", project: "go1.24.0"},
		{name: "release candidate of the next version", built: "go1.26.0", project: "go1.27rc1", want: true},
		{name: "development binary", built: "go1.28-devel_8b66a5f510 Fri Dec 11", project: "go1.27.4"},
		{name: "development toolchain", built: "go1.27.4", project: "go1.28-devel_8b66a5f510 Fri Dec 11", want: true},
		{name: "experiment suffix", built: "go1.27.4 X:jsonv2", project: "go1.27.4"},
		{name: "unknown project version", built: "go1.27.4", project: ""},
		{name: "unknown binary version", built: "devel +abc", project: "go1.27.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := newerGoWarning(tc.built, tc.project)
			if (got != "") != tc.want {
				t.Fatalf("newerGoWarning(%q, %q) = %q, want a warning: %t", tc.built, tc.project, got, tc.want)
			}
			if tc.want && (!strings.Contains(got, "go1.26") && !strings.Contains(got, "go1.27")) {
				t.Errorf("warning does not name the versions: %q", got)
			}
		})
	}
}

// awaitMessages waits for the server's background check to show want
// messages.
func awaitMessages(t *testing.T, s *Server, log *publishLog, want int) []string {
	t.Helper()
	deadline := time.Now().Add(publishWait)
	for time.Now().Before(deadline) {
		if s.goVersionChecked() && len(log.messages()) >= want {
			break
		}
		<-time.After(10 * time.Millisecond)
	}
	return log.messages()
}

// newServingServer returns a server whose connection stays open for the
// test, so that its background tasks run.
func newServingServer(t *testing.T) (*Server, *publishLog) {
	t.Helper()
	log := &publishLog{changed: make(chan struct{}, 1)}
	pr, pw := io.Pipe()
	rpcServer := rpc.NewServer(rpc.WithLogger(newTestLogger(t)))
	done := make(chan struct{})
	go func() {
		_ = rpcServer.Serve(context.Background(), pr, log)
		close(done)
	}()
	t.Cleanup(func() {
		if err := pw.Close(); err != nil {
			t.Errorf("close pipe writer: %v", err)
		}
		<-done
	})
	s := New(rpcServer, Options{Logger: newTestLogger(t)})
	stopWorkspaceEngineOnCleanup(t, s)
	return s, log
}

func TestSetWorkspace_WarnsOnceAboutNewerGo(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	writeTempFile(t, root, "go.mod", "module example.com/m\n\ngo 1.26\n")
	writeTempFile(t, root, "a.go", "package m\n")
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}

	s, log := newServingServer(t)
	s.setWorkspace(root, snap)
	if got := awaitMessages(t, s, log, 0); len(got) != 0 {
		t.Fatalf("messages for a current binary = %q, want none", got)
	}

	s.newerGo.reset("go1.20")
	s.setWorkspace(root, snap)
	s.setWorkspace(root, snap)
	got := awaitMessages(t, s, log, 1)
	if len(got) != 1 || !strings.Contains(got[0], "go1.20") {
		t.Fatalf("messages = %q, want exactly one naming go1.20", got)
	}
}
