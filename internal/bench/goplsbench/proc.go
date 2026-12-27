package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// rssInterval is how often the resident memory of a running server is sampled.
const rssInterval = 250 * time.Millisecond

// procRow is one line of the process table.
type procRow struct {
	pid, ppid, pgid int
	rssKB           int64
}

// parseProcTable parses the output of `ps -A -o pid=,ppid=,pgid=,rss=`.
func parseProcTable(out []byte) []procRow {
	var rows []procRow
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 4 {
			continue
		}
		var n [4]int64
		ok := true
		for i := range f {
			v, err := strconv.ParseInt(f[i], 10, 64)
			ok = ok && err == nil
			n[i] = v
		}
		if ok {
			rows = append(rows, procRow{pid: int(n[0]), ppid: int(n[1]), pgid: int(n[2]), rssKB: n[3]})
		}
	}
	return rows
}

// processTree sums the resident memory of root, its descendants and the
// members of its process group, and counts the processes other than root.
//
// The process group covers children that were re-parented after their parent
// exited.
func processTree(rows []procRow, root int) (rssKB int64, children int) {
	in := treeMembers(rows, root)
	for _, r := range rows {
		if !in[r.pid] {
			continue
		}
		rssKB += r.rssKB
		if r.pid != root {
			children++
		}
	}
	return rssKB, children
}

// treeMembers returns root, its descendants and the members of its process
// group.
func treeMembers(rows []procRow, root int) map[int]bool {
	in := map[int]bool{root: true}
	for _, r := range rows {
		if r.pgid == root {
			in[r.pid] = true
		}
	}
	for grew := true; grew; {
		grew = false
		for _, r := range rows {
			if in[r.ppid] && !in[r.pid] {
				in[r.pid] = true
				grew = true
			}
		}
	}
	return in
}

// treeCPU returns the processor seconds used by root, its descendants and the
// members of its process group.
func treeCPU(ctx context.Context, root int) (float64, error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=,time=").Output()
	if err != nil {
		return 0, fmt.Errorf("goplsbench: list processes: %w", err)
	}
	var (
		rows  []procRow
		spent = map[int]float64{}
	)
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) != 4 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		pgid, err3 := strconv.Atoi(f[2])
		seconds, err4 := parseCPUTime(f[3])
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			continue
		}
		rows = append(rows, procRow{pid: pid, ppid: ppid, pgid: pgid})
		spent[pid] = seconds
	}
	total := 0.0
	for pid := range treeMembers(rows, root) {
		total += spent[pid]
	}
	return total, nil
}

// parseCPUTime parses the time column of ps, [hours:]minutes:seconds.
func parseCPUTime(s string) (float64, error) {
	total := 0.0
	for part := range strings.SplitSeq(s, ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, fmt.Errorf("goplsbench: parse CPU time %q: %w", s, err)
		}
		total = total*60 + v
	}
	return total, nil
}

// sampleTree reads the process table and measures the tree under root.
func sampleTree(ctx context.Context, root int) (rssMB float64, children int, err error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=,rss=").Output()
	if err != nil {
		return 0, 0, fmt.Errorf("goplsbench: list processes: %w", err)
	}
	kb, children := processTree(parseProcTable(out), root)
	return float64(kb) / 1024, children, nil
}

// rssSampler tracks the peak resident memory of a process tree.
type rssSampler struct {
	pid    int
	cancel context.CancelFunc
	done   chan struct{}

	mu   sync.Mutex
	peak float64
}

func startSampler(pid int) *rssSampler {
	ctx, cancel := context.WithCancel(context.Background())
	s := &rssSampler{pid: pid, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		t := time.NewTicker(rssInterval)
		defer t.Stop()
		for {
			s.now(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return s
}

// now samples the tree, records the peak and returns the current value in MiB.
func (s *rssSampler) now(ctx context.Context) (rssMB float64, children int) {
	rssMB, children, err := sampleTree(ctx, s.pid)
	if err != nil {
		return 0, 0
	}
	s.mu.Lock()
	s.peak = max(s.peak, rssMB)
	s.mu.Unlock()
	return rssMB, children
}

// stop ends sampling and returns the peak in MiB.
func (s *rssSampler) stop() float64 {
	s.cancel()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}
