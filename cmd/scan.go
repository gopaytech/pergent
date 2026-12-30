package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gopaytech/pergent/internal/config"
	"github.com/gopaytech/pergent/internal/jsonschema"
	"github.com/gopaytech/pergent/internal/redact"
	"github.com/gopaytech/pergent/internal/result"
	"github.com/gopaytech/pergent/internal/runner"
	"github.com/gopaytech/pergent/internal/sarif"
	"github.com/gopaytech/pergent/internal/scan"
)

// scanDeps are the parts of `pergent scan` a test replaces. A nil field is
// the real one: os.Getenv, os.Stdout, os.Stderr, runner.Run,
// runner.ReadStats, runner.ReadCompactions, a 30-second ticker and
// SIGTERM/SIGINT.
type scanDeps struct {
	Getenv         func(string) string
	Stdout, Stderr io.Writer
	Run            func(context.Context, runner.Options) runner.RunResult
	Stats          func(context.Context, string) (runner.Stats, error)
	Compactions    func(ctx context.Context, dataDir, sessionID string) (runner.Compaction, error)
	Tick           <-chan time.Time
	Signals        <-chan os.Signal
}

const (
	defaultScanSkill   = "/opt/pergent/security-skills/security-audit"
	defaultScanTimeout = 3 * time.Hour
	minScanTimeout     = 10 * time.Minute
	maxScanTimeout     = 6 * time.Hour
	minScanSteps       = 5
	maxScanSteps       = 1000
	maxScanSubSteps    = 300
	// maxEntryBytes caps the skill's entry file, the agent prompt.
	maxEntryBytes = 1 << 20
	// statsInterval is how often the usage is read while opencode runs.
	statsInterval = 30 * time.Second
)

// The follow-up: when the model ends its turn on its own and the report
// file is missing, the scan sends it one more message in the same session.
// Package vars so tests can change them.
var (
	// followUpMinTime is the least time left that a follow-up needs.
	followUpMinTime = time.Minute
	// followUpMinSteps is the least step limit a follow-up gets, unless the
	// scan's own limit is lower.
	followUpMinSteps = 20
)

// The stop reasons a scan's run context ends with. They are the envelope's
// reason texts too.
const (
	budgetReason = "token budget reached"
	signalReason = "cancelled"
)

// How long a stats read may take. Package vars so tests can shrink them.
var (
	// statsCallTimeout bounds one read while opencode runs.
	statsCallTimeout = 20 * time.Second
	// finalStatsTimeout bounds the last read after the run, a poll still
	// under way included.
	finalStatsTimeout = 60 * time.Second
	// signalStatsTimeout replaces it after a signal. The worst case after a
	// signal is about 35 seconds (opencode's 10-second wait, this read and a
	// 20-second delivery), so the Job's grace period must be at least 60
	// seconds, as pergent.sh sets it. A signal while the session is read for
	// its compactions costs less, about 30 seconds: this read is over by then,
	// and the signal stops that one, with the same 10-second wait.
	signalStatsTimeout = 5 * time.Second
)

// The fixed causes of a scan that could not start. The envelope's reason is
// "the scan could not start: <cause>"; the log line before it has the detail.
const (
	causeInputs   = "the inputs are not valid"
	causeSkill    = "the skill is not usable"
	causeCheckout = "the checkout is not usable"
	causeScrub    = "the checkout could not be cleaned"
	causeOpencode = "opencode is not usable"
	causeWork     = "the work folder could not be made"
	causeConfig   = "the opencode config could not be made"
	causeCats     = "categories need the security-audit skill"
)

// scanInputs are the parsed flags and variables of `pergent scan`.
type scanInputs struct {
	repoPath, sourceURL, head, priorPath, skillDir string
	// categories is the scan scope in key order, nil for a full scan.
	categories         []string
	maxTurns, subTurns int
	// contextLimit and outputLimit are in tokens, 0 for the model's own.
	contextLimit, outputLimit int
	// compaction lets opencode summarize a full context and continue.
	compaction bool
	timeout    time.Duration
	// budget is PERGENT_TOKEN_BUDGET, 0 for none.
	budget    int64
	keepProxy bool
	token     string
	target    result.Target
	// updateURL is where the findings of the running scan go, "" for nowhere.
	updateURL string
	// $HOME and $XDG_CONFIG_HOME, where opencode finds its global config.
	home, configHome string
}

// scanMain runs `pergent scan` and exits with its exit code.
func scanMain(args []string) {
	os.Exit(runScan(context.Background(), args, scanDeps{}))
}

