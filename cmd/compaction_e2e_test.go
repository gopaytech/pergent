package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gopaytech/pergent/internal/config"
	"github.com/gopaytech/pergent/internal/result"
	"github.com/gopaytech/pergent/internal/review"
	"github.com/gopaytech/pergent/internal/runner"
	"github.com/gopaytech/pergent/internal/scan"
)

// These tests prove what opencode 2.3.2 does when its compaction is on. What
// they and one-off runs showed:
//
//   - A run whose summary fails ends with one error event and exit code 1. A
//     refusal by the provider keeps the provider's type, message, status and
//     body: provider.quota with status 429, or provider.internal with status
//     500 after opencode's own retries (11 requests, about 80 s). A summary
//     with none of the template's headings, also after one reminder, is
//     compaction.failed, "Compaction summary did not match the required
//     template", with no status.
//   - In the recovery from an overflow, a failed summary is not reported: the
//     error event is the overflow that started it, even when the summary failed
//     on a quota. Only the export shows the summary's own error, and
//     runner.Run takes the cause from there.
//   - No event of `opencode run --format json` tells that a compaction ran.
//   - `opencode stats` does not count a summary's tokens, and neither do the
//     step_finish events. The export has them on the compaction message.
//     The export's info.tokens counts the steps, the summaries and the title.
//   - A first run has one user message, and opencode then keeps nothing beside
//     the summary: the next request holds the system prompt and the summary,
//     and no longer the message, its attached files or any tool result. In a
//     follow-up, the follow-up message is kept.

const (
	compactionContextLimit = 100000
	compactionOutputLimit  = 8000
)

// compactionFiles are the files the scripted turns read, one each.
var compactionFiles = []string{"one.txt", "two.txt", "three.txt"}

// readCompactionFile is the call of turn n: read file n.
func readCompactionFile(n int) []fakeCall {
	if n >= len(compactionFiles) {
		return nil
	}
	return []fakeCall{{Name: "read", Args: map[string]any{"path": compactionFiles[n]}}}
}

// newCompactionModel is a fake model that reads the 3 files in turns 0 to 2.
// fillContext makes the last of them report more tokens than opencode allows
// before it compacts (85% of compactionContextLimit).
func newCompactionModel(t *testing.T, fillContext bool) *fakeModel {
	t.Helper()
	var turns [][]fakeCall
	for n := range compactionFiles {
		turns = append(turns, readCompactionFile(n))
	}
	m := newFakeModel(t, turns, "")
	if fillContext {
		m.promptTokens = map[int]int{2: 95000}
	}
	return m
}

// compactionOn is a review with compaction on and both limits set.
var compactionOn = config.OpenCodeOptions{
	Compaction: true, ContextLimit: compactionContextLimit, OutputLimit: compactionOutputLimit,
}

// compactionFileLine is a line of the file name.
func compactionFileLine(name string) string { return "a line of text in " + name + "\n" }

// writeCompactionFiles writes the files, each about 60 KB.
func writeCompactionFiles(t *testing.T, dir string) {
	t.Helper()
	for _, name := range compactionFiles {
		line := compactionFileLine(name)
		writeFile(t, dir, name, strings.Repeat(line, 60000/len(line)))
	}
}

// compactionReview is a review run over the 3 files, with a data directory
// that outlives the run. o holds what varies between the tests: the limits (0
// leaves the model's window unknown) and the compaction setting.
func compactionReview(t *testing.T, m *fakeModel, o config.OpenCodeOptions) runner.Options {
	t.Helper()
	useFakeModel(t, m)
	// NewDataDir copies auth.json from here: never the developer's.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repo := t.TempDir()
	writeCompactionFiles(t, repo)
	dataDir, err := runner.NewDataDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dataDir) })
	o.MaxTurns, o.Prompt, o.RepoPath = 20, "REVIEW-AGENT-PROMPT", repo
	cfg, cleanup, err := config.GenerateOpenCodeConfigWith(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return runner.Options{
		SkillName: "review", ConfigPath: cfg, Message: "review the change", RepoPath: repo,
		Timeout: 3 * time.Minute, StepLimit: 20, ContextLimit: o.ContextLimit, DataDir: dataDir,
		Compaction: o.Compaction,
	}
}

