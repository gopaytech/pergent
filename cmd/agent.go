package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gopaytech/pergent/graph"
	"github.com/gopaytech/pergent/internal/checkout"
	"github.com/gopaytech/pergent/internal/config"
	"github.com/gopaytech/pergent/internal/diff"
	"github.com/gopaytech/pergent/internal/finding"
	"github.com/gopaytech/pergent/internal/multireview"
	"github.com/gopaytech/pergent/internal/output"
	"github.com/gopaytech/pergent/internal/platform"
	"github.com/gopaytech/pergent/internal/redact"
	"github.com/gopaytech/pergent/internal/result"
	"github.com/gopaytech/pergent/internal/review"
	"github.com/gopaytech/pergent/internal/skill"
	"github.com/gopaytech/pergent/render"
	"github.com/gopaytech/pergent/rule"
	"github.com/gopaytech/pergent/scope"
)

// agentInputs is everything `pergent agent` reviews with. parseAgent fills
// the flags; prepareAgent loads the skills and fills the checkout-derived
// fields (Diff, Files, Classifier, Previous, Carried, Dismissals). Carried
// holds, per skill name, the paths a previous review covers: this review
// leaves them out. Dismissals holds, per skill name, the findings people
// rejected earlier: the runs get them as data.
type agentInputs struct {
	RepoPath, Base, Head string
	Skills               []skill.Skill
	// Instructions are the absolute paths of the instruction files the agent
	// gets: --instructions, or none. Never discovered in the checkout.
	Instructions []string
	Previous     map[string][]finding.Finding
	Carried      map[string][]string
	Dismissals   map[string][]finding.Rejected
	// Description is the change's title and description, "" when none was
	// given. The path is trusted; the text is the author's.
	Description string
	// KnowledgeBase is the documents linked from the description, "" when
	// none were given. The path is trusted; the text is data.
	KnowledgeBase string
	// CIResults is the CI output from running the change, "" when none was
	// given. The path is trusted; the text is data.
	CIResults string
	// SecurityFindings is the open security findings in the changed files, ""
	// when none were given. The path is trusted; the text is data.
	SecurityFindings string
	// Linked are the linked repositories the caller cloned, scrubbed. An entry
	// with an Error is not to be read.
	Linked []review.LinkedRepo
	// Graph is the code graph of the default branch, nil when none was given
	// or the file could not be used.
	Graph *graph.File
	// Rules gives each file its path rule: the --rules list, then the
	// built-ins unless they are off. Set by prepareAgent; never read from
	// the checkout.
	Rules          *rule.Resolver
	MaxCommentSize int
	Target         result.Target
	Diff           string
	Files          []string
	Classifier     diff.Classifier
	Review         config.Config

	// Flag values prepareAgent acts on.
	skillsDir    string
	skillValues  []string
	previousPath string
	carriedPath  string
	// dismissalsPath is --dismissals, or $PERGENT_DISMISSALS without the flag.
	dismissalsPath string
	// changePath is --change-description, or $PERGENT_CHANGE_DESCRIPTION
	// without the flag.
	changePath string
	// knowledgePath is --knowledge-base, or $PERGENT_KNOWLEDGE_BASE without
	// the flag.
	knowledgePath string
	// ciPath is --ci-results, or $PERGENT_CI_RESULTS without the flag.
	ciPath string
	// securityPath is --security-findings, or $PERGENT_SECURITY_FINDINGS
	// without the flag.
	securityPath string
	// linkedPath is --linked-repos, or $PERGENT_LINKED_REPOS without the flag.
	linkedPath string
	// graphPath is --graph, or $PERGENT_GRAPH without the flag.
	graphPath string
	// rulesPath is --rules, or $PERGENT_RULES without the flag.
	rulesPath string
	// builtInNames are the built-ins in use when --built-in-rules chose
	// some, for the result's rules object; nil otherwise.
	builtInNames []string
	scrub        bool
	// skipSkillVerify is --no-skill-verify.
	skipSkillVerify bool
	// Multi review merge step (--multi-review). Reviewer n's agent result is
	// reviewerPaths[n-1]. noJudge is --no-judge: merge with no model run.
	multiReview   bool
	reviewerPaths reviewerFlag
	noJudge       bool
	// mrDismissalsPath is --mr-dismissals, required with --multi-review
	// unless --no-judge. mrDismissals are the merge request's dismissals it
	// holds, with only Fingerprint and Severity set: a judge never links a
	// finding one covers.
	mrDismissalsPath string
	mrDismissals     []render.Dismissal
	// $HOME and $XDG_CONFIG_HOME, where opencode finds its global config.
	home, configHome string
}

// reviewerFlag is the repeated --reviewer flag, in flag order.
type reviewerFlag []string

func (r *reviewerFlag) String() string { return strings.Join(*r, ",") }
func (r *reviewerFlag) Set(value string) error {
	*r = append(*r, value)
	return nil
}

// multiReviewRefused are the review inputs a multi review merge step does
// not take.
var multiReviewRefused = []string{"previous", "carried", "ci-results", "security-findings", "change-description", "knowledge-base", "linked-repos", "graph", "no-skill-verify"}

// ciOnlyFlags are CI-mode flags that agent mode refuses.
var ciOnlyFlags = map[string]bool{"local": true, "platform": true, "previous-review": true, "base-branch": true}

// commitSHA is what --base and --head must look like: a full SHA-1 or
// SHA-256 commit ID, as git prints it. It also keeps a value from being read
// as a git option.
var commitSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// minGitMinor is the oldest git 2.x agent mode runs on: GIT_ATTR_SOURCE,
// which makes the diff read attributes from the base commit, is 2.40.
const minGitMinor = 40

// What a failure says when a signal stopped the review: SIGTERM before the
// budget ran out is a cancellation, after it the Job's deadline.
const (
	cancelledReason = "the review was cancelled"
	deadlineReason  = "stopped at the Job deadline after the review budget ran out"
)

// oversizeMessage is the error result sent when even the trimmed result is
// over the 10 MB limit.
const oversizeMessage = "the result exceeded the 10 MB limit even after omitting checks and summaries"

// stopSignal is the review context's cause after SIGTERM or SIGINT.
type stopSignal struct{ reason string }

