package review

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gopaytech/pergent/internal/runner"
	"github.com/gopaytech/pergent/internal/skill"
)

// metered is a completed result that carries usage, one step and tool totals
// that depend on n, so a test can tell the runs apart.
func metered(output string, n int) runner.RunResult {
	res := completed(output)
	res.Usage = runner.Usage{Input: 100 * n, Output: 10 * n}
	res.Steps = []runner.StepUsage{{Attempt: 1, Usage: res.Usage, Tools: []runner.ToolCall{{Tool: "read", Bytes: n}}}}
	res.ToolTotals = runner.ToolTotals{Read: runner.ToolUse{Calls: 1, Bytes: n}}
	return res
}

func runLabels(runs []RunUsage) []string {
	var out []string
	for _, r := range runs {
		out = append(out, r.Label)
	}
	return out
}

func sumUsage(runs []RunUsage) runner.Usage {
	var u runner.Usage
	for _, r := range runs {
		u = u.Add(r.Usage)
	}
	return u
}

func TestRun_RecordsEachRun(t *testing.T) {
	f := &fake{}
	f.respond = func(n int, _ call) runner.RunResult { return metered(answer(t), n) }
	req := newRequest(t, f, twoBatchDiff())
	req.ContextLimit = twoBatchContextLimit

	res := Run(context.Background(), req)

	runs := res[0].Runs
	if got := runLabels(runs); !slices.Equal(got, []string{"1/2", "2/2"}) {
		t.Fatalf("labels = %q, want [1/2 2/2]", got)
	}
	for _, r := range runs {
		// The fake numbers its results by call, and the batches run in
		// parallel, so the run's own usage tells which call it was.
		n := r.Usage.Input / 100
		want := metered("", n)
		if r.Usage != want.Usage || !reflect.DeepEqual(r.Steps, want.Steps) || r.ToolTotals != want.ToolTotals {
			t.Errorf("run %s = %+v, want the fake's result %d", r.Label, r, n)
		}
	}
	if got := sumUsage(runs); got != res[0].Usage {
		t.Errorf("sum of run usage = %+v, want the skill's %+v", got, res[0].Usage)
	}
}

func TestRun_RecordsRepairRun(t *testing.T) {
	f := &fake{}
	f.respond = func(n int, _ call) runner.RunResult {
		if n == 1 {
			return metered("The code looks fine.", n)
		}
		return metered(answer(t), n)
	}
	res := Run(context.Background(), newRequest(t, f, patch("cmd/a.go", "x")))

	if got := runLabels(res[0].Runs); !slices.Equal(got, []string{"1/1", "1/1 repair"}) {
		t.Fatalf("labels = %q, want [1/1 1/1 repair]", got)
	}
	if got := sumUsage(res[0].Runs); got != res[0].Usage {
		t.Errorf("sum of run usage = %+v, want the skill's %+v", got, res[0].Usage)
	}
}

func TestRun_RunSizes(t *testing.T) {
	s := skill.Skill{Name: "s", Body: "Review it."}
	t.Run("plain", func(t *testing.T) {
		f := &fake{respond: func(int, call) runner.RunResult { return completed(answer(t)) }}
		res := Run(context.Background(), newRequest(t, f, patch("cmd/a.go", "x"), s))
		checkSizes(t, res[0].Runs, f.calls, len(s.Prompt()))
	})
	t.Run("hardened", func(t *testing.T) {
		f := &fake{respond: func(int, call) runner.RunResult { return completed(answer(t)) }}
		req := newRequest(t, f, patch("cmd/a.go", "x"), s)
		req.Sandbox = Sandbox{Hardened: true, Instructions: []string{"/i.md"}}
		res := Run(context.Background(), req)
		want := len(strings.TrimRight(s.Prompt(), "\n") + "\n\n" + untrustedSection + "\n")
		checkSizes(t, res[0].Runs, f.calls, want)
	})
}

