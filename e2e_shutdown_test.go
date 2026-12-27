//go:build linux || darwin

package golance_test

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.lsp.dev/protocol"
)

// shutdownExitBudget bounds how long golance may take to exit once its
// session is over. It should take under a second; the rest is margin for CI,
// far below the 30s an exit waiting on a go command would take.
const shutdownExitBudget = 5 * time.Second

// What the fake go command of testdata/shutdown holds.
const (
	holdServerGoList = "server"
	holdIndexerGo    = "indexer"
)

// shutdownSession is a golance process with a go command held under it.
type shutdownSession struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	client *exec.Cmd // the process initialize names as the client, if any
}

// TestE2E_ShutdownLeavesNoProcess ends golance, in each way a session ends,
// while a go command with a child of its own hangs under it, and checks that
// golance exits promptly and leaves none of them running: a process left over
// goes on writing after the client has ended.
func TestE2E_ShutdownLeavesNoProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("-short set; skipping e2e")
	}
	bin := buildGolanceBinary(t)

	endings := []struct {
		name string
		// ownClient gives golance a client process of its own to watch.
		ownClient bool
		end       func(t *testing.T, s *shutdownSession)
	}{
		{name: "exit", end: func(t *testing.T, s *shutdownSession) {
			t.Helper()
			sendShutdownAndExit(t, s.stdin)
		}},
		{name: "stdin closed", end: func(t *testing.T, s *shutdownSession) {
			t.Helper()
			// A client that dies closes both ends.
			_ = s.stdout.Close()
			if err := s.stdin.Close(); err != nil {
				t.Fatalf("close stdin: %v", err)
			}
		}},
		{name: "client process gone", ownClient: true, end: func(t *testing.T, s *shutdownSession) {
			t.Helper()
			if err := s.client.Process.Kill(); err != nil {
				t.Fatalf("kill client: %v", err)
			}
			_ = s.client.Wait()
		}},
		{name: "SIGTERM", end: func(t *testing.T, s *shutdownSession) {
			t.Helper()
			if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("signal golance: %v", err)
			}
		}},
	}
	for _, hold := range []string{holdServerGoList, holdIndexerGo} {
		for _, ending := range endings {
			t.Run(hold+"/"+ending.name, func(t *testing.T) {
				s, pids := startHeldSession(t, bin, hold, ending.ownClient)
				ending.end(t, s)
				awaitExit(t, s.cmd)
				awaitGone(t, pids)
			})
		}
	}

	// A killed server ends nothing itself: the indexer sees its pipe end.
	t.Run("indexer/server killed", func(t *testing.T) {
		s, pids := startHeldSession(t, bin, holdIndexerGo, false)
		if err := s.cmd.Process.Kill(); err != nil {
			t.Fatalf("kill golance: %v", err)
		}
		awaitExit(t, s.cmd)
		awaitGone(t, pids)
	})
}

// startHeldSession starts golance, initializes it, and waits until the go
// command hold names hangs under it. It returns the session and the pids that
// must be gone once it ends.
func startHeldSession(t *testing.T, bin, hold string, ownClient bool) (*shutdownSession, []int) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	writeE2EFile(t, root, "go.mod", "module example.com/shutdown\n\ngo 1.23\n")
	writeE2EFile(t, root, "main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println() }\n")

	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("look up go: %v", err)
	}
	fakeGo, err := filepath.Abs(filepath.Join("testdata", "shutdown"))
	if err != nil {
		t.Fatalf("resolve the fake go directory: %v", err)
	}

	s := &shutdownSession{}
	clientPID := os.Getpid()
	if ownClient {
		s.client = exec.Command("sleep", "300")
		if err := s.client.Start(); err != nil {
			t.Fatalf("start client process: %v", err)
		}
		t.Cleanup(func() { _ = s.client.Process.Kill(); _ = s.client.Wait() })
		clientPID = s.client.Process.Pid
	}

	fakeHome := t.TempDir()
	pidFile := filepath.Join(fakeHome, "held")
	stderrPath := filepath.Join(fakeHome, "golance.stderr")
	stderrFile, err := os.Create(filepath.Clean(stderrPath))
	if err != nil {
		t.Fatalf("create stderr log: %v", err)
	}
	s.cmd = runGolance(bin)
	s.cmd.Dir = root
	s.cmd.Env = append(e2eEnv(t, fakeHome),
		"PATH="+fakeGo+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GOLANCE_TEST_HOLD="+hold,
		"GOLANCE_TEST_PIDS="+pidFile,
		"GOLANCE_TEST_REALGO="+realGo,
		"GOLANCE_CLIENT_WATCH_INTERVAL=100ms",
	)
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.cmd.Stderr = stderrFile
	if s.stdin, err = s.cmd.StdinPipe(); err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if s.stdout, err = s.cmd.StdoutPipe(); err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := s.cmd.Start(); err != nil {
		t.Fatalf("start golance: %v", err)
	}
	t.Cleanup(func() {
		killGroup(t, s.cmd)
		_ = stderrFile.Close()
		if t.Failed() {
			logFileContent(t, "golance stderr", stderrPath)
		}
	})

	performClientDeathInitialize(t, s.stdin, s.stdout, root, clientDeathPID(t, clientPID))
	sendMessage(t, s.stdin, &message{JSONRPC: jsonrpcVersion, Method: protocol.MethodInitialized, Params: json.RawMessage(`{}`)})

	pids := awaitHeld(t, pidFile)
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return s, pids
}

// awaitHeld waits for the fake go command to report that it hangs, and
// returns the pids it names.
func awaitHeld(t *testing.T, pidFile string) []int {
	t.Helper()
	deadline := time.After(e2eRequestBudget)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		b, err := os.ReadFile(filepath.Clean(pidFile))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read %s: %v", pidFile, err)
		}
		if line, _, whole := strings.Cut(string(b), "\n"); whole {
			var pids []int
			for _, field := range strings.Fields(line) {
				pid, err := strconv.Atoi(field)
				if err != nil {
					t.Fatalf("parse the pids in %q: %v", line, err)
				}
				pids = append(pids, pid)
			}
			return pids
		}
		select {
		case <-deadline:
			t.Fatalf("no go command was held within %s", e2eRequestBudget)
		case <-tick.C:
		}
	}
}

func sendMessage(t *testing.T, w io.Writer, m *message) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal %s: %v", m.Method, err)
	}
	if err := newFrameWriter(w).write(raw); err != nil {
		t.Fatalf("write %s: %v", m.Method, err)
	}
}

func sendShutdownAndExit(t *testing.T, w io.Writer) {
	t.Helper()
	sendMessage(t, w, &message{JSONRPC: jsonrpcVersion, ID: json.RawMessage(`"2"`), Method: protocol.MethodShutdown})
	sendMessage(t, w, &message{JSONRPC: jsonrpcVersion, Method: protocol.MethodExit})
}

// awaitExit fails t unless golance exits within shutdownExitBudget.
func awaitExit(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	select {
	case <-done:
		t.Logf("golance exited after %s", time.Since(start))
	case <-time.After(shutdownExitBudget):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("golance did not exit within %s", shutdownExitBudget)
	}
}

// awaitGone fails t unless every one of pids ends.
func awaitGone(t *testing.T, pids []int) {
	t.Helper()
	deadline := time.After(shutdownExitBudget)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for _, pid := range pids {
		for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			select {
			case <-deadline:
				t.Fatalf("process %d is still running after golance exited (of %v: go, its child, golance)", pid, pids)
			case <-tick.C:
			}
		}
	}
}