func (s stopSignal) Error() string      { return "stopped by a signal: " + s.reason }
func (s stopSignal) StopReason() string { return s.reason }

// signalCause is the cause for a signal that arrived elapsed into a review
// with the given budget.
func signalCause(elapsed, budget time.Duration) stopSignal {
	if elapsed < budget {
		return stopSignal{cancelledReason}
	}
	return stopSignal{deadlineReason}
}

// reviewClock is when the review started and its budget, read by the signal
// handler. A signal before the review starts is a cancellation.
type reviewClock struct {
	mu     sync.Mutex
	start  time.Time
	budget time.Duration
}

// begin starts the clock and returns the start time.
func (c *reviewClock) begin(budget time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.start, c.budget = time.Now(), budget
	return c.start
}

// stopCause is the cause for a signal that arrives now.
func (c *reviewClock) stopCause() stopSignal {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.start.IsZero() {
		return stopSignal{cancelledReason}
	}
	return signalCause(time.Since(c.start), c.budget)
}

// agentMain runs `pergent agent` and exits with its exit code.
func agentMain(args []string) {
	os.Exit(runAgent(context.Background(), args, os.Getenv, os.Stdout, os.Stderr, nil))
}

// runAgent runs `pergent agent`: it checks the inputs and the checkout,
// reviews the change, and delivers the result, or an error result when no
// review could be done. stdout carries nothing but the result; everything
// else goes to stderr. run nil means runner.Run. It returns the exit code:
// 0 delivered, 2 usage error, 3 no review possible, 4 a delivery failed.
func runAgent(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, run review.RunFunc) int {
	// No timestamps, like the progress lines opencode's runs write.
	logger := log.New(stderr, "", 0)
	in, parseErr := parseAgent(args, getenv)

	// A signal cancels the review with a cause that says why, and bounds the
	// delivery that follows. Delivery gets its own context because the
	// review's is cancelled by then.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	deliverCtx, stopDelivery := context.WithCancel(context.WithoutCancel(ctx))
	defer stopDelivery()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)
	var clock reviewClock
	go func() {
		select {
		case <-sigs:
		case <-deliverCtx.Done():
			return
		}
		logger.Printf("received a stop signal: cancelling the review and delivering the result")
		cancel(clock.stopCause())
		// Any delivery, one already under way included, ends within the
		// Job's 30-second grace period.
		select {
		case <-time.After(result.ShortDeadline):
			stopDelivery()
		case <-deliverCtx.Done():
		}
	}()

	// send delivers an encoded result to every target. After a signal (or
	// with the caller's context ended) delivery is short: one quick retry
	// within 20 seconds.
	send := func(data []byte) bool {
		if err := result.Deliver(deliverCtx, data, in.Target, stdout, ctx.Err() != nil); err != nil {
			logger.Printf("delivering the result: %s", redact.String(err.Error()))
			return false
		}
		return true
	}
	meta := result.Meta{PergentVersion: version, Base: in.Base, Head: in.Head,
		Provider: getenv("OPENCODE_PROVIDER"), Model: getenv("OPENCODE_MODEL")}
	// failWith delivers an error result, when there is a target, and returns
	// the exit code. A usage error is exit 2 whether or not delivery worked.
	failWith := func(e *result.Error) int {
		logger.Printf("pergent agent: %s: %s", e.Code, redact.String(e.Message))
		delivered := false
		if in.Target != (result.Target{}) {
			data, err := result.Encode(result.ErrorResult(meta, e.Code, e.Message))
			if err != nil {
				logger.Printf("encoding the error result: %v", err)
			} else {
				delivered = send(data)
			}
		}
		switch {
		case e.Code == result.CodeUsage:
			return 2
		case !delivered:
			return 4
		}
		return 3
	}

	if parseErr != nil {
		return failWith(parseErr)
	}
	for _, w := range in.Review.Warnings {
		logger.Printf("warning: %s", w)
	}
	if e := prepareAgent(&in, logger); e != nil {
		return failWith(e)
	}
	versionWarning, versionErr := checkOpencodeVersion(ctx)
	if versionErr != nil {
		return failWith(&result.Error{Code: result.CodeInternal, Message: versionErr.Error()})
	}
	if versionWarning != "" {
		logger.Printf("warning: %s", versionWarning)
	}

	meta.Started = clock.begin(in.Review.Timeout)
	meta.Rules = &result.Rules{BuiltIn: in.Rules.BuiltIn(), Entries: in.Rules.Entries(), BuiltInNames: in.builtInNames}
	var res result.Result
	if in.multiReview {
		var e *result.Error
		if res, e = runMultiReview(ctx, &in, meta, run, logger); e != nil {
			return failWith(e)
		}
	} else {
		res = reviewChange(ctx, &in, meta, run, logger)
	}

	data, err := result.Encode(res)
	if err != nil {
		// Even without checks and summaries the result is too large: the
		// receiver must still learn why there is no review.
		logger.Printf("encoding the result: %v", err)
		return failWith(&result.Error{Code: result.CodeInternal, Message: oversizeMessage})
	}
	if !send(data) {
		return 4
	}
	logger.Print("Done.")
	return 0
}

// reviewChange reviews the change and returns the result to deliver.
func reviewChange(ctx context.Context, in *agentInputs, meta result.Meta, run review.RunFunc, logger *log.Logger) result.Result {
	logger.Printf("Reviewing %d changed file(s) with %d skill(s), up to %d opencode runs at once, within %s",
		len(in.Files), len(in.Skills), in.Review.Concurrency, in.Review.Timeout)
	req := agentRequest(in, run)
	req.Previous = in.Previous
	req.Carried = in.Carried
	req.Description = in.Description
	req.KnowledgeBase = in.KnowledgeBase
	req.CIResults = in.CIResults
	req.SecurityFindings = in.SecurityFindings
	req.SkipSkillVerify = in.skipSkillVerify
	req.Linked = in.Linked
	req.Graph = in.Graph
	results := review.Run(ctx, req)
	meta.Finished = time.Now()
	meta.Budget = in.Review.Timeout
	logFailures(results, logger)
	res := result.Build(meta, results)
	res.Comment = agentComment(in, results, res, nil)
	return res
}