func checkSizes(t *testing.T, runs []RunUsage, calls []call, promptBytes int) {
	t.Helper()
	if len(runs) != 1 || len(calls) != 1 {
		t.Fatalf("runs = %d, calls = %d, want 1 each", len(runs), len(calls))
	}
	r := runs[0]
	if r.PromptBytes != promptBytes {
		t.Errorf("PromptBytes = %d, want %d", r.PromptBytes, promptBytes)
	}
	var names []string
	for i, a := range r.Attachments {
		names = append(names, a.Name)
		if i < len(calls[0].contents) && a.Bytes != len(calls[0].contents[i]) {
			t.Errorf("attachment %s Bytes = %d, want %d", a.Name, a.Bytes, len(calls[0].contents[i]))
		}
	}
	if !slices.Equal(names, []string{"diff.patch", "changed-files.md"}) {
		t.Errorf("attachments = %q, want [diff.patch changed-files.md]", names)
	}
}

func TestRun_SameSkillNameKeepsItsOwnRuns(t *testing.T) {
	f := &fake{respond: func(int, call) runner.RunResult { return completed(answer(t)) }}
	req := newRequest(t, f, patch("cmd/a.go", "x"),
		skill.Skill{Name: "s", Body: "Review one."}, skill.Skill{Name: "s", Body: "Review two."})

	res := Run(context.Background(), req)

	if len(res) != 2 || len(res[0].Runs) != 1 || len(res[1].Runs) != 1 {
		t.Errorf("runs = %d and %d, want 1 each", len(res[0].Runs), len(res[1].Runs))
	}
}

func TestRun_NoRunsWhenNothingRan(t *testing.T) {
	f := &fake{respond: func(int, call) runner.RunResult { return completed(answer(t)) }}
	res := Run(context.Background(), newRequest(t, f, " \n"))
	if res[0].Runs != nil {
		t.Errorf("Runs = %+v, want nil", res[0].Runs)
	}
}

func TestImpact_RecordsRuns(t *testing.T) {
	f := impactFake(t, answer(t, blockingWithRealCaller()), nil)
	link := LinkedRepo{Name: "billing", Path: billingClone(t), CanBlock: true}

	rs := Run(context.Background(), impactRequest(t, f, patch("render/r.go", "x"), []LinkedRepo{link}))

	impact := resultFor(t, rs, ImpactSkill)
	if got := runLabels(impact.Runs); !slices.Equal(got, []string{"check", "verify"}) {
		t.Errorf("impact labels = %q, want [check verify]", got)
	}
	for _, c := range f.calls {
		requireStop(t, c.opts.LogPrefix, c.opts)
	}
	for _, r := range rs {
		if r.Skill == ImpactSkill {
			continue
		}
		for _, run := range r.Runs {
			if run.Label == "check" || run.Label == "verify" {
				t.Errorf("skill %s holds the impact run %q", r.Skill, run.Label)
			}
		}
	}
}

func TestRunOrder(t *testing.T) {
	got := []string{"verify", "10/12", "2/12", "2/12 repair", "cross", "references"}
	slices.SortFunc(got, runOrder)
	want := []string{"2/12", "2/12 repair", "10/12", "cross", "references", "verify"}
	if !slices.Equal(got, want) {
		t.Errorf("order = %q, want %q", got, want)
	}
}

const (
	compactedOnce  = "The context was full 1 time, so the model continued from a summary."
	compactedTwice = "The context was full 2 times, so the model continued from a summary."
	compactUnread  = "pergent could not check if the context was compacted."
)

