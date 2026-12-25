// Command goplsbench measures LSP servers on one corpus and compares them,
// by default golance against gopls.
//
// Every server runs the same seeded scenario, one server at a time, each with
// its own home directory, so the user's gopls and golance caches are never
// touched. The corpus is only read; edits are sent as didChange. With -check
// it exits 1 when the candidate is worse than the baseline beyond the
// tolerances, and with -compare it reads saved results instead of measuring.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	modeCold = "cold"
	modeWarm = "warm"

	gopls   = "gopls"
	golance = "golance"

	exitOK     = 0
	exitWorse  = 1
	exitFailed = 2
)

var (
	errUsage  = errors.New("goplsbench: invalid usage")
	validName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

type options struct {
	corpus              string
	servers             []serverSpec
	baseline, candidate string
	modes               []string
	pick                pickOptions
	run                 runConfig
	out                 string
	keep                bool
	compare             bool
	check               bool
	thresholds          Thresholds
	show                int
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, files, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	var report *Report
	if err == nil {
		if opts.compare {
			report, err = loadReports(files)
		} else {
			report, err = measure(ctx, opts, stderr)
		}
	}
	if err == nil {
		err = printReport(stdout, report, opts.baseline, opts.candidate, opts.show)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFailed
	}
	return verdict(opts, report, stdout, stderr)
}

// verdict applies -check, and otherwise fails only for a run that did not finish.
func verdict(opts *options, report *Report, stdout, stderr io.Writer) int {
	if !opts.check {
		if unfinished(report) {
			return exitFailed
		}
		return exitOK
	}
	violations, err := checkReport(report, opts.baseline, opts.candidate, opts.thresholds)
	p := &printer{w: stdout}
	for _, v := range violations {
		p.printf("WORSE %s\n", v)
	}
	if err = errors.Join(err, p.err); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFailed
	}
	if len(violations) > 0 {
		p.printf("check failed: %s is worse than %s on %d metrics\n", opts.candidate, opts.baseline, len(violations))
		return exitWorse
	}
	p.printf("check passed: %s is within tolerance of %s\n", opts.candidate, opts.baseline)
	return exitOK
}