// agentRequest is the review request of agent mode: the change, the skills,
// the limits and the hardened sandbox.
func agentRequest(in *agentInputs, run review.RunFunc) review.Request {
	// Agent mode uses no platform token, so one left in the environment is
	// kept from opencode too.
	exclude := []string{"PERGENT_RESULT_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN"}
	return review.Request{
		Skills:       in.Skills,
		Diff:         in.Diff,
		RepoPath:     in.RepoPath,
		Budget:       in.Review.Timeout,
		Concurrency:  in.Review.Concurrency,
		MaxTurns:     in.Review.MaxTurns,
		ContextLimit: in.Review.ContextLimit,
		OutputLimit:  in.Review.OutputLimit,
		Compaction:   in.Review.Compaction,
		Dismissals:   in.Dismissals,
		CheckDeleted: in.Review.CheckDeleted,
		Rules:        in.Rules,
		Run:          run,
		Classifier:   &in.Classifier,
		Sandbox: review.Sandbox{
			Hardened:     true,
			Instructions: in.Instructions,
			ExcludeEnv:   exclude,
		},
	}
}

// logFailures logs every failure of the results.
func logFailures(results []review.SkillResult, logger *log.Logger) {
	for _, r := range results {
		for _, f := range r.Failures {
			logger.Print(failureLogLine(r.Skill, f))
		}
	}
}

// agentComment is the comment of res, built from results. names are the
// multi review's reviewers and judge, nil for a review.
func agentComment(in *agentInputs, results []review.SkillResult, res result.Result, names *render.MultiReviewNames) result.Comment {
	// The comment shows the IDs Build assigned.
	ids := map[string]string{}
	for _, s := range res.Skills {
		for _, f := range s.Findings {
			ids[f.Fingerprint] = f.ID
		}
	}
	return result.Comment{
		Markdown: output.FormatReviewWithinOptions(results, in.Files, in.MaxCommentSize,
			output.Options{IDs: ids, Commit: in.Head, Version: "v" + version, MultiReview: names}),
		FindingsBlock: output.FindingsBlock(results),
	}
}

// samePath reports whether a and b are the same path once made absolute and
// cleaned.
func samePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return absA == absB
}