// parseScan parses the flags. On a usage error (a non-empty message) the
// inputs still carry the delivery target, when one could be parsed; an HTTP
// target is only set with its token.
func parseScan(args []string, getenv func(string) string) (scanInputs, string) {
	var in scanInputs
	var resultPath, resultURL, cats string
	var compaction bool
	flags := flag.NewFlagSet("pergent scan", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&in.repoPath, "repo-path", "", "With --source-url, an empty folder pergent fills; without it, the top of a clone (required)")
	flags.StringVar(&in.sourceURL, "source-url", getenv("PERGENT_SCAN_SOURCE_URL"), "Download the source .tar.gz from here, with PERGENT_RESULT_TOKEN as the bearer token")
	flags.StringVar(&in.head, "head", "", "The commit SHA of the source; required with --source-url, else the clone's HEAD must equal it")
	flags.StringVar(&in.priorPath, "prior", getenv("PERGENT_SCAN_PRIOR"), "The prior scan's state and the dismissed findings, a JSON file outside --repo-path")
	flags.StringVar(&cats, "categories", getenv("PERGENT_SCAN_CATEGORIES"), "Scan only these categories, a comma list such as injection,obvious; empty scans all ($PERGENT_SCAN_CATEGORIES)")
	flags.StringVar(&in.skillDir, "skill", defaultScanSkill, "The skill folder, with its pergent-scan.yaml, outside --repo-path")
	flags.IntVar(&in.maxTurns, "max-turns", 0, "The main agent's step limit, 5 to 1000 (default: the manifest's)")
	flags.IntVar(&in.subTurns, "max-subagent-turns", 0, "Each sub-agent's step limit, 5 to 300 (default: the manifest's)")
	flags.IntVar(&in.contextLimit, "context-limit", 0, "Model context window in tokens, only for models opencode has no limits for ($PERGENT_CONTEXT_LIMIT)")
	flags.IntVar(&in.outputLimit, "output-limit", 0, "Max output tokens of one model reply, thinking included, only for models opencode has no limits for; 64000 is enough for a scan ($PERGENT_OUTPUT_LIMIT)")
	flags.BoolVar(&compaction, "compaction", false, "Summarize the conversation and continue when the model's context is full (off by default; $PERGENT_COMPACTION)")
	flags.DurationVar(&in.timeout, "timeout", defaultScanTimeout, "Max wall-clock time of the scan, download included, 10m to 6h")
	flags.StringVar(&resultPath, "result", "", "Write the envelope JSON to this file, or - for stdout")
	flags.StringVar(&resultURL, "result-url", "", "POST the envelope JSON here, with PERGENT_RESULT_TOKEN as the bearer token")
	parseErr := flags.Parse(args)
	compactionSet := false
	flags.Visit(func(f *flag.Flag) { compactionSet = compactionSet || f.Name == "compaction" })
	// Read before the checks, so the envelope of a usage error has it too.
	var compactionErr error
	in.compaction, compactionErr = config.ResolveBool(compaction, compactionSet, "PERGENT_COMPACTION", false, getenv)

	in.target = result.Target{Path: resultPath}
	in.token = getenv("PERGENT_RESULT_TOKEN")
	in.updateURL = getenv("PERGENT_SCAN_UPDATE_URL")
	if resultURL != "" && in.token != "" {
		in.target.URL, in.target.Token = resultURL, in.token
	}
	usage := func(format string, a ...any) (scanInputs, string) { return in, fmt.Sprintf(format, a...) }

	switch {
	case parseErr != nil:
		if errors.Is(parseErr, flag.ErrHelp) {
			flags.SetOutput(os.Stderr)
			flags.PrintDefaults()
		}
		return usage("%v", parseErr)
	case flags.NArg() > 0:
		return usage("unexpected argument %q", flags.Arg(0))
	case resultPath == "" && resultURL == "":
		return usage("at least one of --result or --result-url is required")
	case resultURL != "" && in.token == "":
		return usage("--result-url requires PERGENT_RESULT_TOKEN")
	case in.updateURL != "" && in.token == "":
		return usage("PERGENT_SCAN_UPDATE_URL requires PERGENT_RESULT_TOKEN")
	case in.repoPath == "":
		return usage("--repo-path is required")
	case in.head != "" && !commitSHA.MatchString(in.head):
		return usage("--head %q is not a full commit SHA (40 or 64 lowercase hex characters)", in.head)
	case in.sourceURL != "" && in.head == "":
		return usage("--source-url requires --head")
	case in.sourceURL != "" && in.token == "":
		return usage("--source-url requires PERGENT_RESULT_TOKEN")
	case in.maxTurns != 0 && (in.maxTurns < minScanSteps || in.maxTurns > maxScanSteps):
		return usage("--max-turns must be %d to %d, got %d", minScanSteps, maxScanSteps, in.maxTurns)
	case in.subTurns != 0 && (in.subTurns < minScanSteps || in.subTurns > maxScanSubSteps):
		return usage("--max-subagent-turns must be %d to %d, got %d", minScanSteps, maxScanSubSteps, in.subTurns)
	case in.timeout < minScanTimeout || in.timeout > maxScanTimeout:
		return usage("--timeout must be %s to %s, got %s", minScanTimeout, maxScanTimeout, in.timeout)
	case in.skillDir == "":
		return usage("--skill is empty")
	case getenv("OPENCODE_PROVIDER") == "" || getenv("OPENCODE_MODEL") == "":
		return usage("pergent scan requires OPENCODE_PROVIDER and OPENCODE_MODEL")
	}
	if v := getenv("PERGENT_TOKEN_BUDGET"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return usage("PERGENT_TOKEN_BUDGET must be a positive whole number, got %q", v)
		}
		in.budget = n
	}
	var err error
	if in.categories, err = scan.ParseCategories(cats); err != nil {
		return usage("%v", err)
	}
	if in.contextLimit, err = config.ResolveLimit(in.contextLimit, "PERGENT_CONTEXT_LIMIT", "context-limit", getenv); err != nil {
		return usage("%v", err)
	}
	if in.outputLimit, err = config.ResolveLimit(in.outputLimit, "PERGENT_OUTPUT_LIMIT", "output-limit", getenv); err != nil {
		return usage("%v", err)
	}
	if compactionErr != nil {
		return usage("%v", compactionErr)
	}
	if _, err := config.ExtraEnvNames(getenv(config.ExtraEnvVar)); err != nil {
		return usage("%v", err)
	}
	in.keepProxy = getenv("PERGENT_SCAN_KEEP_PROXY") == "true"
	in.home, in.configHome = getenv("HOME"), getenv("XDG_CONFIG_HOME")
	return in, ""
}