func parseFlags(args []string, stderr io.Writer) (*options, []string, error) {
	o := &options{}
	fs := flag.NewFlagSet("goplsbench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.corpus, "corpus", "", "module or go.work directory to query (required unless -compare)")
	fs.Func("server", `server as name=command, repeatable (default "gopls=gopls" and "golance=golance")`, func(v string) error {
		spec, err := parseServer(v)
		o.servers = append(o.servers, spec)
		return err
	})
	fs.StringVar(&o.baseline, "baseline", gopls, "server the candidate is compared with")
	fs.StringVar(&o.candidate, "candidate", golance, "server under judgment")
	modeList := fs.String("modes", modeCold+","+modeWarm, "comma-separated: cold (empty home) and warm (home kept from earlier runs)")
	fs.IntVar(&o.pick.positions, "positions", 40, "identifiers to query")
	fs.IntVar(&o.pick.perPackage, "per-package", 5, "identifiers taken from each package")
	fs.Uint64Var(&o.pick.seed, "seed", 1, "seed of the position choice")
	fs.DurationVar(&o.run.request, "timeout", 15*time.Second, "bound of one request or diagnostics wait")
	fs.DurationVar(&o.run.startup, "startup-timeout", time.Minute, "bound of initialize and of the first answers")
	fs.DurationVar(&o.run.budget, "run-timeout", 5*time.Minute, "bound of one server in one mode")
	fs.DurationVar(&o.run.settle, "settle", time.Minute, "bound of the wait for background work before shutdown")
	settings := fs.String("settings", `{"semanticTokens":true}`, "server settings as JSON, sent to every server")
	fs.StringVar(&o.run.work, "work", "", "directory for server homes and logs, kept afterwards (default: a temporary one)")
	fs.BoolVar(&o.keep, "keep", false, "keep the temporary work directory")
	fs.IntVar(&o.run.rounds, "repeat", 0, "after the scenario, send each kind of request this often, one kind at a time")
	fs.Func("only", "regexp of the kinds -repeat sends", func(v string) error {
		re, err := regexp.Compile(v)
		o.run.only = re
		return err
	})
	fs.StringVar(&o.run.dump, "dump", "", "write the results of the -repeat requests to this directory")
	fs.StringVar(&o.out, "out", "", "write the results as JSON to this file")
	fs.BoolVar(&o.compare, "compare", false, "report on the results files given as arguments instead of measuring")
	fs.BoolVar(&o.check, "check", false, "exit 1 if the candidate is worse than the baseline on any metric")
	fs.Float64Var(&o.thresholds.Latency, "tolerance", 0.2, "allowed relative latency excess")
	fs.Float64Var(&o.thresholds.SlackMS, "slack-ms", 5, "allowed absolute latency excess, on top of -tolerance")
	fs.Float64Var(&o.thresholds.Memory, "rss-tolerance", 0.2, "allowed relative memory excess")
	fs.Float64Var(&o.thresholds.SlackMB, "rss-slack-mb", 50, "allowed absolute memory excess, on top of -rss-tolerance")
	fs.Float64Var(&o.thresholds.Correctness, "correctness-tolerance", 0, "allowed share of answers differing from the baseline")
	fs.IntVar(&o.show, "show", 5, "differing positions listed per method")
	if err := fs.Parse(args); err != nil {
		return o, nil, err
	}
	o.run.settings = json.RawMessage(*settings)
	o.modes = strings.Split(*modeList, ",")
	err := o.validate(fs.Args())
	return o, fs.Args(), err
}

func (o *options) validate(files []string) error {
	if o.compare {
		if len(files) == 0 {
			return fmt.Errorf("%w: -compare needs results files", errUsage)
		}
		return nil
	}
	switch {
	case len(files) > 0:
		return fmt.Errorf("%w: unexpected arguments %v", errUsage, files)
	case o.corpus == "":
		return fmt.Errorf("%w: -corpus is required", errUsage)
	case o.pick.positions < 1 || o.pick.perPackage < 1:
		return fmt.Errorf("%w: -positions and -per-package must be positive", errUsage)
	case !json.Valid(o.run.settings):
		return fmt.Errorf("%w: -settings is not JSON", errUsage)
	case o.modes[0] == modeWarm && o.run.work == "":
		return fmt.Errorf("%w: warm needs cold before it, or a -work directory left by an earlier run", errUsage)
	}
	for _, m := range o.modes {
		if m != modeCold && m != modeWarm {
			return fmt.Errorf("%w: unknown mode %q", errUsage, m)
		}
	}
	seen := map[string]bool{}
	for i := range o.servers {
		if seen[o.servers[i].name] {
			return fmt.Errorf("%w: server %q given twice", errUsage, o.servers[i].name)
		}
		seen[o.servers[i].name] = true
	}
	return nil
}

// parseServer parses name=command. The command is split at spaces.
func parseServer(v string) (serverSpec, error) {
	name, command, _ := strings.Cut(v, "=")
	fields := strings.Fields(command)
	if !validName.MatchString(name) || len(fields) == 0 {
		return serverSpec{}, fmt.Errorf("%w: -server wants name=command, got %q", errUsage, v)
	}
	return serverSpec{name: name, path: fields[0], args: fields[1:]}, nil
}

// measure runs every server in every mode, strictly one after another.
func measure(ctx context.Context, opts *options, stderr io.Writer) (report *Report, err error) {
	cfg := opts.run
	cfg.log = stderr
	specs, err := resolveServers(opts.servers)
	if err != nil {
		return nil, err
	}
	plan, err := prepare(ctx, &cfg, opts)
	if err != nil {
		return nil, err
	}
	temporary := cfg.work == ""
	if cfg.work, err = workDir(cfg.work); err != nil {
		return nil, err
	}
	report = &Report{
		Schema: schemaVersion, Corpus: cfg.root, Seed: opts.pick.seed,
		Date: time.Now().UTC().Format(time.RFC3339), GoVersion: cfg.env.GOVERSION, Plan: *plan,
	}
	defer func() {
		// Logs are what explains a failed run, so they outlive one.
		if temporary && !opts.keep && err == nil && !unfinished(report) {
			err = os.RemoveAll(cfg.work)
			return
		}
		_, _ = fmt.Fprintf(stderr, "server homes and logs are in %s\n", cfg.work)
	}()
	return report, runAll(ctx, &cfg, specs, opts, report)
}

// prepare reads the corpus and chooses what to query.
func prepare(ctx context.Context, cfg *runConfig, opts *options) (*Plan, error) {
	root, err := filepath.Abs(opts.corpus)
	if err != nil {
		return nil, fmt.Errorf("goplsbench: %w", err)
	}
	cfg.root = resolvePath(root)
	if cfg.env, err = readGoEnv(ctx, cfg.root); err != nil {
		return nil, err
	}
	modules, err := moduleDirs(ctx, cfg.root)
	if err != nil {
		return nil, err
	}
	plan, err := pickPlan(cfg.root, modules, opts.pick)
	if err != nil {
		return nil, err
	}
	cfg.plan = &plan
	return &plan, nil
}

// workDir returns dir made absolute, or a new temporary directory for "".
func workDir(dir string) (string, error) {
	var err error
	if dir == "" {
		dir, err = os.MkdirTemp("", "goplsbench-*")
	} else {
		dir, err = filepath.Abs(dir)
	}
	if err != nil {
		return "", fmt.Errorf("goplsbench: %w", err)
	}
	return dir, nil
}

func runAll(ctx context.Context, cfg *runConfig, specs []serverSpec, opts *options, report *Report) error {
	for _, mode := range opts.modes {
		for i := range specs {
			r, err := runServer(ctx, cfg, &specs[i], mode)
			if err != nil {
				return err
			}
			report.Runs = append(report.Runs, r)
			if opts.out != "" {
				// Saved after every run, so an interrupted benchmark keeps what it measured.
				if err := writeReport(opts.out, report); err != nil {
					return err
				}
			}
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
		}
	}
	return nil
}

// unfinished reports whether any run of the report did not finish.
func unfinished(report *Report) bool {
	return slices.ContainsFunc(report.Runs, func(r Run) bool { return r.Failure != "" })
}

// resolveServers makes every server path absolute, since servers run inside
// the corpus.
func resolveServers(specs []serverSpec) ([]serverSpec, error) {
	if len(specs) == 0 {
		specs = []serverSpec{{name: gopls, path: gopls}, {name: golance, path: golance}}
	}
	out := slices.Clone(specs)
	for i := range out {
		path, err := exec.LookPath(out[i].path)
		if err == nil {
			path, err = filepath.Abs(path)
		}
		if err != nil {
			return nil, fmt.Errorf("goplsbench: server %s: %w", out[i].name, err)
		}
		out[i].path = path
	}
	return out, nil
}
