package langfeat_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// compileErrorsOf compiles every package of the module at root, test files
// included, and returns what the compiler reported, or "" if all of it
// compiles. Nothing is linked or run.
func compileErrorsOf(t *testing.T, root string) string {
	t.Helper()
	cmd := exec.Command("go", "list", "-export", "-test", "./...")
	cmd.Dir = root
	// Standard output lists the packages, built or not.
	var diagnostics strings.Builder
	cmd.Stderr = &diagnostics
	if err := cmd.Run(); err != nil {
		return err.Error() + "\n" + diagnostics.String()
	}
	return ""
}

// buildBatch compiles the modules of many cases with one invocation of the go
// command, each as a directory of one module, so that a failure names its
// case. It compiles in a subprocess, which unlike loading packages here runs
// without the race detector and reuses the build cache for dependencies.
type buildBatch struct {
	mu   sync.Mutex
	root string
	// labels[i] names what directory c<i> holds.
	labels []string
}

const (
	caseModule  = "example.com/m"
	batchModule = "example.com/batch"
)

func newBuildBatch(t *testing.T) *buildBatch {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	writeFile(t, filepath.Join(root, "go.mod"), "module "+batchModule+"\n\ngo 1.26\n")
	return &buildBatch{root: root}
}

// add snapshots the module at root as it is now, to be compiled by failures.
// A module that cannot become part of another, for having its own go.mod
// contents, is compiled at once.
func (b *buildBatch) add(t *testing.T, label, root string) {
	t.Helper()
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	if string(mod) != "module "+caseModule+"\n\ngo 1.26\n" {
		if errs := compileErrorsOf(t, root); errs != "" {
			t.Errorf("%s does not build:\n%s", label, errs)
		}
		return
	}

	b.mu.Lock()
	dir := "c" + strconv.Itoa(len(b.labels))
	b.labels = append(b.labels, label)
	b.mu.Unlock()

	rename := strings.NewReplacer(`"`+caseModule+`/`, `"`+batchModule+"/"+dir+"/", `"`+caseModule+`"`, `"`+batchModule+"/"+dir+`"`)
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		content, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // the test reads back its own temporary files
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		writeFile(t, filepath.Join(b.root, dir, rel), rename.Replace(string(content)))
		return nil
	})
	if err != nil {
		t.Fatalf("copy %s: %v", root, err)
	}
}

// failures compiles what was added and returns, per label that does not
// build, the compiler's report. A report naming no case is returned under "".
func (b *buildBatch) failures(t *testing.T) map[string]string {
	t.Helper()
	if len(b.labels) == 0 {
		return nil
	}
	report := compileErrorsOf(t, b.root)
	if report == "" {
		return nil
	}
	// The compiler names a file by its path, or relative to where it ran.
	inCase := regexp.MustCompile(`(?:` + regexp.QuoteMeta(b.root) + `/|\./|` + batchModule + `/|^)c(\d+)[/\]\s:]`)
	out := map[string]string{}
	for line := range strings.SplitSeq(report, "\n") {
		if m := inCase.FindStringSubmatch(line); m != nil {
			i, err := strconv.Atoi(m[1])
			if err == nil && i < len(b.labels) {
				out[b.labels[i]] += line + "\n"
			}
		}
	}
	if len(out) == 0 {
		out[""] = report
	}
	return out
}

// check fails t for every module that does not build.
func (b *buildBatch) check(t *testing.T) {
	t.Helper()
	failed := b.failures(t)
	for label, report := range failed {
		i := slices.Index(b.labels, label)
		var source string
		if i >= 0 {
			source = dumpModule(filepath.Join(b.root, "c"+strconv.Itoa(i)))
		}
		t.Errorf("%s does not build:\n%s%s", label, report, source)
	}
}

func dumpModule(root string) string {
	var b strings.Builder
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".go") {
			content, _ := os.ReadFile(filepath.Clean(path)) //nolint:gosec // the test reads back its own temporary files
			b.WriteString("== " + path + "\n" + string(content))
		}
		return nil
	})
	return b.String()
}

// TestBuildBatch_ReportsEveryBrokenCase proves the compile check the action
// tests rely on still catches what it has to.
func TestBuildBatch_ReportsEveryBrokenCase(t *testing.T) {
	modules := map[string]map[string]string{
		"good": {
			"p/p.go":      "package p\n\nfunc F() {}\n",
			"q/q.go":      "package q\n\nimport \"example.com/m/p\"\n\nfunc G() { p.F() }\n",
			"q/q_test.go": "package q_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/q\"\n)\n\nfunc TestG(*testing.T) { q.G() }\n",
		},
		"broken source":        {"p/p.go": "package p\n\nfunc F() { x := 1 }\n"},
		"unused import":        {"p/p.go": "package p\n\nimport \"fmt\"\n"},
		"broken test file":     {"p/p.go": "package p\n", "p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestF(*testing.T) { gone() }\n"},
		"broken external test": {"p/p.go": "package p\n", "p/x_test.go": "package p_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/p\"\n)\n\nfunc TestF(*testing.T) { p.Gone() }\n"},
		"broken importer":      {"p/p.go": "package p\n\nfunc F(int) {}\n", "q/q.go": "package q\n\nimport \"example.com/m/p\"\n\nfunc G() { p.F() }\n"},
		"parse error":          {"p/p.go": "package p\n\nfunc {\n"},
	}
	batch := newBuildBatch(t)
	for name, files := range modules {
		batch.add(t, name, writeModule(t, files))
	}

	failed := batch.failures(t)
	for name := range modules {
		if _, got := failed[name]; got != (name != "good") {
			t.Errorf("%s reported broken = %v; report:\n%s", name, got, failed[name])
		}
	}
	if report, ok := failed[""]; ok {
		t.Errorf("unattributed report:\n%s", report)
	}
}