// parseAgent parses the agent-mode flags. On a usage error the returned
// inputs still carry whatever delivery target could be parsed, so an error
// result can be delivered; an HTTP target is only set with its token.
func parseAgent(args []string, getenv func(string) string) (agentInputs, *result.Error) {
	var in agentInputs
	var (
		skills                                               stringSlice
		resultPath, resultURL, instructions                  string
		maxTurns, maxTokens, contextLimit, outputLimit, conc int
		timeout                                              time.Duration
		local, previousReview                                bool
		platformFlag, baseBranch                             string
		checkDeleted, noBuiltInRules, compaction             bool
		builtInRules                                         string
	)

	flags := flag.NewFlagSet("pergent agent", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&in.RepoPath, "repo-path", "", "Checkout of the head commit (required)")
	flags.StringVar(&in.Base, "base", "", "Merge-base commit SHA of the change (required)")
	flags.StringVar(&in.Head, "head", "", "Head commit SHA of the change; the checkout's HEAD must equal it (required)")
	flags.StringVar(&in.skillsDir, "skills-dir", "", "Directory of skills: *.md files and <name>/SKILL.md folders")
	flags.Var(&skills, "skill", "Preset name or path to skill .md file (repeatable)")
	flags.StringVar(&instructions, "instructions", "", "File passed to the agent as project instructions")
	flags.StringVar(&in.previousPath, "previous", "", "A previous agent result whose findings are attached per skill")
	flags.StringVar(&in.carriedPath, "carried", "", "A JSON file {\"<skill>\": [\"path\", ...]} of files a previous review covers, left out of this review")
	flags.StringVar(&in.dismissalsPath, "dismissals", getenv("PERGENT_DISMISSALS"), "A JSON file {\"<skill>\": [{\"file\", \"title\", \"severity\", \"reason\"}, ...]} of findings people rejected earlier, attached to the runs")
	flags.StringVar(&in.securityPath, "security-findings", getenv("PERGENT_SECURITY_FINDINGS"), "A file of the open security findings in the files of the change, attached to the review runs as data")
	flags.StringVar(&in.ciPath, "ci-results", getenv("PERGENT_CI_RESULTS"), "A file of the CI job results of the change, attached to the review runs as data")
	flags.StringVar(&in.graphPath, "graph", getenv("PERGENT_GRAPH"), "A pergent-graph/v1 file of the default branch, outside --repo-path")
	flags.StringVar(&in.rulesPath, "rules", getenv("PERGENT_RULES"), "A JSON list of path rules [{\"source\", \"path\", \"rule\" or \"off\"}, ...], outside --repo-path")
	flags.BoolVar(&noBuiltInRules, "no-built-in-rules", false, "Leave the built-in path rules out (default: on)")
	flags.StringVar(&builtInRules, "built-in-rules", "", "Comma-separated names of the only built-in path rules to load, such as go,yaml (default: all; $PERGENT_BUILT_IN_RULES)")
	flags.StringVar(&in.changePath, "change-description", getenv("PERGENT_CHANGE_DESCRIPTION"), "A file holding the change's title and description, attached to the review runs as data")
	flags.StringVar(&in.knowledgePath, "knowledge-base", getenv("PERGENT_KNOWLEDGE_BASE"), "A file of the documents linked from the change's description, attached to the review runs as data")
	flags.StringVar(&in.linkedPath, "linked-repos", getenv("PERGENT_LINKED_REPOS"), "A JSON file [{\"name\", \"path\", \"watched\", \"can_block\", \"error\"}, ...] of linked repositories the caller cloned; they are scrubbed, and only an impact run reads them")
	flags.BoolVar(&in.skipSkillVerify, "no-skill-verify", false, "Leave out each skill's verification run; the impact check still verifies")
	flags.BoolVar(&in.scrub, "scrub-instructions", false, "Delete every AGENTS.md, CLAUDE.md and CONTEXT.md in --repo-path before reviewing")
	flags.IntVar(&in.MaxCommentSize, "max-comment-size", 0, "Byte limit for the rendered comment (0: no limit)")
	flags.StringVar(&resultPath, "result", "", "Write the result JSON to this file, or - for stdout")
	flags.StringVar(&resultURL, "result-url", "", "POST the result JSON here, with PERGENT_RESULT_TOKEN as the bearer token")
	flags.IntVar(&maxTurns, "max-turns", 0, "Max agentic turns per opencode run (default 20)")
	flags.IntVar(&maxTokens, "max-tokens", 0, "Deprecated and ignored; see --context-limit")
	flags.IntVar(&contextLimit, "context-limit", 0, "Model context window in tokens, only for models opencode has no limits for")
	flags.IntVar(&outputLimit, "output-limit", 0, "Max output tokens of one model reply, thinking included, only for models opencode has no limits for; 64000 is enough for reviews (default: opencode's model registry)")
	flags.IntVar(&conc, "concurrency", 0, "Max opencode runs in flight at once (default 4)")
	flags.DurationVar(&timeout, "timeout", 0, "Max wall-clock time for the whole review (default 10m)")
	flags.BoolVar(&checkDeleted, "check-deleted", false, "Review deleted files and check what still uses deleted and renamed files (off by default)")
	flags.BoolVar(&compaction, "compaction", false, "Summarize the conversation and continue when the model's context is full (off by default; $PERGENT_COMPACTION)")
	flags.BoolVar(&in.multiReview, "multi-review", false, "Merge the --reviewer results into one result, with one judge run per skill on the OPENCODE_* model")
	flags.Var(&in.reviewerPaths, "reviewer", "A reviewer's agent result, outside --repo-path; repeat it in reviewer order (1 to 5)")
	flags.BoolVar(&in.noJudge, "no-judge", false, "With --multi-review: run no model; merge by file, line and title")
	flags.StringVar(&in.mrDismissalsPath, "mr-dismissals", "", "With --multi-review: a JSON file [{\"fingerprint\", \"severity\"}, ...] of the merge request's dismissals; a judge never links a finding one covers. Required unless --no-judge ([] for none)")
	// CI-mode flags, defined only to refuse them by name.
	flags.BoolVar(&local, "local", false, "CI mode only")
	flags.StringVar(&platformFlag, "platform", "", "CI mode only")
	flags.BoolVar(&previousReview, "previous-review", false, "CI mode only")
	flags.StringVar(&baseBranch, "base-branch", "", "CI mode only")

	parseErr := flags.Parse(args)

	// The delivery target first, so even a usage error can be delivered.
	in.Target = result.Target{Path: resultPath}
	token := getenv("PERGENT_RESULT_TOKEN")
	if resultURL != "" && token != "" {
		in.Target.URL, in.Target.Token = resultURL, token
	}

	usage := func(format string, a ...any) (agentInputs, *result.Error) {
		return in, &result.Error{Code: result.CodeUsage, Message: fmt.Sprintf(format, a...)}
	}

	if parseErr != nil {
		if errors.Is(parseErr, flag.ErrHelp) {
			flags.SetOutput(os.Stderr)
			flags.PrintDefaults()
		}
		return usage("%v", parseErr)
	}
	if flags.NArg() > 0 {
		return usage("unexpected argument %q", flags.Arg(0))
	}
	var ciFlags []string
	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) {
		set[f.Name] = true
		if ciOnlyFlags[f.Name] {
			ciFlags = append(ciFlags, "--"+f.Name)
		}
	})
	if len(ciFlags) > 0 {
		return usage("%s can't be used with pergent agent: CI mode only", strings.Join(ciFlags, ", "))
	}
	if in.multiReview {
		for _, n := range multiReviewRefused {
			if set[n] {
				return usage("--%s can't be used with --multi-review", n)
			}
		}
		// An env default is not the caller's choice for a judge Job.
		in.changePath, in.knowledgePath, in.ciPath, in.securityPath, in.linkedPath, in.graphPath = "", "", "", "", "", ""
		switch n := len(in.reviewerPaths); {
		case n == 0:
			return usage("--multi-review requires at least one --reviewer")
		case n > multireview.MaxReviewers:
			return usage("--multi-review takes at most %d --reviewer files, got %d", multireview.MaxReviewers, n)
		}
		if set["mr-dismissals"] && in.mrDismissalsPath == "" {
			return usage("--mr-dismissals is empty")
		}
		for i, p := range in.reviewerPaths {
			if p == "" {
				return usage("--reviewer %d is empty", i+1)
			}
			for j := range i {
				if samePath(in.reviewerPaths[j], p) {
					return usage("--reviewer %d and --reviewer %d name the same file", j+1, i+1)
				}
			}
		}
		// A judge must know every dismissal the comment applies: a forgotten
		// flag would read as "none", and a link could then hide a real
		// finding. --no-judge links nothing.
		if !in.noJudge && !set["mr-dismissals"] {
			return usage("--multi-review requires --mr-dismissals (an empty [] when the merge request has no dismissals)")
		}
	} else {
		for _, n := range []string{"reviewer", "no-judge", "mr-dismissals"} {
			if set[n] {
				return usage("--%s needs --multi-review", n)
			}
		}
	}
	if resultPath == "" && resultURL == "" {
		return usage("at least one of --result or --result-url is required")
	}
	if resultURL != "" && token == "" {
		return usage("--result-url requires PERGENT_RESULT_TOKEN")
	}
	for _, f := range []struct{ name, value string }{{"repo-path", in.RepoPath}, {"base", in.Base}, {"head", in.Head}} {
		if f.value == "" {
			return usage("--%s is required", f.name)
		}
	}
	if !commitSHA.MatchString(in.Base) {
		return usage("--base %q is not a full commit SHA (40 or 64 lowercase hex characters)", in.Base)
	}
	if !commitSHA.MatchString(in.Head) {
		return usage("--head %q is not a full commit SHA (40 or 64 lowercase hex characters)", in.Head)
	}
	if in.skillsDir == "" && len(skills) == 0 {
		return usage("no skills: pass --skills-dir or --skill")
	}
	in.skillValues = skills
	in.home, in.configHome = getenv("HOME"), getenv("XDG_CONFIG_HOME")
	if in.MaxCommentSize < 0 {
		return usage("--max-comment-size must be 0 or more, got %d", in.MaxCommentSize)
	}
	// --no-judge runs no model; it implies --multi-review here.
	if !in.noJudge && (getenv("OPENCODE_PROVIDER") == "" || getenv("OPENCODE_MODEL") == "") {
		return usage("agent mode requires OPENCODE_PROVIDER and OPENCODE_MODEL")
	}
	if _, err := config.ExtraEnvNames(getenv(config.ExtraEnvVar)); err != nil {
		return usage("%v", err)
	}
	if instructions != "" {
		abs, err := filepath.Abs(instructions)
		if err != nil {
			return usage("--instructions %s: %v", instructions, err)
		}
		in.Instructions = []string{abs}
	}

	rc, err := config.ResolveAgent(config.Options{
		MaxTurns:          maxTurns,
		MaxTokens:         maxTokens,
		ContextLimit:      contextLimit,
		OutputLimit:       outputLimit,
		Concurrency:       conc,
		ConcurrencySet:    set["concurrency"],
		Timeout:           timeout,
		CheckDeleted:      checkDeleted,
		CheckDeletedSet:   set["check-deleted"],
		NoBuiltInRules:    noBuiltInRules,
		NoBuiltInRulesSet: set["no-built-in-rules"],
		BuiltInRules:      builtInRules,
		BuiltInRulesSet:   set["built-in-rules"],
		Compaction:        compaction,
		CompactionSet:     set["compaction"],
	})
	if err != nil {
		return usage("%v", err)
	}
	in.Review = rc
	return in, nil
}

