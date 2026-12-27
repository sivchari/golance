//go:build linux || darwin

package golance_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// clientDeathInitializeID is the JSON-RPC id of the held session's initialize
// request, so drainClientDeathStdout can recognize its response among
// golance's other stdout traffic.
const clientDeathInitializeID = `"1"`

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
	home   string    // golance's HOME, which also holds its log
}

// TestE2E_ShutdownLeavesNoProcess ends golance, in each way a session ends,
// while a go command with a child of its own hangs under it, and checks that
// golance exits promptly and leaves none of them running: a process left over
// goes on writing after the client has ended. stdin stays open when the client
// process is gone, as it does while a child of a dead editor holds its end.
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
				if !ending.ownClient {
					return
				}
				// cmd/golance's forced exit fires within awaitExit's budget too,
				// so only the log tells it from a shutdown.
				log := stderrLogContent(t, s.home)
				if !strings.Contains(log, "is gone; shutting down") || strings.Contains(log, "forcing exit") {
					t.Errorf("golance did not shut down on its own once its client was gone:\n%s", log)
				}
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

	fakeHome := t.TempDir()
	s := &shutdownSession{home: fakeHome}
	clientPID := os.Getpid()
	if ownClient {
		s.client = exec.Command("sleep", "300")
		if err := s.client.Start(); err != nil {
			t.Fatalf("start client process: %v", err)
		}
		t.Cleanup(func() { _ = s.client.Process.Kill(); _ = s.client.Wait() })
		clientPID = s.client.Process.Pid
	}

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

// clientDeathPID converts pid (an OS process id, always non-negative) to
// the int32 initialize's processId field requires. The bound check is the
// in-range edge gosec's G115 needs to see for the int -> int32 narrowing.
func clientDeathPID(t *testing.T, pid int) int32 {
	t.Helper()
	if pid >= 0 && pid <= math.MaxInt32 {
		return int32(pid)
	}
	t.Fatalf("pid %d out of int32 range", pid)
	return 0
}

// performClientDeathInitialize builds and sends an initialize request
// naming pid as initialize's processId, then blocks until golance answers
// it (or e2eRequestBudget elapses). handleInitialize starts
// watchClientProcess synchronously before that response is sent (see its
// own doc), so once this returns, golance is guaranteed to already be
// watching pid.
func performClientDeathInitialize(t *testing.T, stdin io.Writer, stdout io.Reader, root string, pid int32) {
	t.Helper()

	initDone := make(chan error, 1)
	go drainClientDeathStdout(bufio.NewReaderSize(stdout, 1<<20), initDone)

	params := &protocol.InitializeParams{
		ProcessID: &pid,
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: protocol.NewNullable([]protocol.WorkspaceFolder{
				{URI: uri.File(root), Name: filepath.Base(root)},
			}),
		},
	}
	b, err := protocol.Marshal(params)
	if err != nil {
		t.Fatalf("marshal initialize params: %v", err)
	}
	raw, err := json.Marshal(message{JSONRPC: jsonrpcVersion, ID: json.RawMessage(clientDeathInitializeID), Method: protocol.MethodInitialize, Params: b})
	if err != nil {
		t.Fatalf("marshal initialize request: %v", err)
	}
	if err := newFrameWriter(stdin).write(raw); err != nil {
		t.Fatalf("write initialize request: %v", err)
	}

	select {
	case err := <-initDone:
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}
	case <-time.After(e2eRequestBudget):
		t.Fatalf("golance did not respond to initialize within %s", e2eRequestBudget)
	}
}

// drainClientDeathStdout reads and discards every frame from r (golance's
// stdout) for the life of the process, reporting on done exactly once: the
// initialize response's error (nil on success) once clientDeathInitializeID
// arrives, or the read error if golance exits before ever answering it.
func drainClientDeathStdout(r *bufio.Reader, done chan<- error) {
	reported := false
	for {
		raw, err := readFrame(r)
		if err != nil {
			if !reported {
				done <- err
			}
			return
		}
		if reported {
			continue
		}
		var m message
		if json.Unmarshal(raw, &m) != nil || string(m.ID) != clientDeathInitializeID {
			continue
		}
		reported = true
		if len(m.Error) > 0 {
			done <- fmt.Errorf("initialize error: %s", m.Error)
			continue
		}
		done <- nil
	}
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