// scanner is one `pergent scan`: its inputs, what it learned so far, and
// the delivery state the signal handler reads.
type scanner struct {
	d      scanDeps
	in     scanInputs
	logger *log.Logger
	// commit and manifest fill the envelope of a scan that ends early.
	commit   string
	manifest scan.Manifest
	// continueIgnored is "" or why the prior's continue key was not used.
	continueIgnored string
	// updates sends the findings while opencode runs, nil when it is off.
	updates *scanUpdater

	deliverCtx   context.Context
	stopDelivery context.CancelFunc
	// signalled is set and sigDone closed on the first signal.
	signalled  atomic.Bool
	sigDone    chan struct{}
	delivering atomic.Bool
	// statsLogged is set once a stats read failed: only the first is logged.
	statsLogged atomic.Bool
}

// runScan runs `pergent scan`: it gets the source, checks the skill, runs
// one opencode attempt and delivers the envelope. stdout carries nothing but
// the envelope (with --result -); logs go to stderr, redacted, and hold no
// model text. It returns the exit code: 0 delivered (any status), 2 usage,
// 3 no scan possible (a failed envelope delivered), 4 a delivery failed.
func runScan(ctx context.Context, args []string, d scanDeps) int {
	if len(args) > 0 && (args[0] == "--check-skill" || strings.HasPrefix(args[0], "--check-skill=")) {
		return checkSkillCommand(args, d)
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	if d.Stdout == nil {
		d.Stdout = os.Stdout
	}
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	if d.Run == nil {
		d.Run = runner.Run
	}
	if d.Stats == nil {
		d.Stats = runner.ReadStats
	}
	if d.Compactions == nil {
		d.Compactions = runner.ReadCompactions
	}
	if d.Signals == nil {
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(sigs)
		d.Signals = sigs
	}
	if d.Tick == nil {
		t := time.NewTicker(statsInterval)
		defer t.Stop()
		d.Tick = t.C
	}

	s := &scanner{d: d, logger: log.New(runner.NewRedactedLineWriter(d.Stderr), "", 0), sigDone: make(chan struct{})}
	in, usageMsg := parseScan(args, d.Getenv)
	s.in = in
	if commitSHA.MatchString(in.head) {
		s.commit = in.head
	}

	// A signal stops the scan with the cause "cancelled". Delivery has its
	// own context, which the scan's end does not cancel.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	s.deliverCtx, s.stopDelivery = context.WithCancel(context.WithoutCancel(ctx))
	defer s.stopDelivery()
	go s.watchSignals(cancel)

	if usageMsg != "" {
		return s.usage(usageMsg)
	}
	return s.scan(ctx)
}

// watchSignals waits for the first signal, then stops the scan. A delivery
// already under way gets result.ShortDeadline to end; a later one is short
// by itself (send reads signalled).
func (s *scanner) watchSignals(cancel context.CancelCauseFunc) {
	select {
	case <-s.d.Signals:
	case <-s.deliverCtx.Done():
		return
	}
	s.logger.Printf("received a stop signal: stopping the scan and delivering what it has")
	s.signalled.Store(true)
	close(s.sigDone)
	cancel(stopSignal{signalReason})
	if s.delivering.Load() {
		time.AfterFunc(result.ShortDeadline, s.stopDelivery)
	}
}

// send delivers the envelope to every target.
func (s *scanner) send(body []byte) bool {
	// delivering is set before signalled is read, so a signal either makes
	// this delivery short or sees it and bounds it.
	s.delivering.Store(true)
	short := s.signalled.Load()
	if err := result.Deliver(s.deliverCtx, body, s.in.target, s.d.Stdout, short); err != nil {
		s.logger.Printf("delivering the envelope: %s", redact.String(err.Error()))
		return false
	}
	return true
}

// end builds the envelope of a scan that did not run opencode and delivers
// it when there is a target. It returns whether it was delivered.
func (s *scanner) end(in scan.EndInput) bool {
	if s.in.target == (result.Target{}) {
		return false
	}
	in.Commit, in.Manifest = s.commit, s.manifest
	in.Categories, in.ContinueIgnored = s.in.categories, s.continueIgnored
	in.Usage = scan.UsageFrom(nil, "", runner.Usage{})
	if s.in.compaction {
		in.Compaction = &runner.Compaction{}
	}
	body, env := scan.Build(in)
	s.logger.Printf("scan: %s: %s", env.Status, env.Reason)
	return s.send(body)
}

// usage logs a usage error and sends a failed envelope. Always exit 2.
func (s *scanner) usage(msg string) int {
	s.logger.Printf("pergent scan: usage: %s", redact.String(msg))
	s.end(scan.EndInput{Stop: scan.StopSetup, SetupCause: causeInputs})
	return 2
}

// setupFailed logs why the scan could not start and sends a failed envelope.
// After a signal the setup step most likely failed because the signal
// stopped it, so the scan ends as cancelled instead.
func (s *scanner) setupFailed(cause, detail string) int {
	if s.signalled.Load() {
		s.logger.Printf("pergent scan: the signal stopped the setup (%s: %s)", cause, redact.String(detail))
		return s.cancelled()
	}
	s.logger.Printf("pergent scan: %s: %s", cause, redact.String(detail))
	if !s.end(scan.EndInput{Stop: scan.StopSetup, SetupCause: cause}) {
		return 4
	}
	return 3
}

// cancelled sends the envelope of a scan a signal stopped before opencode
// ran: partial, cancelled, with no results. The exit code is the signal
// path's: 0 delivered, 4 not.
func (s *scanner) cancelled() int {
	if !s.end(scan.EndInput{Stop: scan.StopSignal}) {
		return 4
	}
	return 0
}

// scan runs everything after the flags were parsed.
func (s *scanner) scan(ctx context.Context) int {
	start := time.Now()
	in := &s.in

	root, code, done := s.source(ctx)
	if done {
		return code
	}
	m, entry, schema, err := loadScanSkill(in.skillDir)
	if err != nil {
		return s.setupFailed(causeSkill, err.Error())
	}
	if schema == nil {
		// Another format has no schema to convert with, but a prior's
		// dismissals may still use one. Load it now, before the model.
		var serr error
		if schema, serr = scan.LoadSchema(in.skillDir); serr != nil && !errors.Is(serr, fs.ErrNotExist) {
			s.logger.Printf("warning: %s", redact.String(serr.Error()))
		}
	}
	if len(in.categories) > 0 && m.Output.Format != scan.FormatCloudflare {
		return s.setupFailed(causeCats, "the skill output format is "+m.Output.Format)
	}
	s.manifest = m
	if in.maxTurns == 0 {
		in.maxTurns = m.Steps.Main
	}
	if in.subTurns == 0 {
		in.subTurns = m.Steps.Subagent
	}

	// The model reads the whole tree, so a nested AGENTS.md is an injection
	// path: instruction files always go, and so do the denied files.
	if e := handleInstructionFiles(root, true, s.logger); e != nil {
		return s.setupFailed(causeScrub, e.Message)
	}
	if e := deleteDeniedFiles(root, s.logger); e != nil {
		return s.setupFailed(causeScrub, e.Message)
	}
	warning, err := checkOpencodeVersion(ctx)
	if err != nil {
		return s.setupFailed(causeOpencode, err.Error())
	}
	if warning != "" {
		s.logger.Printf("warning: %s", warning)
	}

	// The output and prior folders are outside the checkout, under the
	// $TMPDIR/pergent-* folders the scan config lets the agents read. The
	// edit rule names the output folder only.
	work, err := os.MkdirTemp("", config.TempPrefix+"scan-")
	if err != nil {
		return s.setupFailed(causeWork, err.Error())
	}
	defer os.RemoveAll(work)
	outDir := filepath.Join(work, "out")
	if err := os.Mkdir(outDir, 0o700); err != nil {
		return s.setupFailed(causeWork, err.Error())
	}
	if len(in.categories) > 0 {
		s.logger.Printf("scan: scoped run of %d categories: %s", len(in.categories), strings.Join(in.categories, ","))
	}
	pr := s.writePrior(m, schema, filepath.Join(work, "prior"))
	dataDir, err := runner.NewDataDir()
	if err != nil {
		return s.setupFailed(causeWork, err.Error())
	}
	defer os.RemoveAll(dataDir)
	task := m.TaskLine(scan.TaskValues{Skill: in.skillDir, Target: root, Commit: s.commit,
		Output: outDir, Prior: pr.Run,
		Categories: in.categories, ChangedFiles: pr.ChangedFiles})
	prompt := string(entry)
	if in.compaction {
		// A summary drops the task message, not the agent prompt.
		prompt = strings.TrimRight(prompt, "\n") + "\n\n" + config.AfterSummarySection(task, nil, config.ScanSummaryRule) + "\n"
	}
	cfgPath, cleanup, err := config.GenerateScanConfig(config.ScanOptions{
		MaxSteps: in.maxTurns, SubagentSteps: in.subTurns,
		ContextLimit: in.contextLimit, OutputLimit: in.outputLimit, Prompt: prompt,
		Compaction: in.compaction,
		Tools:      m.Tools, OutputDir: outDir, SkillDir: in.skillDir,
	})
	if err != nil {
		return s.setupFailed(causeConfig, err.Error())
	}
	defer cleanup()

	if in.updateURL != "" && m.Output.Format == scan.FormatCloudflare {
		base := scan.EndInput{Commit: s.commit, Manifest: m, Categories: in.categories, ContinueIgnored: s.continueIgnored}
		if in.compaction {
			// The session is read only at the end.
			base.Compaction = &runner.Compaction{Unread: true}
		}
		s.updates = newScanUpdater(ctx, s.logger, result.Target{URL: in.updateURL, Token: in.token}, base, schema, outDir)
		defer s.updates.stop()
	}

	exclude := []string{"PERGENT_RESULT_TOKEN", "PERGENT_SCAN_UPDATE_URL", "GITHUB_TOKEN", "GITLAB_TOKEN"}
	if !in.keepProxy {
		exclude = append(exclude, runner.ProxyEnvNames...)
	}
	opts := runner.Options{
		SkillName:  m.Name,
		ConfigPath: cfgPath,
		Message:    task,
		RepoPath:   root,
		// The download counts against --timeout.
		Timeout:    max(in.timeout-time.Since(start), time.Second),
		StepLimit:  in.maxTurns,
		ExcludeEnv: exclude,
		DataDir:    dataDir,
		// A retry would start a 3-hour audit again.
		Once: true,
	}
	s.logger.Printf("scan: running %s on %s, step limit %d, within %s", m.Name, s.commit, in.maxTurns, opts.Timeout.Round(time.Second))
	res, u := s.run(ctx, opts, dataDir, runUsage{})

	stop, kind := scanStop(res, u.budgetHit)
	ended := res // the run whose cause the envelope reads
	fres, fu, asked := s.followUp(ctx, m, opts, res, u, outDir, start)
	// Before the last reads, so an update never delays the final result.
	earlier := s.updates.stop()
	if asked {
		u = fu
		switch fstop, fkind := scanStop(fres, fu.budgetHit); {
		case fstop == scan.StopNone:
			// It ended on its own: the files decide, as after the first run.
		case fstop == scan.StopSignal || fstop == scan.StopBudget || !scan.ReportMissing(m, outDir):
			// A signal or the budget stops the scan; a file written by a run
			// that did not end on its own is never a complete scan.
			stop, kind, ended = fstop, fkind, fres
		default:
			// It failed and wrote nothing: the scan ends as it would have,
			// with the report missing.
		}
	}
	stats, source := s.finalStats(u.pending, u.last, dataDir)
	usage, cause := scan.UsageFrom(stats, source, u.stream), ended.Cause
	var compaction *runner.Compaction
	if in.compaction {
		// The follow-up continues the first run's session, so one read has both.
		c := s.readCompactions(ctx, dataDir, res.SessionID)
		model := config.EnvModel()
		compaction, usage = &c, usage.AddCompaction(model.Provider, model.Model, c.Usage)
		if cause = c.RootCause(cause); stop == scan.StopFailed && cause != nil {
			kind = cause.Kind
		}
	}
	body, env := scan.Build(scan.EndInput{
		Commit:        s.commit,
		Stop:          stop,
		FailKind:      kind,
		OutputLimited: cause != nil && cause.OutputLimited(),
		Out:           scan.Convert(m, schema, outDir),
		State:         scan.ReadState(m, outDir),
		Usage:         usage,
		Compaction:    compaction,
		FollowUp:      asked,
		Manifest:      m,
		Categories:    in.categories, ContinueIgnored: s.continueIgnored,
		Earlier: earlier,
	})
	s.logger.Printf("scan: %s: %s; usage from %s, %d results", env.Status, env.Reason, env.Usage.Source, len(env.SARIF.Runs[0].Results))
	if !s.send(body) {
		return 4
	}
	s.logger.Print("Done.")
	return 0
}

// source finds the checkout root and the commit. With --source-url it fills
// the empty --repo-path from pergent.sh and calls no git. done means the
// scan ends with code.
func (s *scanner) source(ctx context.Context) (root string, code int, done bool) {
	in := &s.in
	if in.sourceURL == "" {
		r, e := checkoutRoot(in.repoPath)
		if e != nil {
			return "", s.setupFailed(causeCheckout, e.Message), true
		}
		if msg := s.trustedOutside(r); msg != "" {
			return "", s.usage(msg), true
		}
		got, err := git(r, "rev-parse", "HEAD")
		if err != nil {
			return "", s.setupFailed(causeCheckout, err.Error()), true
		}
		got = strings.TrimSpace(got)
		if in.head != "" && got != in.head {
			return "", s.usage(fmt.Sprintf("the clone's HEAD is %s, not --head %s", got, in.head)), true
		}
		s.commit = got
		return r, 0, false
	}

	r, msg := emptyFolder(in.repoPath)
	if msg != "" {
		return "", s.usage(msg), true
	}
	if msg := s.trustedOutside(r); msg != "" {
		return "", s.usage(msg), true
	}
	dl, stop := context.WithTimeout(ctx, in.timeout)
	err := scan.FetchSource(dl, in.sourceURL, in.token, r, scan.DefaultSourceLimits)
	stop()
	if err != nil {
		var se *scan.SourceError
		if !errors.As(err, &se) {
			return "", s.setupFailed(causeCheckout, err.Error()), true
		}
		if s.signalled.Load() {
			// signalled is set before the cancel, so a download the signal
			// stopped always sees it.
			s.logger.Printf("pergent scan: the signal stopped the download (%s)", se.Error())
			return "", s.cancelled(), true
		}
		s.logger.Printf("pergent scan: %s", se.Error())
		if !s.end(scan.EndInput{Stop: scan.StopSource, Source: se}) {
			return "", 4, true
		}
		return "", 3, true
	}
	s.logger.Printf("scan: source of %s unpacked", s.commit)
	return r, 0, false
}

// emptyFolder returns the real path of dir, which must be an existing,
// empty folder, or a usage message.
func emptyFolder(dir string) (string, string) {
	abs, err := filepath.Abs(dir)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	var fi os.FileInfo
	if err == nil {
		fi, err = os.Stat(abs)
	}
	if err != nil || !fi.IsDir() {
		return "", fmt.Sprintf("--repo-path %s must be an existing empty folder with --source-url", dir)
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", fmt.Sprintf("--repo-path %s: %v", dir, err)
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != io.EOF {
		return "", fmt.Sprintf("--repo-path %s must be an existing empty folder with --source-url", dir)
	}
	return abs, ""
}

// trustedOutside refuses a trusted input inside the checkout, where the
// source could have put it: --skill, --prior, a --result file, $HOME and
// $XDG_CONFIG_HOME. It sets the skill folder to its real path. A --result
// file it refuses is dropped from the target, so nothing is written there.
func (s *scanner) trustedOutside(root string) string {
	in := &s.in
	if p := in.target.Path; p != "" && p != "-" {
		if e := resultPathError(root, p); e != nil {
			in.target.Path = ""
			return e.Message
		}
	}
	skill, err := resolvePath(in.skillDir)
	if err != nil {
		return fmt.Sprintf("--skill %s: %v", in.skillDir, err)
	}
	inputs := []trustedInput{{"--skill", skill}}
	if in.priorPath != "" {
		inputs = append(inputs, trustedInput{"--prior", in.priorPath})
	}
	if in.home != "" {
		inputs = append(inputs, trustedInput{"$HOME", in.home})
	}
	if in.configHome != "" {
		inputs = append(inputs, trustedInput{"$XDG_CONFIG_HOME", in.configHome})
	}
	for _, i := range inputs {
		resolved, err := resolvePath(i.path)
		if err != nil {
			return fmt.Sprintf("%s %s: %v", i.flag, i.path, err)
		}
		if within(root, resolved) {
			return fmt.Sprintf("%s %s is inside --repo-path: a scan never reads trusted inputs from the source", i.flag, i.path)
		}
	}
	in.skillDir = skill
	return ""
}

// loadScanSkill checks that the skill can be used and returns its manifest
// and its entry file, the agent prompt: the manifest passes, the entry is a
// regular file (read without following a link, at most maxEntryBytes), and
// a cloudflare-findings skill's report-schema.json compiles, since the
// converter fails every scan without it. It returns that compiled schema
// (nil for another format). A scan reads the skill folder here and never
// again: the model may have a shell, and the folder may not stay as it was.
func loadScanSkill(dir string) (scan.Manifest, []byte, *jsonschema.Schema, error) {
	m, err := scan.LoadManifest(dir)
	if err != nil {
		return scan.Manifest{}, nil, nil, err
	}
	// ReadOutFile opens without following a link or blocking on a FIFO.
	entry, err := scan.ReadOutFile(dir, m.Entry, maxEntryBytes)
	if err != nil {
		return scan.Manifest{}, nil, nil, fmt.Errorf("entry: %w", err)
	}
	var schema *jsonschema.Schema
	if m.Output.Format == scan.FormatCloudflare {
		if schema, err = scan.LoadSchema(dir); err != nil {
			return scan.Manifest{}, nil, nil, err
		}
	}
	return m, entry, schema, nil
}

// checkSkillCommand is `pergent scan --check-skill <dir>`, the image's build
// check. It stands alone: no other flag, no source and no model. It returns
// 0 when the skill folder is usable and 1 when it is not.
func checkSkillCommand(args []string, d scanDeps) int {
	if d.Stdout == nil {
		d.Stdout = os.Stdout
	}
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	dir := ""
	switch {
	case len(args) == 2 && args[0] == "--check-skill":
		dir = args[1]
	case len(args) == 1 && strings.HasPrefix(args[0], "--check-skill="):
		dir = strings.TrimPrefix(args[0], "--check-skill=")
	default:
		fmt.Fprintln(d.Stderr, "pergent scan: --check-skill takes one folder and must be used alone")
		return 1
	}
	if err := checkSkill(dir); err != nil {
		fmt.Fprintf(d.Stderr, "pergent scan: skill check failed: %v\n", redact.String(err.Error()))
		return 1
	}
	fmt.Fprintf(d.Stdout, "skill ok: %s\n", dir)
	return 0
}

// checkSkill checks a skill folder as the image ships it: the manifest and
// the entry file pass (loadScanSkill, which also compiles the skill's
// report-schema.json for a cloudflare-findings skill), the schema and the
// converter agree on pergent's sample record (scan.CheckSample), LICENSE is
// a regular file, and the embedded SARIF schema compiles.
func checkSkill(dir string) error {
	m, _, _, err := loadScanSkill(dir)
	if err != nil {
		return err
	}
	if m.Output.Format == scan.FormatCloudflare {
		if err := scan.CheckSample(dir); err != nil {
			return err
		}
	}
	// Lstat: a link is not a licence file.
	fi, err := os.Lstat(filepath.Join(dir, "LICENSE"))
	if err != nil {
		return fmt.Errorf("LICENSE: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return errors.New("LICENSE is not a regular file")
	}
	// An empty log is valid, so a problem here means the schema itself fails.
	empty, err := json.Marshal(sarif.Empty(sarif.Driver{Name: "check"}))
	if err != nil {
		return err
	}
	if problems := sarif.Validate(empty); len(problems) > 0 {
		return fmt.Errorf("the SARIF schema: %s", problems[0])
	}
	return nil
}

// writePrior reads --prior and writes the folder the skill reads. Any
// failure is a warning: the scan runs with no prior. It returns the run
// folder and the changed-files path, each "" when there is none.
func (s *scanner) writePrior(m scan.Manifest, schema *jsonschema.Schema, dir string) scan.PriorRun {
	if s.in.priorPath == "" {
		return scan.PriorRun{}
	}
	p, err := scan.ReadPrior(s.in.priorPath)
	if err != nil {
		s.logger.Printf("warning: prior: %s; the scan runs with no prior", redact.String(err.Error()))
		return scan.PriorRun{}
	}
	pr, err := scan.WritePrior(p, m, schema, dir)
	if err != nil {
		os.RemoveAll(dir)
		s.logger.Printf("warning: prior: writing it: %s; the scan runs with no prior", redact.String(err.Error()))
		return scan.PriorRun{}
	}
	s.continueIgnored = pr.ContinueIgnored
	if pr.ContinueIgnored != "" {
		s.logger.Printf("scan: continue ignored: %s", pr.ContinueIgnored)
	}
	if pr.ChangedFiles != "" {
		n := 0
		if data, err := os.ReadFile(pr.ChangedFiles); err == nil {
			n = strings.Count(string(data), "\n")
		}
		s.logger.Printf("scan: continue: unchanged covered units may be skipped (%d changed files)", n)
	}
	return pr
}

// statsReply is the answer of one stats read.
type statsReply struct {
	stats runner.Stats
	err   error
}

// runUsage is what a scan knows of its usage, over every run it started.
type runUsage struct {
	// stream is the main session's tokens, summed over the runs.
	stream runner.Usage
	// pending is the reply channel of a stats read still under way, nil when
	// none; last is the last stats read that worked. A read counts the whole
	// data dir, so every run of the scan.
	pending chan statsReply
	last    *runner.Stats
	// budgetHit is set when the budget stopped the last run.
	budgetHit bool
}

// run runs opencode once. On every tick it checks for an update to send and
// reads the usage, one of each at a time. Past the token budget, counted with
// the earlier runs in u, it stops the run with budgetReason, and no later
// tick does anything. It returns the run's result and u with this run added.
func (s *scanner) run(ctx context.Context, opts runner.Options, dataDir string, u runUsage) (runner.RunResult, runUsage) {
	var mu sync.Mutex
	base, stream := u.stream, u.stream
	u.budgetHit = false
	opts.OnUsage = func(total runner.Usage) {
		mu.Lock()
		stream = base.Add(total)
		mu.Unlock()
	}
	streamNow := func() runner.Usage {
		mu.Lock()
		defer mu.Unlock()
		return stream
	}
	runCtx, stopRun := context.WithCancelCause(ctx)
	defer stopRun(nil)
	done := make(chan runner.RunResult, 1)
	go func() { done <- s.d.Run(runCtx, opts) }()

	for {
		select {
		case res := <-done:
			u.stream = streamNow()
			return res, u
		case <-s.d.Tick:
			if u.budgetHit {
				continue
			}
			s.updates.tick(scan.UsageFrom(u.last, "stats_poll", streamNow()))
			if u.pending != nil {
				continue // reads never overlap
			}
			u.pending = s.readStats(ctx, statsCallTimeout, dataDir)
		case r := <-u.pending:
			u.pending = nil
			if r.err != nil {
				s.statsFailed(r.err)
			} else {
				u.last = &r.stats
			}
			if s.overBudget(u.last, streamNow()) && runCtx.Err() == nil {
				s.logger.Printf("scan: the token budget of %d is reached: stopping opencode", s.in.budget)
				u.budgetHit = true
				stopRun(stopSignal{budgetReason})
			}
		}
	}
}

// followUp sends the model one more message when the run ended on its own
// (not a stop, a failure or the budget) and the report file is missing by
// Convert's rule: "write the report now". It is a new prompt in the same
// opencode session (same data dir, config, agent and environment), so the
// model keeps what it did; it is not a retry of the audit. Only a
// cloudflare-findings skill gets it, and only with a known session and at
// least followUpMinTime left. The follow-up gets the time and the steps
// left. asked reports whether it ran; then the result is the follow-up's and
// u counts both runs. There is never a second follow-up.
func (s *scanner) followUp(ctx context.Context, m scan.Manifest, opts runner.Options, res runner.RunResult, u runUsage,
	outDir string, start time.Time) (fres runner.RunResult, fu runUsage, asked bool) {
	left := s.in.timeout - time.Since(start)
	if m.Output.Format != scan.FormatCloudflare || res.Status != runner.StatusCompleted || u.budgetHit ||
		ctx.Err() != nil || res.SessionID == "" || !scan.ReportMissing(m, outDir) ||
		s.overBudget(u.last, u.stream) || left < followUpMinTime {
		return res, u, false
	}
	name := scan.ReportFile(m)
	used := len(res.Steps)
	s.logger.Printf("scan: %s is missing after step %d; asking the model once more", name, used)
	opts.Message = followUpMessage(filepath.Join(outDir, name))
	opts.Session = res.SessionID
	opts.Timeout = left
	opts.StepLimit = min(max(s.in.maxTurns-used, followUpMinSteps), s.in.maxTurns)
	fres, fu = s.run(ctx, opts, opts.DataDir, u)
	if !scan.ReportMissing(m, outDir) {
		s.logger.Printf("scan: %s written after the follow-up", name)
	}
	return fres, fu, true
}

// followUpMessage is the follow-up's prompt. path is pergent's own output
// path, joined in as text, never as a format string.
func followUpMessage(path string) string {
	return "You stopped before you wrote the report. Write your findings now to " + path +
		", in the format the skill's report-schema.json asks for. " +
		"If you found nothing, write an empty list: []. Do not start the audit again."
}

// readStats starts one stats read bounded by d and returns its reply
// channel. A signal does not cut it: its own deadline does.
func (s *scanner) readStats(ctx context.Context, d time.Duration, dataDir string) chan statsReply {
	ch := make(chan statsReply, 1)
	go func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
		defer cancel()
		st, err := s.d.Stats(c, dataDir)
		ch <- statsReply{st, err}
	}()
	return ch
}

// statsFailed logs the first stats failure of the scan.
func (s *scanner) statsFailed(err error) {
	if !s.statsLogged.Swap(true) {
		s.logger.Printf("warning: reading opencode stats: %s; usage counts the main session until a read works",
			redact.String(err.Error()))
	}
}

// readCompactions returns what the scan's session says about compactions. ctx
// is the scan's own, which a signal ends and --timeout does not: a scan that
// timed out is still read. After a signal it reads nothing. A run that named no
// session has none.
func (s *scanner) readCompactions(ctx context.Context, dataDir, sessionID string) runner.Compaction {
	if sessionID == "" {
		return runner.Compaction{}
	}
	if s.signalled.Load() {
		return runner.Compaction{Unread: true}
	}
	c, err := s.d.Compactions(ctx, dataDir, sessionID)
	if err != nil {
		s.logger.Printf("warning: could not check if the context was compacted: %s", redact.String(err.Error()))
		return runner.Compaction{Unread: true}
	}
	return c
}

// overBudget reports whether the 5-part token total, the higher of the
// stats and the stream, reached the budget.
func (s *scanner) overBudget(last *runner.Stats, stream runner.Usage) bool {
	if s.in.budget == 0 {
		return false
	}
	total := tokenTotal(stream)
	if last != nil {
		total = max(total, tokenTotal(last.Tokens))
	}
	return int64(total) >= s.in.budget
}

func tokenTotal(u runner.Usage) int {
	return u.Input + u.Output + u.Reasoning + u.CacheRead + u.CacheWrite
}

// scanStop maps the end of the run to the envelope's Stop.
func scanStop(res runner.RunResult, budgetHit bool) (scan.Stop, runner.CauseKind) {
	if res.Status == runner.StatusCompleted {
		return scan.StopNone, ""
	}
	if res.Cause == nil {
		return scan.StopFailed, runner.CauseExitError
	}
	switch res.Cause.Kind {
	case runner.CauseCancelled:
		// The budget stops the run's own context; a signal stops the scan's.
		// The first one to end the run decides.
		if budgetHit && res.Cause.StopReason == budgetReason {
			return scan.StopBudget, ""
		}
		return scan.StopSignal, ""
	case runner.CauseTimeout:
		return scan.StopTimeout, ""
	case runner.CauseStepLimit:
		return scan.StopSteps, ""
	}
	return scan.StopFailed, res.Cause.Kind
}

// finalStats reads the usage once more after the run: a read still under
// way first, then a new one, both within finalStatsTimeout, or
// signalStatsTimeout once a signal came. The source is "stats" when the new
// read worked, "stats_poll" when only an earlier one did, and "" with nil
// stats when none did.
func (s *scanner) finalStats(pending chan statsReply, last *runner.Stats, dataDir string) (*runner.Stats, string) {
	limit := finalStatsTimeout
	if s.signalled.Load() {
		limit = min(limit, signalStatsTimeout)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deadline := time.Now().Add(limit)
	timer := time.AfterFunc(limit, cancel)
	defer timer.Stop()
	sig := s.sigDone
	wait := func(ch chan statsReply) (statsReply, bool) {
		for {
			select {
			case r := <-ch:
				return r, true
			case <-ctx.Done():
				return statsReply{}, false
			case <-sig:
				sig = nil
				if left := time.Until(deadline); left > signalStatsTimeout {
					deadline = time.Now().Add(signalStatsTimeout)
					timer.Reset(signalStatsTimeout)
				}
			}
		}
	}
	if pending != nil {
		if r, ok := wait(pending); ok && r.err == nil {
			last = &r.stats
		} else if ok {
			s.statsFailed(r.err)
		}
	}
	if ctx.Err() == nil {
		ch := make(chan statsReply, 1)
		go func() {
			st, err := s.d.Stats(ctx, dataDir)
			ch <- statsReply{st, err}
		}()
		r, ok := wait(ch)
		if ok && r.err == nil {
			return &r.stats, "stats"
		}
		if ok {
			s.statsFailed(r.err)
		}
	}
	if last != nil {
		return last, "stats_poll"
	}
	return nil, ""
}