// prepareAgent checks the inputs against the checkout and fills in what the
// review needs from it: the skills, the diff between the commits, the default
// skip rules from the base commit and the previous findings. It runs the
// --scrub-instructions deletion, or refuses a checkout with nested
// instruction files. Its log lines go to logger.
func prepareAgent(in *agentInputs, logger *log.Logger) *result.Error {
	fail := func(code result.ErrorCode, format string, a ...any) *result.Error {
		return &result.Error{Code: code, Message: fmt.Sprintf(format, a...)}
	}

	if e := gitVersionError(platform.GitVersion()); e != nil {
		return e
	}

	root, e := checkoutRoot(in.RepoPath)
	if e != nil {
		return e
	}
	if e := trustedInputsOutside(root, in); e != nil {
		return e
	}

	skills, e := loadAgentSkills(in.skillsDir, in.skillValues)
	if e != nil {
		return e
	}
	in.Skills = skills
	for _, path := range in.Instructions {
		f, err := os.Open(path)
		if err == nil {
			var info os.FileInfo
			info, err = f.Stat()
			f.Close()
			if err == nil && !info.Mode().IsRegular() {
				err = errors.New("not a regular file")
			}
		}
		if err != nil {
			return fail(result.CodeUsage, "--instructions %s: %v", path, err)
		}
	}

	for _, sha := range []string{in.Base, in.Head} {
		if _, err := git(root, "cat-file", "-e", sha+"^{commit}"); err != nil {
			return fail(result.CodeCommitMissing, "commit %s is not in the checkout", sha)
		}
	}
	got, err := git(root, "rev-parse", "HEAD")
	if err != nil {
		// Both commits exist, so this is an unborn HEAD (an orphan branch with
		// no commit yet): the checkout is not at --head.
		return fail(result.CodeHeadMismatch, "the checkout's HEAD is not a commit, want --head %s", in.Head)
	}
	if got = strings.TrimSpace(got); got != in.Head {
		return fail(result.CodeHeadMismatch, "the checkout's HEAD is %s, not --head %s", got, in.Head)
	}

	if e := handleInstructionFiles(root, in.scrub, logger); e != nil {
		return e
	}
	if e := deleteDeniedFiles(root, logger); e != nil {
		return e
	}

	d, files, err := platform.CommitDiff(root, in.Base, in.Head)
	if err != nil {
		return fail(result.CodeDiffFailed, "%v", err)
	}
	in.Diff, in.Files = d, files

	in.Classifier = baseClassifier(root, in.Base)

	if in.previousPath != "" {
		in.Previous = readPrevious(in.previousPath, logger)
	}
	if in.carriedPath != "" {
		in.Carried = readCarried(in.carriedPath, logger)
	}
	if in.dismissalsPath != "" {
		in.Dismissals = readDismissals(in.dismissalsPath, logger)
		logDismissals(in.Dismissals, logger)
	}
	if in.mrDismissalsPath != "" {
		// Never a warning: with a dismissal the judge does not know of, a
		// link could join a finding render will dismiss, a false pass.
		ds, err := readMRDismissals(in.mrDismissalsPath)
		if err != nil {
			return fail(result.CodeUsage, "--mr-dismissals %s: %v", in.mrDismissalsPath, err)
		}
		in.mrDismissals = ds
		logger.Printf("merge request dismissals: %d", len(ds))
	}
	in.Description = readInputFile(in.changePath, "--change-description", "change description", logger)
	in.KnowledgeBase = readInputFile(in.knowledgePath, "--knowledge-base", "knowledge base", logger)
	in.CIResults = readInputFile(in.ciPath, "--ci-results", "ci results", logger)
	in.SecurityFindings = readInputFile(in.securityPath, "--security-findings", "security findings", logger)
	in.Graph = readGraph(in.graphPath, logger)
	// The rule list is trusted and checked like the skills: one that can't
	// be used stops the review, which must never run without its rules.
	var team []rule.Entry
	if in.rulesPath != "" {
		var err error
		if team, err = readRulesList(in.rulesPath); err != nil {
			return fail(result.CodeUsage, "%s", rulesFlagError(in.rulesPath, err))
		}
	}
	var builtIns []rule.Entry
	builtIns, in.builtInNames = builtInList(in.Review, logger)
	in.Rules = rule.NewResolverWith(team, builtIns)
	if in.rulesPath != "" || in.Review.BuiltInRules != nil {
		logger.Printf("rules: %d entries, built-in rules %s", in.Rules.Entries(), builtInState(in.Rules, in.builtInNames))
	}
	if in.linkedPath != "" {
		repos, err := readLinkedRepos(in.linkedPath, logger)
		if err != nil {
			// The skills still run; the impact check is failed.
			repos = failedLinks(in.linkedPath, err, logger)
		}
		repos, err = linkedOutside(root, repos, in, logger)
		if err != nil {
			return fail(result.CodeUsage, "%v", err)
		}
		// Before any run starts. A failure marks the entry, never the review.
		in.Linked = scrubLinked(repos, func(rel string) bool { return config.ReadDenied(rel, true) }, logger)
		logLinked(in.Linked, logger)
		// The name is reserved only while there are links to check.
		if len(in.Linked) > 0 {
			for _, s := range in.Skills {
				if s.Name == review.ImpactSkill {
					return fail(result.CodeUsage, "a skill named %q is not allowed while linked repositories are given: the name is the check across them", review.ImpactSkill)
				}
			}
		}
	}
	return nil
}

