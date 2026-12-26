package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gopaytech/pergent/internal/config"
	"github.com/gopaytech/pergent/internal/finding"
	"github.com/gopaytech/pergent/internal/output"
	"github.com/gopaytech/pergent/internal/platform"
	"github.com/gopaytech/pergent/internal/redact"
	"github.com/gopaytech/pergent/internal/review"
	"github.com/gopaytech/pergent/internal/runner"
	"github.com/gopaytech/pergent/internal/skill"
	"github.com/gopaytech/pergent/render"
)

// version is the release without its "v". The release image sets it from the
// tag at build time, so it can't go stale; hosts compare it.
var version = "dev"

// checkOpencodeVersion is a variable so tests that do not test the check can
// replace it.
var checkOpencodeVersion = runner.CheckOpencodeVersion

func main() {
	setupLogging(os.Stderr)
	if len(os.Args) > 1 && os.Args[1] == "agent" {
		agentMain(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "scan" {
		scanMain(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "actor-run" {
		actorRunMain(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "graph" {
		os.Exit(graphMain(os.Args[2:], os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("pergent", version)
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	var skills stringSlice
	var platformFlag string
	var maxTurns int
	var maxTokens int
	var contextLimit, outputLimit int
	var concurrency int
	var timeout time.Duration
	var repoPath string
	var localMode bool
	var baseBranch string
	var testMode bool
	var previousReview bool
	var checkDeleted, compaction bool
	var usageFile string
	var graphFile string
	var rulesFile string
	var noBuiltInRules bool
	var builtInRules string

	flag.Var(&skills, "skill", "Preset name or path to skill .md file (repeatable)")
	flag.StringVar(&platformFlag, "platform", "", "Platform: github or gitlab")
	flag.IntVar(&maxTurns, "max-turns", 0, "Max agentic turns per opencode run (default 20)")
	flag.IntVar(&maxTokens, "max-tokens", 0, "Deprecated and ignored; see --context-limit")
	flag.IntVar(&contextLimit, "context-limit", 0, "Model context window in tokens, only for models opencode has no limits for (default: opencode's model registry)")
	flag.IntVar(&outputLimit, "output-limit", 0, "Max output tokens of one model reply, thinking included, only for models opencode has no limits for; 64000 is enough for reviews (default: opencode's model registry)")
	flag.IntVar(&concurrency, "concurrency", 0, "Max opencode runs in flight at once, across all skills and batches (default 4)")
	flag.DurationVar(&timeout, "timeout", 0, "Max wall-clock time for the whole review (default 10m)")
	flag.StringVar(&repoPath, "repo-path", "", "Path to repo root (default .)")
	flag.BoolVar(&localMode, "local", false, "Local mode: diff from git, output to stdout, no platform")
	flag.StringVar(&baseBranch, "base-branch", "", "Base branch for git diff (default main in local mode)")
	flag.BoolVar(&testMode, "test", false, "Test opencode connection by sending a hello prompt")
	flag.BoolVar(&previousReview, "previous-review", false, "Attach pergent's previous review comment as context (platform mode only)")
	flag.BoolVar(&checkDeleted, "check-deleted", false, "Review deleted files and check what still uses deleted and renamed files (off by default)")
	flag.BoolVar(&compaction, "compaction", false, "Summarize the conversation and continue when the model's context is full (off by default; $PERGENT_COMPACTION)")
	flag.StringVar(&usageFile, "usage-file", "", "Write each opencode run's tokens, steps and tool use as JSON to this file (off by default)")
	flag.StringVar(&graphFile, "graph", os.Getenv("PERGENT_GRAPH"), "A pergent-graph/v1 file of the default branch; each batch run gets the callers and callees of the code it changes (off by default)")
	flag.StringVar(&rulesFile, "rules", os.Getenv("PERGENT_RULES"), "A JSON list of path rules, in place of .pergent/rules.yaml from the base branch")
	flag.BoolVar(&noBuiltInRules, "no-built-in-rules", false, "Leave the built-in path rules out (default: on)")
	flag.StringVar(&builtInRules, "built-in-rules", "", "Comma-separated names of the only built-in path rules to load, such as go,yaml (default: all; $PERGENT_BUILT_IN_RULES)")
	flag.Parse()

	previousReviewSet, concurrencySet, checkDeletedSet, noBuiltInRulesSet, builtInRulesSet := false, false, false, false, false
	compactionSet := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "built-in-rules":
			builtInRulesSet = true
		case "no-built-in-rules":
			noBuiltInRulesSet = true
		case "check-deleted":
			checkDeletedSet = true
		case "compaction":
			compactionSet = true
		case "previous-review":
			previousReviewSet = true
		case "concurrency":
			concurrencySet = true
		}
	})

	if testMode {
		runTest(ctx)
		return
	}

	cfg, err := config.Resolve(config.Options{
		Skills:            skills,
		Platform:          platformFlag,
		MaxTurns:          maxTurns,
		MaxTokens:         maxTokens,
		ContextLimit:      contextLimit,
		OutputLimit:       outputLimit,
		Concurrency:       concurrency,
		ConcurrencySet:    concurrencySet,
		Timeout:           timeout,
		RepoPath:          repoPath,
		Local:             localMode,
		BaseBranch:        baseBranch,
		PreviousReview:    previousReview,
		PreviousReviewSet: previousReviewSet,
		CheckDeleted:      checkDeleted,
		CheckDeletedSet:   checkDeletedSet,
		NoBuiltInRules:    noBuiltInRules,
		NoBuiltInRulesSet: noBuiltInRulesSet,
		BuiltInRules:      builtInRules,
		BuiltInRulesSet:   builtInRulesSet,
		Compaction:        compaction,
		CompactionSet:     compactionSet,
	})
	if err != nil {
		log.Fatalf("config error: %v", err)
	}
	for _, w := range cfg.Warnings {
		log.Printf("warning: %s", w)
	}
	if cfg.Compaction && !config.GeneratesConfig() {
		log.Print("Warning: --compaction has no effect: opencode runs with its own config")
	}
	versionWarning, versionErr := checkOpencodeVersion(ctx)
	if versionErr != nil {
		log.Fatalf("config error: %v", versionErr)
	}
	if versionWarning != "" {
		log.Printf("warning: %s", versionWarning)
	}

	var loadedSkills []skill.Skill
	for _, value := range cfg.Skills {
		s, err := skill.Resolve(value)
		if err != nil {
			log.Fatalf("loading skill %s: %v", value, err)
		}
		loadedSkills = append(loadedSkills, s)
	}

	// Gather diff
	var diff string
	var changedFiles []string
	var plat platform.Platform
	var description string

	if cfg.Local {
		diff, changedFiles, err = platform.LocalDiff(cfg.RepoPath, "origin/"+cfg.BaseBranch)
		if err != nil {
			log.Fatalf("local git diff failed: %v", err)
		}
	} else {
		plat = newPlatform(cfg)
		diff, changedFiles, err = gatherDiff(cfg, plat)
		if err != nil {
			log.Fatalf("gathering diff: %v", err)
		}
		description = changeDescription(plat)
	}

	const marker = "<!-- pergent -->"

	var prevCommentID int64
	var prevLookupFailed bool
	var previous map[string][]finding.Finding
	if cfg.PreviousReview {
		var prevBody string
		var lookupErr error
		prevCommentID, prevBody, lookupErr = plat.FindComment(marker)
		if lookupErr != nil {
			prevLookupFailed = true
			log.Printf("warning: could not fetch previous review comment: %v", lookupErr)
		} else {
			previous = previousFindings(prevBody)
		}
	}

	// Before any run: delete symlinks that leave the checkout and files the
	// read rules deny (platform mode only; --local never deletes). A problem
	// here is a warning, not a stop.
	scrubCheckout(cfg, log.Default())

	// The rules come from the base branch, never from the change. One that
	// can't be used stops the review; one that can't be read at all gives
	// the built-ins only and a note.
	rules, rulesNote, err := ciRules(cfg, rulesFile, log.Default())
	if err != nil {
		log.Fatalf("loading rules: %v", err)
	}

	// Review the change with every skill. A failed review is reported in the
	// comment and the log but doesn't fail the job; only setup errors above
	// exit non-zero.
	fmt.Fprintf(os.Stderr, "Reviewing with %d skill(s), up to %d opencode runs at once, within %s\n", len(loadedSkills), cfg.Concurrency, cfg.Timeout)
	results := review.Run(ctx, review.Request{
		Skills:       loadedSkills,
		Diff:         diff,
		RepoPath:     cfg.RepoPath,
		Budget:       cfg.Timeout,
		Concurrency:  cfg.Concurrency,
		MaxTurns:     cfg.MaxTurns,
		ContextLimit: cfg.ContextLimit,
		OutputLimit:  cfg.OutputLimit,
		Compaction:   cfg.Compaction,
		Previous:     previous,
		Description:  description,
		CheckDeleted: cfg.CheckDeleted,
		Graph:        readGraph(graphFile, log.Default()),
		Rules:        rules,
	})
	failed := 0
	for _, r := range results {
		if r.Verdict != review.Failed {
			continue
		}
		failed++
		for _, f := range r.Failures {
			log.Print(failureLogLine(r.Skill, f))
		}
	}
	if failed > 0 {
		log.Printf("%d of %d skill reviews failed; the failures are reported in the review comment", failed, len(results))
	}

	if usageFile != "" {
		if err := writeUsageFile(usageFile, results); err != nil {
			log.Printf("warning: could not write the usage file: %v", err)
		}
	}

	// A comment over the platform's size limit would fail to post, so it is
	// shrunk to fit; local mode prints it whole.
	opts := commentOptions(cfg)
	opts.HeaderNote = rulesNote
	comment := output.FormatReviewWithinOptions(results, changedFiles, commentLimit(cfg.Platform), opts)

	if cfg.Local {
		fmt.Print(comment)
		return
	}

	// Post or update comment
	commentID := prevCommentID
	if !cfg.PreviousReview || prevLookupFailed {
		commentID = commentToUpdate(plat, marker, commentLookupRetryDelay)
	}

	if commentID != 0 {
		fmt.Fprintf(os.Stderr, "Updating existing comment %d\n", commentID)
		if err := plat.UpdateComment(commentID, comment); err != nil {
			log.Fatalf("updating comment: %v", err)
		}
	} else {
		fmt.Fprintf(os.Stderr, "Creating new comment\n")
		if err := plat.CreateComment(comment); err != nil {
			log.Fatalf("creating comment: %v", err)
		}
	}

	fmt.Fprintf(os.Stderr, "Done.\n")
}

// commentLookupRetryDelay is how long commentToUpdate waits before it looks
// for pergent's comment a second time.
var commentLookupRetryDelay = 3 * time.Second

// commentToUpdate returns the ID of pergent's own comment, 0 when there is
// none. A failed lookup is tried once more after delay (a blip is the usual
// cause); if it fails again the review is posted as a new comment anyway,
// because a visible new result beats a stale one, and the log says a
// duplicate may appear.
func changeDescription(plat platform.Platform) string {
	description, err := plat.FetchChangeDescription()
	if err != nil {
		log.Printf("warning: reviewing without the change's title and description: %v", err)
		return ""
	}
	log.Printf("change description: %d bytes", len(description))
	return description
}

func commentToUpdate(plat platform.Platform, marker string, delay time.Duration) int64 {
	id, _, err := plat.FindComment(marker)
	if err != nil {
		log.Printf("warning: could not search for existing comment: %v; trying once more in %s", err, delay)
		time.Sleep(delay)
		id, _, err = plat.FindComment(marker)
	}
	if err != nil {
		log.Printf("warning: could not search for existing comment: %v; posting a new comment, so a duplicate may appear", err)
		return 0
	}
	return id
}

// commentLimit is the most characters a platform accepts in one comment
// (0, no limit, in local mode). It is applied in bytes, which never count
// fewer than characters.
func commentLimit(platform string) int {
	switch platform {
	case "github":
		return 65536
	case "gitlab":
		return 1000000
	}
	return 0
}

// commentOptions names the reviewed commit and links findings to the
// platform's file view. Local mode has neither: no links, and no commit.
func commentOptions(cfg config.Config) output.Options {
	o := output.Options{Version: "v" + version}
	if cfg.Local {
		return o
	}
	switch cfg.Platform {
	case "github":
		o.Commit = cfg.GitHub.HeadSHA
		o.FileURL = render.GitHubFileURL(cfg.GitHub.WebURL, cfg.GitHub.HeadSHA)
	case "gitlab":
		o.Commit = cfg.GitLab.HeadSHA
		o.FileURL = render.GitLabFileURL(cfg.GitLab.WebURL, cfg.GitLab.HeadSHA)
	}
	return o
}

// failureLogLine renders a failed batch for the CI log, with the files it
// left unreviewed.
func failureLogLine(skillName string, f review.BatchFailure) string {
	if len(f.Files) == 0 {
		return fmt.Sprintf("skill %s: %s", skillName, output.BatchFailureText(f))
	}
	return fmt.Sprintf("skill %s, files %s: %s", skillName, redact.String(strings.Join(f.Files, ", ")), output.BatchFailureText(f))
}

// previousFindings reads the findings a previous pergent comment carries. A
// comment from an older pergent has none, which makes this a first review; a
// corrupt block is logged and also treated as a first review. Only skills
// with findings get an entry, so an empty list attaches nothing.
func previousFindings(body string) map[string][]finding.Finding {
	all, err := output.ParsePreviousFindings(body)
	if err != nil {
		log.Printf("warning: ignoring the previous review's findings: %v", err)
		return nil
	}
	previous := make(map[string][]finding.Finding)
	for name, fs := range all {
		if len(fs) > 0 {
			previous[name] = fs
		}
	}
	return previous
}