func TestCompactionNotes(t *testing.T) {
	t.Parallel()
	run := func(count int, unread bool) RunUsage {
		return RunUsage{Compaction: &runner.Compaction{Count: count, Unread: unread}}
	}
	for _, tt := range []struct {
		name string
		runs []RunUsage
		want []string
	}{
		{"no runs", nil, nil},
		{"compaction off", []RunUsage{{}}, nil},
		{"none", []RunUsage{run(0, false)}, nil},
		{"1", []RunUsage{run(1, false), {}}, []string{compactedOnce}},
		{"2 over 2 runs", []RunUsage{run(1, false), run(1, false)}, []string{compactedTwice}},
		{"unread", []RunUsage{run(0, true), run(0, false)}, []string{compactUnread}},
		{"1 and unread", []RunUsage{run(0, true), run(1, false)}, []string{compactedOnce, compactUnread}},
	} {
		if got := compactionNotes(tt.runs); !slices.Equal(got, tt.want) {
			t.Errorf("%s: compactionNotes() = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// compacted is a completed run whose context was summarized once.
func compacted(output string) runner.RunResult {
	res := metered(output, 1)
	res.Compaction = &runner.Compaction{Count: 1, Usage: runner.Usage{Input: 7000}}
	return res
}

// requireCompactedOnce checks the skill's note and its run named label. The
// usage is the runs' own: the summary's tokens are already in it.
func requireCompactedOnce(t *testing.T, res SkillResult, label string) {
	t.Helper()
	if n := strings.Count(strings.Join(res.Notes, "\n"), compactedOnce); n != 1 {
		t.Errorf("notes = %q, want %q once", res.Notes, compactedOnce)
	}
	i := slices.IndexFunc(res.Runs, func(r RunUsage) bool { return r.Label == label })
	if i < 0 || res.Runs[i].Compaction == nil || res.Runs[i].Compaction.Count != 1 {
		t.Fatalf("runs = %+v, want %q with 1 compaction", res.Runs, label)
	}
	if got := sumUsage(res.Runs); got != res.Usage {
		t.Errorf("usage = %+v, want the runs' %+v", res.Usage, got)
	}
}

func TestRunSkillCompactionNote(t *testing.T) {
	t.Run("batch", func(t *testing.T) {
		f := &fake{respond: func(int, call) runner.RunResult { return compacted(answer(t)) }}
		res := Run(context.Background(), newRequest(t, f, patch("cmd/a.go", "x")))[0]
		if res.Verdict != NoBlockingIssues {
			t.Errorf("verdict = %s, want %s", res.Verdict, NoBlockingIssues)
		}
		requireCompactedOnce(t, res, "1/1")
	})
	t.Run("failed batch", func(t *testing.T) {
		f := &fake{respond: func(int, call) runner.RunResult {
			res := compacted("")
			res.Status, res.Cause = runner.StatusFailed, &runner.Cause{Kind: runner.CauseTimeout}
			return res
		}}
		res := Run(context.Background(), newRequest(t, f, patch("cmd/a.go", "x")))[0]
		if res.Verdict != Failed {
			t.Errorf("verdict = %s, want %s", res.Verdict, Failed)
		}
		requireCompactedOnce(t, res, "1/1")
	})
	t.Run("impact", func(t *testing.T) {
		f := &fake{}
		f.respond = func(_ int, c call) runner.RunResult {
			if !isCheck(c) {
				return completed(answer(t))
			}
			res := checked(c, answer(t))
			res.Compaction = &runner.Compaction{Count: 1}
			return res
		}
		link := LinkedRepo{Name: "billing", Path: billingClone(t)}
		rs := Run(context.Background(), impactRequest(t, f, patch("render/r.go", "x"), []LinkedRepo{link}))
		impact := resultFor(t, rs, ImpactSkill)
		if impact.Verdict != NoBlockingIssues {
			t.Errorf("verdict = %s, failures %+v; want %s", impact.Verdict, impact.Failures, NoBlockingIssues)
		}
		requireCompactedOnce(t, impact, "check")
		if notes := resultFor(t, rs, "s").Notes; slices.Contains(notes, compactedOnce) {
			t.Errorf("the skill has the impact run's note: %q", notes)
		}
	})
	t.Run("judge", func(t *testing.T) {
		f := &judgeFake{t: t, respond: func(judgeCall) runner.RunResult { return compacted("no answer") }}
		requireCompactedOnce(t, runMulti(t, multiRequest(t, f, reviewerResult(find11), reviewerResult(find21))), "judge")
	})
	t.Run("verify on the judge model", func(t *testing.T) {
		f := &judgeFake{t: t, respond: func(judgeCall) runner.RunResult { return compacted("no answer") }}
		requireCompactedOnce(t, runMulti(t, multiRequest(t, f, reviewerResult(find11))), "verify")
	})
}