// gitVersionError checks git's version, as platform.GitVersion returns it:
// agent mode refuses a git older than 2.40, which ignores GIT_ATTR_SOURCE and
// so would let a change's own .gitattributes hide its files from the review.
func gitVersionError(version string, major, minor int, err error) *result.Error {
	if err != nil {
		return &result.Error{Code: result.CodeInternal, Message: err.Error()}
	}
	if major < 2 || (major == 2 && minor < minGitMinor) {
		return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf(
			"agent mode needs git 2.40 or newer (found %s) so default skip rules come from the base commit", version)}
	}
	return nil
}

// trustedInputsOutside refuses a trusted input (--instructions, --skills-dir,
// a path --skill, --previous, --carried, --dismissals, --change-description,
// --knowledge-base, --ci-results, --security-findings, --linked-repos,
// --graph, --rules, each --reviewer, --mr-dismissals) that resolves to
// somewhere inside the checkout: the change under review could have written
// it. A --skills-dir above the checkout is refused too, since LoadDir would
// read the checkout's top-level files as skills. So are a --result file in the
// checkout, where the change could have planted a symlink at its .tmp file,
// and a $HOME or $XDG_CONFIG_HOME in it, from which opencode loads its global
// config and plugins whatever OPENCODE_DISABLE_PROJECT_CONFIG says.
func trustedInputsOutside(root string, in *agentInputs) *result.Error {
	if p := in.Target.Path; p != "" && p != "-" {
		if e := resultPathError(root, p); e != nil {
			// The error result must not be written there either.
			in.Target.Path = ""
			return e
		}
	}

	inputs := trustedInputs(in)
	for _, i := range inputs {
		resolved, err := resolvePath(i.path)
		if err != nil {
			return &result.Error{Code: result.CodeUsage, Message: fmt.Sprintf("%s %s: %v", i.flag, i.path, err)}
		}
		if within(root, resolved) || (i.flag == "--skills-dir" && within(resolved, root)) {
			return &result.Error{Code: result.CodeUsage, Message: fmt.Sprintf(
				"%s %s is inside --repo-path: agent mode never reads trusted inputs from the checkout", i.flag, i.path)}
		}
	}
	return nil
}

// trustedInput is a path the caller passed in, with the flag that named it.
type trustedInput struct{ flag, path string }

// trustedInputs lists every trusted input path of in, and the global config
// directories opencode reads.
func trustedInputs(in *agentInputs) []trustedInput {
	var inputs []trustedInput
	for _, p := range in.Instructions {
		inputs = append(inputs, trustedInput{"--instructions", p})
	}
	if in.skillsDir != "" {
		inputs = append(inputs, trustedInput{"--skills-dir", in.skillsDir})
	}
	for _, v := range in.skillValues {
		if skill.IsFilePath(v) {
			inputs = append(inputs, trustedInput{"--skill", v})
		}
	}
	if in.previousPath != "" {
		inputs = append(inputs, trustedInput{"--previous", in.previousPath})
	}
	if in.carriedPath != "" {
		inputs = append(inputs, trustedInput{"--carried", in.carriedPath})
	}
	if in.dismissalsPath != "" {
		inputs = append(inputs, trustedInput{"--dismissals", in.dismissalsPath})
	}
	if in.changePath != "" {
		inputs = append(inputs, trustedInput{"--change-description", in.changePath})
	}
	if in.knowledgePath != "" {
		inputs = append(inputs, trustedInput{"--knowledge-base", in.knowledgePath})
	}
	if in.ciPath != "" {
		inputs = append(inputs, trustedInput{"--ci-results", in.ciPath})
	}
	if in.securityPath != "" {
		inputs = append(inputs, trustedInput{"--security-findings", in.securityPath})
	}
	if in.linkedPath != "" {
		inputs = append(inputs, trustedInput{"--linked-repos", in.linkedPath})
	}
	if in.graphPath != "" {
		inputs = append(inputs, trustedInput{"--graph", in.graphPath})
	}
	if in.rulesPath != "" {
		inputs = append(inputs, trustedInput{"--rules", in.rulesPath})
	}
	for i, p := range in.reviewerPaths {
		inputs = append(inputs, trustedInput{fmt.Sprintf("--reviewer %d", i+1), p})
	}
	if in.mrDismissalsPath != "" {
		inputs = append(inputs, trustedInput{"--mr-dismissals", in.mrDismissalsPath})
	}
	if in.home != "" {
		inputs = append(inputs, trustedInput{"$HOME", in.home})
	}
	if in.configHome != "" {
		inputs = append(inputs, trustedInput{"$XDG_CONFIG_HOME", in.configHome})
	}
	return inputs
}

// resultPathError refuses a --result file that is in the checkout, or whose
// name or <name>.tmp is a symlink: writing the file follows <name>.tmp, and
// the change could have committed both as links out of the checkout. Only the
// directory is resolved, so the final component is never followed.
func resultPathError(root, p string) *result.Error {
	usage := func(format string, a ...any) *result.Error {
		return &result.Error{Code: result.CodeUsage, Message: fmt.Sprintf(format, a...)}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return usage("--result %s: %v", p, err)
	}
	dir, err := resolvePath(filepath.Dir(abs))
	if err != nil {
		return usage("--result %s: %v", p, err)
	}
	if within(root, filepath.Join(dir, filepath.Base(abs))) {
		return usage("--result %s is inside --repo-path: agent mode never writes the result into the checkout", p)
	}
	for _, name := range []string{abs, abs + ".tmp"} {
		if info, err := os.Lstat(name); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return usage("--result %s: %s is a symlink, which writing the result would follow", p, name)
		}
	}
	return nil
}