// compactionScan is newScanE2E's run over the 3 files, with both limits set
// and compaction on.
func compactionScan(t *testing.T, m *fakeModel) runner.Options {
	t.Helper()
	s := newScanE2E(t, m, "write")
	writeCompactionFiles(t, s.root)
	s.config = s.generateConfig(t, config.ScanOptions{
		Tools: []string{"write"}, Compaction: true,
		ContextLimit: compactionContextLimit, OutputLimit: compactionOutputLimit,
	})
	return s.options(nil)
}

// runCompaction runs opencode and returns the result with opencode's stdout.
func runCompaction(t *testing.T, o runner.Options) (runner.RunResult, []byte) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PERGENT_DEBUG_OUTPUT", filepath.Join(dir, "out.ndjson"))
	res := runner.Run(context.Background(), o)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("opencode's saved output: %d files, %v, want 1 (one attempt)", len(files), err)
	}
	out, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	return res, out
}

// requireContinued checks that the run gave the fake's answer after n
// summaries, in one session.
func requireContinued(t *testing.T, m *fakeModel, res runner.RunResult, out []byte, n int) {
	t.Helper()
	requireCompleted(t, res)
	if !strings.Contains(res.Output, `"findings":[]`) {
		t.Errorf("Output = %q, want the fake's findings block", res.Output)
	}
	if got := m.Summaries(); got != n {
		t.Errorf("summaries = %d, want %d", got, n)
	}
	var steps []string
	for _, r := range m.Requests() {
		if len(r.Tools) > 0 {
			steps = append(steps, r.Raw)
		}
	}
	if len(steps) == 0 {
		t.Fatal("the model got no request with tools")
	}
	earlier, last := steps[:len(steps)-1], steps[len(steps)-1]
	if !strings.Contains(last, summaryMarker(n)) {
		t.Errorf("the last request does not hold %s", summaryMarker(n))
	}
	line := strings.TrimSpace(compactionFileLine(compactionFiles[0]))
	if !slices.ContainsFunc(earlier, func(raw string) bool { return strings.Contains(raw, line) }) {
		t.Error("no earlier request holds the first file, so the check of the last one proves nothing")
	}
	if strings.Contains(last, line) {
		t.Error("the last request still holds a file the summary replaced")
	}
	if res.SessionID == "" {
		t.Fatal("the run named no session")
	}
	// A scan does not ask the runner to read its session.
	if c := res.Compaction; c != nil && (c.Count != n || c.Unread || c.Failure != nil) {
		t.Errorf("compaction = %+v, want %d and no failure", c, n)
	}
	for line := range bytes.Lines(out) {
		var event struct {
			SessionID string `json:"sessionID"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Errorf("a line of opencode's output is not JSON: %v", err)
		} else if event.SessionID != res.SessionID {
			t.Errorf("a line names session %q, want %q on every line", event.SessionID, res.SessionID)
		}
	}
}

func TestOpencodeE2E_CompactsAndContinues(t *testing.T) {
	requireOpencode(t)
	t.Run("review", func(t *testing.T) {
		m := newCompactionModel(t, true)
		o := compactionReview(t, m, compactionOn)
		res, out := runCompaction(t, o)
		requireContinued(t, m, res, out, 1)
	})
	t.Run("scan", func(t *testing.T) {
		m := newCompactionModel(t, true)
		o := compactionScan(t, m)
		res, out := runCompaction(t, o)
		requireContinued(t, m, res, out, 1)
	})
	t.Run("twice", func(t *testing.T) {
		m := newCompactionModel(t, true)
		m.afterSummary = func(n int, r fakeRequest) []fakeCall {
			if n > 1 {
				return nil
			}
			return readCompactionFile(r.Turn)
		}
		o := compactionReview(t, m, compactionOn)
		res, out := runCompaction(t, o)
		requireContinued(t, m, res, out, 2)
	})
}

// The export is the only place that shows a compaction and its tokens.
func TestOpencodeE2E_ExportShowsCompaction(t *testing.T) {
	requireOpencode(t)
	m := newCompactionModel(t, true)
	o := compactionReview(t, m, compactionOn)
	res, _ := runCompaction(t, o)
	requireCompleted(t, res)

	summary := runner.Usage{Input: fakeSummaryInput, Output: fakeSummaryOutput}
	want := runner.Compaction{Count: 1, Usage: summary}
	got, err := runner.ReadCompactions(context.Background(), o.DataDir, res.SessionID)
	if err != nil || got != want {
		t.Errorf("ReadCompactions() = %+v, %v; want %+v", got, err, want)
	}
	if res.Compaction == nil || *res.Compaction != want {
		t.Errorf("the run's compaction = %+v, want %+v", res.Compaction, want)
	}

	// 4 steps: 100, 100 and 95000 for the reads, 100 for the answer. The
	// summary is in neither count.
	stats, err := runner.ReadStats(context.Background(), o.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	var steps runner.Usage
	for _, s := range res.Steps {
		steps = steps.Add(s.Usage)
	}
	wantSteps := runner.Usage{Input: 95300, Output: 80}
	if stats.Steps != 4 || stats.Tokens != wantSteps || steps != wantSteps {
		t.Errorf("stats = %d steps, %+v and the run's steps %+v; want 4 steps and %+v for both", stats.Steps, stats.Tokens, steps, wantSteps)
	}
	if want := wantSteps.Add(summary); res.Usage != want {
		t.Errorf("the run's usage = %+v, want %+v with the summary", res.Usage, want)
	}
}

// A container can have a read-only home. A run works there when both XDG
// directories are set, so the reads of its session must work too.
func TestOpencodeE2E_ReadsWithAReadOnlyHome(t *testing.T) {
	requireOpencode(t)
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	home := os.Getenv("HOME")
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(home, 0o700); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	m := newCompactionModel(t, true)
	o := compactionReview(t, m, compactionOn)
	res, _ := runCompaction(t, o)
	requireCompleted(t, res)
	got, err := runner.ReadCompactions(context.Background(), o.DataDir, res.SessionID)
	if err != nil || got.Count != 1 {
		t.Errorf("ReadCompactions() = %+v, %v; want 1 compaction", got, err)
	}
	if res.Compaction == nil || *res.Compaction != got {
		t.Errorf("the run's compaction = %+v, want %+v", res.Compaction, got)
	}
	stats, err := runner.ReadStats(context.Background(), o.DataDir)
	if err != nil || stats.Steps != 4 {
		t.Errorf("ReadStats() = %+v, %v; want 4 steps", stats, err)
	}
}

// requireOverflow checks that the run failed on the provider's overflow.
func requireOverflow(t *testing.T, res runner.RunResult) {
	t.Helper()
	if res.Status != runner.StatusFailed || res.Cause == nil || res.Cause.Kind != runner.CauseContextOverflow {
		t.Errorf("run = %v, %+v; want failed with context_overflow", res.Status, res.Cause)
	}
}

// With no limits set, opencode does not know the window of the fake model and
// cannot compact early. A refusal by the provider makes it compact and try the
// step again, once.
func TestOpencodeE2E_OverflowRecovers(t *testing.T) {
	requireOpencode(t)
	run := func(t *testing.T, overflows int) (*fakeModel, runner.RunResult, []byte) {
		t.Helper()
		m := newCompactionModel(t, false)
		m.overflows = overflows
		o := compactionReview(t, m, config.OpenCodeOptions{Compaction: true})
		res, out := runCompaction(t, o)
		return m, res, out
	}
	t.Run("once", func(t *testing.T) {
		m, res, out := run(t, 1)
		requireContinued(t, m, res, out, 1)
	})
	t.Run("twice in a row", func(t *testing.T) {
		m, res, _ := run(t, 2)
		requireOverflow(t, res)
		if n := m.Summaries(); n != 1 {
			t.Errorf("summaries = %d, want 1: the second refusal must come after a summary", n)
		}
	})
}

// A failed summary fails the run, with the provider's error as its cause.
func TestOpencodeE2E_CompactionFails(t *testing.T) {
	requireOpencode(t)
	t.Run("quota", func(t *testing.T) {
		m := newCompactionModel(t, true)
		m.summaryStatus = 429
		o := compactionReview(t, m, compactionOn)
		res, _ := runCompaction(t, o)

		if !requestsContain(m.Requests(), firstSummaryPrompt) {
			t.Fatal("opencode asked for no summary, so the test proves nothing")
		}
		c := res.Cause
		if res.Status != runner.StatusFailed || c == nil || c.Kind != runner.CauseOpencodeError {
			t.Fatalf("run = %v, %+v; want failed with opencode_error", res.Status, c)
		}
		if c.ProviderClass != runner.ClassQuota || c.ErrorName != "provider.quota" || c.StatusCode != 429 {
			t.Errorf("cause = %+v, want provider.quota, status 429, class quota", c)
		}
		requireQuotaFailure(t, res)
	})
}

// requireQuotaFailure checks that the session shows one summary that failed on
// the quota, also after pergent stopped opencode.
func requireQuotaFailure(t *testing.T, res runner.RunResult) {
	t.Helper()
	c := res.Compaction
	if c == nil || c.Count != 0 || c.Unread || c.Usage != (runner.Usage{}) ||
		c.Failure == nil || c.Failure.Name != "provider.quota" || c.Failure.StatusCode != 429 {
		t.Errorf("compaction = %+v, want none completed and a provider.quota failure", c)
	}
}

// opencode reports only the overflow when the summary that should recover from
// it fails. pergent takes the summary's own error from the export, so the run
// has the class that lets the caller move to another model.
func TestOpencodeE2E_OverflowSummaryQuota(t *testing.T) {
	requireOpencode(t)
	m := newCompactionModel(t, false)
	m.overflows = 1
	m.summaryStatus = 429
	res, out := runCompaction(t, compactionReview(t, m, config.OpenCodeOptions{Compaction: true}))

	if errs := runner.ParseOutput(out).Errors; len(errs) != 1 || !errs[0].ContextOverflow() {
		t.Errorf("opencode's error events = %+v, want the overflow only", errs)
	}
	c := res.Cause
	if res.Status != runner.StatusFailed || c == nil || c.Kind != runner.CauseOpencodeError ||
		c.ProviderClass != runner.ClassQuota || c.ProviderStatus != 429 || c.ErrorName != "provider.quota" {
		t.Errorf("run = %v, %+v; want failed with opencode_error, class quota", res.Status, c)
	}
	requireQuotaFailure(t, res)
}

// With compaction off, the default, an overflow ends the run and opencode asks
// for no summary.
func TestOpencodeE2E_CompactionOff(t *testing.T) {
	requireOpencode(t)
	m := newCompactionModel(t, false)
	m.overflows = 1
	o := compactionReview(t, m, config.OpenCodeOptions{})
	res, _ := runCompaction(t, o)
	requireOverflow(t, res)
	if m.Summaries() != 0 || res.Compaction != nil {
		t.Errorf("summaries = %d, compaction %+v; want 0 and nil", m.Summaries(), res.Compaction)
	}
}

// attachedDiffLine is the list line of the agent prompt that names the
// attached diff.
var attachedDiffLine = regexp.MustCompile(`(?m)^- (".*diff\.patch")$`)

// After a summary the model sees neither its message nor the attached files.
// pergent's agent prompt still names them, and the sandbox lets the agent read
// the diff again.
func TestOpencodeE2E_AgentCompacts(t *testing.T) {
	requireOpencode(t)
	read := func(path string) []fakeCall {
		return []fakeCall{{Name: "read", Args: map[string]any{"path": path}}}
	}
	m := newFakeModel(t, [][]fakeCall{read("b.go"), read("a.go"), read("b.go")}, "")
	// The turns count from 0 again after a summary, so the context fills on
	// turn 2: the run after the summary ends before it gets there.
	m.promptTokens = map[int]int{2: 95000}
	var diffPath string
	m.afterSummary = func(_ int, r fakeRequest) []fakeCall {
		if r.Turn > 0 {
			return nil
		}
		line := attachedDiffLine.FindStringSubmatch(r.System)
		if line == nil {
			t.Errorf("the system prompt after the summary names no diff:\n%s", r.System)
			return nil
		}
		var err error
		if diffPath, err = strconv.Unquote(line[1]); err != nil {
			t.Errorf("the diff's path %s: %v", line[1], err)
		}
		return read(diffPath)
	}
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n\n// DIFF-MARKER\n"})

	res, stderr := runAgentE2E(t, repo, base, head, "--compaction", "--output-limit", "8000")

	if len(res.Skills) != 1 || res.Skills[0].Verdict != string(review.NoBlockingIssues) {
		t.Fatalf("skills = %+v, want one with no_blocking_issues\nstderr:\n%s", res.Skills, stderr)
	}
	s := res.Skills[0]
	if len(s.Runs) != 1 || s.Runs[0].Compaction == nil || *s.Runs[0].Compaction != (result.Compaction{Count: 1}) {
		t.Errorf("runs = %+v, want one with 1 compaction", s.Runs)
	}
	if want := "The context was full 1 time, so the model continued from a summary."; !slices.Contains(s.Notes, want) {
		t.Errorf("notes = %q, want %q", s.Notes, want)
	}
	if n := m.Summaries(); n != 1 {
		t.Fatalf("summaries = %d, want 1", n)
	}
	var after []fakeRequest
	for _, r := range m.Requests() {
		if len(r.Tools) > 0 && strings.Contains(r.Raw, summaryMarker(1)) {
			after = append(after, r)
		}
	}
	if len(after) != 2 {
		t.Fatalf("requests with tools after the summary = %d, want the read and the answer", len(after))
	}
	// The diff's added line, which b.go itself does not hold.
	const added = "+// DIFF-MARKER"
	if strings.Contains(after[0].Raw, added) {
		t.Error("the request after the summary still holds the diff, so reading it again proves nothing")
	}
	if got := after[1].ToolResults["call_s1_0_0"]; !strings.Contains(got, added) {
		t.Errorf("the read of %s gave %q, want the diff", diffPath, got)
	}
}

// pergent scan reads its session once, after the last run, and adds the
// summary's tokens to what opencode stats counts.
func TestOpencodeE2E_ScanCompacts(t *testing.T) {
	requireOpencode(t)
	run := func(t *testing.T, m *fakeModel, args ...string) scan.Envelope {
		t.Helper()
		useFakeModel(t, m)
		// NewDataDir copies auth.json from here: never the developer's.
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		repo, _ := scanClone(t, func(dir string) { writeCompactionFiles(t, dir) })
		out := resultFile(t)
		st := newScanTest()
		args = append([]string{"--repo-path", repo, "--skill", scanSkillDir(t), "--result", out, "--compaction"}, args...)
		if code := runScan(context.Background(), args, st.deps(nil, nil)); code != 0 {
			t.Fatalf("exit %d; stderr:\n%s", code, st.stderr.String())
		}
		return readEnvelope(t, out)
	}
	t.Run("with a follow-up", func(t *testing.T) {
		m := newCompactionModel(t, true)
		env := run(t, m, "--context-limit", strconv.Itoa(compactionContextLimit), "--output-limit", strconv.Itoa(compactionOutputLimit))
		if !requestsContain(m.Requests(), "You stopped before you wrote the report") {
			t.Fatal("the scan sent no follow-up, so the test proves nothing")
		}
		if n := m.Summaries(); n != 1 || env.Compaction == nil || *env.Compaction != (result.Compaction{Count: 1}) {
			t.Errorf("summaries = %d, compaction = %+v; want 1 of both", n, env.Compaction)
		}
		// 4 steps as in ExportShowsCompaction and 1 of the follow-up.
		want := result.Tokens{Input: 95400 + fakeSummaryInput, Output: 100 + fakeSummaryOutput}
		row := scan.ModelUsage{Provider: "fake", Model: "fake-model", Steps: 5, Tokens: want}
		if env.Usage.Source != "stats" || env.Usage.Sessions != 1 || env.Usage.Tokens != want || !slices.Equal(env.Usage.Models, []scan.ModelUsage{row}) {
			t.Errorf("usage = %+v, want the stats and the summary, %+v, in 1 row", env.Usage, want)
		}
	})
	t.Run("a hidden quota error", func(t *testing.T) {
		m := newCompactionModel(t, false)
		m.overflows = 1
		m.summaryStatus = 429
		env := run(t, m)
		if want := "the model run failed: " + string(runner.CauseOpencodeError); env.Status != "failed" || env.Reason != want {
			t.Errorf("status %q reason %q, want failed, %q", env.Status, env.Reason, want)
		}
		if env.Compaction == nil || *env.Compaction != (result.Compaction{}) {
			t.Errorf("compaction = %+v, want none completed", env.Compaction)
		}
	})
}