// resolvePath makes path absolute and follows symlinks in as much of it as
// exists, so a missing file under a symlinked directory still resolves.
func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rest := ""
	for dir := abs; ; dir = filepath.Dir(dir) {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest), nil
		}
		if filepath.Dir(dir) == dir {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// within reports whether path is dir or below it. Both must be clean and
// absolute.
func within(dir, path string) bool { return checkout.Within(dir, path) }

// loadAgentSkills loads --skills-dir, then each --skill. Duplicate names are a
// usage error: the caller resolves library-versus-repo overrides.
func loadAgentSkills(dir string, values []string) ([]skill.Skill, *result.Error) {
	invalid := func(err error) *result.Error {
		return &result.Error{Code: result.CodeSkillsInvalid, Message: err.Error()}
	}
	var skills []skill.Skill
	if dir != "" {
		loaded, err := skill.LoadDir(dir)
		if err != nil {
			return nil, invalid(fmt.Errorf("--skills-dir %s: %w", dir, err))
		}
		skills = append(skills, loaded...)
	}
	for _, v := range values {
		s, err := skill.Resolve(v)
		if err != nil {
			return nil, invalid(fmt.Errorf("--skill %s: %w", v, err))
		}
		skills = append(skills, s)
	}
	if len(skills) == 0 {
		return nil, &result.Error{Code: result.CodeUsage, Message: "no skills: --skills-dir " + dir + " has none"}
	}
	if err := skill.CheckUnique(skills); err != nil {
		return nil, &result.Error{Code: result.CodeUsage, Message: err.Error()}
	}
	return skills, nil
}

// checkoutRoot returns repoPath with symlinks resolved, after checking it is
// the top of a git work tree. A subdirectory is refused: instruction files
// above it would escape the scrub, and diff paths are relative to the top.
func checkoutRoot(repoPath string) (string, *result.Error) {
	missing := &result.Error{Code: result.CodeCheckoutMissing, Message: fmt.Sprintf("--repo-path %s is not a git work tree", repoPath)}
	out, err := git(repoPath, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		// git's own reason, e.g. a missing directory or an ownership refusal.
		missing.Message += ": " + err.Error()
		return "", missing
	}
	if strings.TrimSpace(out) != "true" {
		return "", missing
	}
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return "", missing
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", missing
	}
	top, err := git(repoPath, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", missing
	}
	topReal, err := filepath.EvalSymlinks(strings.TrimSpace(top))
	if err != nil || topReal != root {
		return "", &result.Error{Code: result.CodeCheckoutMissing, Message: fmt.Sprintf("--repo-path %s is not the top of its git work tree", repoPath)}
	}
	return root, nil
}

// deleteDeniedFiles deletes every file in the checkout that the read rules
// deny (checkout.DeniedFiles: judged in lower case, tracked or not, only the
// root's .git skipped). The read rules stop opencode's read tool, but its grep
// and glob don't apply them, and grep searches hidden files: a committed
// config/prod.env would be searchable. The diff compares commits, so the
// change to such a file is still reviewed. A file that can't be deleted, or a
// directory that can't be read, stops the review: what is in it would stay
// searchable.
func deleteDeniedFiles(root string, logger *log.Logger) *result.Error {
	files, unreadable, err := checkout.DeniedFiles(root, func(rel string) bool { return config.ReadDenied(rel, true) })
	if err != nil {
		return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf("looking for files the read rules deny: %v", err)}
	}
	if len(unreadable) > 0 {
		return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf(
			"looking for files the read rules deny: cannot read the directories %s", quoteAll(unreadable))}
	}
	for _, rel := range files {
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil && !os.IsNotExist(err) {
			return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf("deleting %q, a file the read rules deny: %v", rel, err)}
		}
		logger.Printf("deleted %q: the read rules deny it", rel)
	}
	return nil
}

// handleInstructionFiles keeps opencode from loading instructions from the
// checkout, or reading beyond it through symlinks.
//
// With scrub, every instruction file is deleted, the root's included, and so
// is every symlink whose target is outside the checkout, or inside it but a
// file the read rules deny ("safe.txt -> prod.env": the rules match the name
// that is read, not where a link leads). Without it, pergent refuses any
// instruction file below the root, any symlink to the root itself (through
// "sub -> ." opencode would find the root's AGENTS.md as sub/AGENTS.md), and
// any such symlink ("x -> /proc/self/environ", "up -> ..").
func handleInstructionFiles(root string, scrub bool, logger *log.Logger) *result.Error {
	scan, err := checkout.Scan(root, func(rel string) bool { return config.ReadDenied(rel, true) })
	if err != nil {
		return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf("looking for instruction files in the checkout: %v", err)}
	}
	if len(scan.Unreadable) > 0 {
		// Whatever is in them might be a link the scan did not see.
		return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf(
			"looking for instruction files in the checkout: cannot read the directories %s", quoteAll(scan.Unreadable))}
	}
	if scrub {
		deleted := map[string]bool{}
		for _, rel := range scan.Instructions {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf("--scrub-instructions: deleting %q: %v", rel, err)}
			}
			deleted[rel] = true
			logger.Printf("--scrub-instructions: deleted %q", rel)
		}
		for _, l := range append(append([]checkout.Link(nil), scan.Outside...), scan.Denied...) {
			if deleted[l.Path] {
				continue // a symlink named like an instruction file, already gone
			}
			if err := checkout.Remove(root, l); err != nil {
				return &result.Error{Code: result.CodeInternal, Message: fmt.Sprintf("--scrub-instructions: deleting symlink %q: %v", l.Path, err)}
			}
			logger.Printf("--scrub-instructions: deleted symlink %q -> %q", l.Path, l.Target)
		}
		return nil
	}

	var problems []string
	var nested []string
	for _, rel := range scan.Instructions {
		if strings.Contains(rel, "/") {
			nested = append(nested, rel)
		}
	}
	if len(nested) > 0 {
		problems = append(problems, fmt.Sprintf(
			"the checkout has instruction files below its root, which the agent would load: %s (pass --scrub-instructions to delete them)",
			quoteAll(nested)))
	}
	if len(scan.ToRoot) > 0 {
		problems = append(problems, fmt.Sprintf(
			"the checkout has symlinks to its root, through which the agent would load the root's instruction files: %s",
			quoteAll(scan.ToRoot)))
	}
	if len(scan.Outside) > 0 {
		problems = append(problems, fmt.Sprintf(
			"the checkout has symlinks to outside it, through which the agent could read beyond the checkout: %s (pass --scrub-instructions to delete them)",
			quoteLinks(scan.Outside)))
	}
	if len(scan.Denied) > 0 {
		problems = append(problems, fmt.Sprintf(
			"the checkout has symlinks to files the read rules deny, through which the agent could read them: %s (pass --scrub-instructions to delete them)",
			quoteLinks(scan.Denied)))
	}
	if len(problems) > 0 {
		return &result.Error{Code: result.CodeUntrustedInstructions, Message: strings.Join(problems, "; ")}
	}
	return nil
}

// quoteLinks formats links taken from the checkout as "path" -> "text",
// comma-separated.
func quoteLinks(links []checkout.Link) string {
	quoted := make([]string, len(links))
	for i, l := range links {
		quoted[i] = fmt.Sprintf("%q -> %q", l.Path, l.Target)
	}
	return strings.Join(quoted, ", ")
}

// quoteAll formats names taken from the checkout with %q, comma-separated.
func quoteAll(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = strconv.Quote(n)
	}
	return strings.Join(quoted, ", ")
}

// baseClassifier builds the default skip rules from the base commit, never
// the working tree: .gitattributes as it was at base, and a generated-file
// header only when the base version of the file already had it.
func baseClassifier(root, base string) diff.Classifier {
	attrs, err := git(root, "show", base+":.gitattributes")
	if err != nil {
		attrs = ""
	}
	return diff.NewClassifierFrom([]byte(attrs), func(path string) bool {
		content, err := git(root, "show", base+":"+path)
		if err != nil {
			return false // not at base: a new file is reviewed
		}
		return scope.HasGeneratedHeader(content)
	})
}

// readPrevious reads a previous agent result's findings per skill. An
// unreadable file or one from another schema version is a first review.
func readPrevious(path string, logger *log.Logger) map[string][]finding.Finding {
	data, err := os.ReadFile(path)
	if err != nil {
		logger.Printf("warning: ignoring --previous: %v", err)
		return nil
	}
	var r result.Result
	if err := json.Unmarshal(data, &r); err != nil {
		logger.Printf("warning: ignoring --previous %s: %v", path, err)
		return nil
	}
	if r.SchemaVersion != result.SchemaVersion {
		logger.Printf("warning: ignoring --previous %s: schema_version %d, want %d", path, r.SchemaVersion, result.SchemaVersion)
		return nil
	}
	previous := make(map[string][]finding.Finding)
	for _, s := range r.Skills {
		for _, f := range s.Findings {
			previous[s.Name] = append(previous[s.Name], finding.Finding{
				File:         f.File,
				Line:         f.Line,
				Severity:     finding.Severity(f.Severity),
				Title:        f.Title,
				Explanation:  f.Explanation,
				SuggestedFix: f.SuggestedFix,
				Fingerprint:  f.Fingerprint,
				// Only the impact check has callers, so a skill's is not read.
				Linked: callerFor(s.Name, f.Linked),
			})
		}
	}
	return previous
}

// callerFor is the caller of a previous finding of skill name: kept only for
// the impact check's own.
func callerFor(name string, c *finding.Caller) *finding.Caller {
	if name != review.ImpactSkill {
		return nil
	}
	return c
}

// readCarried reads the files a previous review covers, per skill name. An
// unreadable or malformed file carries nothing, so every file is reviewed.
func readCarried(path string, logger *log.Logger) map[string][]string {
	data, err := os.ReadFile(path)
	if err != nil {
		logger.Printf("warning: ignoring --carried: %v", err)
		return nil
	}
	var carried map[string][]string
	if err := json.Unmarshal(data, &carried); err != nil {
		logger.Printf("warning: ignoring --carried %s: %v", path, err)
		return nil
	}
	return carried
}

// readDismissals reads the findings people rejected earlier, per skill name.
// An unreadable or malformed file gives none, so the review goes on without
// them.
func readDismissals(path string, logger *log.Logger) map[string][]finding.Rejected {
	data, err := os.ReadFile(path)
	if err != nil {
		logger.Printf("warning: ignoring --dismissals: %v", err)
		return nil
	}
	var dismissals map[string][]finding.Rejected
	if err := json.Unmarshal(data, &dismissals); err != nil {
		logger.Printf("warning: ignoring --dismissals %s: %v", path, err)
		return nil
	}
	return dismissals
}

// readMRDismissals reads the merge request's dismissals: a JSON list of
// {"fingerprint", "severity"}, severity blocking or suggestion. An empty list
// is none. Any other file is an error, never ignored.
func readMRDismissals(path string) ([]render.Dismissal, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading: %w", pathCause(err))
	}
	var rows []struct {
		Fingerprint string `json:"fingerprint"`
		Severity    string `json:"severity"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("decoding: %w", err)
	}
	var ds []render.Dismissal
	for i, r := range rows {
		if r.Fingerprint == "" {
			return nil, fmt.Errorf("dismissal %d has no fingerprint", i+1)
		}
		if r.Severity != "blocking" && r.Severity != "suggestion" {
			return nil, fmt.Errorf("dismissal %d has severity %q, want blocking or suggestion", i+1, r.Severity)
		}
		ds = append(ds, render.Dismissal{Fingerprint: r.Fingerprint, Severity: r.Severity})
	}
	return ds, nil
}

// readInputFile reads one of the optional text inputs: flagName names it in the
// warning and name in the log. An empty path gives "". A review is still worth
// running without the file, so a failure is a warning.
func readInputFile(path, flagName, name string, logger *log.Logger) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		logger.Printf("warning: ignoring %s: %v", flagName, err)
		return ""
	}
	logger.Printf("%s: %d bytes", name, len(data))
	return string(data)
}

// logDismissals logs how many rejected findings each skill got, skills sorted
// by name; nothing when there are none.
func logDismissals(dismissals map[string][]finding.Rejected, logger *log.Logger) {
	var names []string
	for name, rejected := range dismissals {
		if len(rejected) > 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("%s=%d", name, len(dismissals[name]))
	}
	logger.Printf("dismissals: %s", strings.Join(parts, " "))
}

// git runs git in repo with explicit arguments and returns its stdout. The
// error carries git's stderr.
func git(repo string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}
