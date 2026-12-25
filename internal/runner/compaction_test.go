package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gopaytech/pergent/internal/config"
)

// exportJSON is a session export with these messages.
func exportJSON(messages ...string) string {
	return `{"info":{"id":"ses_abc"},"messages":[` + strings.Join(messages, ",") + `]}`
}

const (
	// compactionDone is a completed compaction of 7000 tokens in and 300 out.
	compactionDone = `{"type":"compaction","status":"completed","tokens":{"input":7000,"output":300,"reasoning":0,"cache":{"read":0,"write":0}}}`
	// compactionQuota failed on a quota that only the provider's body names.
	// With no reply from the provider there are no tokens.
	compactionQuota = `{"type":"compaction","status":"failed","error":{"type":"provider.rate-limit","message":"Too many requests","status":429,"response":{"body":"{\"error\":{\"code\":\"insufficient_quota\",\"message\":\"SECRETBODY\"}}"}}}`
	// compactionRefused is a summary opencode did not accept.
	compactionRefused = `{"type":"compaction","status":"failed","error":{"type":"compaction.failed","message":"Compaction summary did not match the required template"},"tokens":{"input":7100,"output":320,"reasoning":0,"cache":{"read":0,"write":0}}}`
)

const (
	compactionFailedMessage  = "The model's context was full, and opencode could not summarize it."
	compactionRefusedMessage = compactionFailedMessage + " compaction.failed: Compaction summary did not match the required template."
)

// sameCompaction compares two values, with what Failure points to.
func sameCompaction(a, b Compaction) bool {
	if (a.Failure == nil) != (b.Failure == nil) || (a.Failure != nil && *a.Failure != *b.Failure) {
		return false
	}
	a.Failure, b.Failure = nil, nil
	return a == b
}

func TestParseCompactions(t *testing.T) {
	t.Parallel()
	summary := Usage{Input: 7000, Output: 300}
	refused := &EventError{Name: "compaction.failed", Message: "Compaction summary did not match the required template"}
	for _, tt := range []struct {
		name, in string
		want     Compaction
	}{
		{"none", exportJSON(`{"type":"user","text":"hi"}`), Compaction{}},
		{"no messages", exportJSON(), Compaction{}},
		{"2 completed and 1 failed", string(readFixture(t, "session_export.json")), Compaction{
			Count: 2,
			Usage: Usage{Input: 15100, Output: 720, Reasoning: 40, CacheRead: 500, CacheWrite: 60},
			Failure: &EventError{Name: "provider.rate-limit", Message: "Too many requests", StatusCode: 429,
				ResponseBody: `{"error":{"code":"insufficient_quota"}}`},
		}},
		{"running", exportJSON(`{"type":"compaction","status":"running"}`), Compaction{}},
		{"failed with no tokens", exportJSON(compactionDone, `{"type":"compaction","status":"failed","error":{"type":"compaction.failed","message":"Compaction summary did not match the required template"}}`),
			Compaction{Count: 1, Usage: summary, Failure: refused}},
		{"a later one worked", exportJSON(compactionQuota, compactionDone), Compaction{Count: 1, Usage: summary}},
		{"a later one is running", exportJSON(compactionQuota, `{"type":"compaction","status":"running"}`), Compaction{}},
	} {
		got, err := ParseCompactions(strings.NewReader(tt.in))
		if err != nil || !sameCompaction(got, tt.want) {
			t.Errorf("%s: ParseCompactions() = %+v, %v; want %+v", tt.name, got, err, tt.want)
		}
	}

	for name, in := range map[string]string{
		"no messages key":  `{"info":{}}`,
		"null messages":    `{"messages":null}`,
		"negative count":   exportJSON(`{"type":"compaction","status":"completed","tokens":{"input":-1}}`),
		"cut in a message": exportJSON(compactionDone)[:60],
		"cut at the end":   strings.TrimSuffix(exportJSON(compactionDone), "}"),
		"more after it":    exportJSON(compactionDone) + "x",
		"plain text":       "opencode: no such session",
		"a list":           `[]`,
		"empty":            "",
	} {
		if got, err := ParseCompactions(strings.NewReader(in)); err == nil {
			t.Errorf("%s: ParseCompactions() = %+v, want an error", name, got)
		}
	}
}

func TestCompactionAdd(t *testing.T) {
	t.Parallel()
	first, last := &EventError{Name: "a"}, &EventError{Name: "b"}
	got := Compaction{Count: 1, Unread: true, Usage: Usage{Input: 5}, Failure: first}.
		Add(Compaction{Count: 2, Usage: Usage{Input: 7, Output: 1}, Failure: last})
	if want := (Compaction{Count: 3, Unread: true, Usage: Usage{Input: 12, Output: 1}, Failure: last}); got != want {
		t.Errorf("Add() = %+v, want %+v", got, want)
	}
	if got := (Compaction{Failure: first}).Add(Compaction{Unread: true}); got != (Compaction{Unread: true}) {
		t.Errorf("Add() = %+v, want unread and no failure", got)
	}
}

func TestReadCompactionsCommand(t *testing.T) {
	count := fakeOpencode(t, fakeAttempt{export: string(readFixture(t, "session_export.json"))})
	setCallerEnv(t)
	data := t.TempDir()

	got, err := ReadCompactions(context.Background(), data, "ses_abc")
	if err != nil || got.Count != 2 {
		t.Fatalf("ReadCompactions() = %+v, %v; want the fixture's 2", got, err)
	}
	requireClosedCommand(t, count, "session export --standalone ses_abc", data)
}

func TestReadCompactionsRefuses(t *testing.T) {
	count := fakeOpencode(t, fakeAttempt{export: exportJSON(compactionDone)})
	for _, id := range []string{"--help", "ses_a b", "ses_", "ses_abc\n", ""} {
		if got, err := ReadCompactions(context.Background(), t.TempDir(), id); err == nil {
			t.Errorf("session %q: ReadCompactions() = %+v, want an error", id, got)
		}
	}
	if n := exportCount(t, count); n != 0 {
		t.Errorf("opencode ran %d times for a bad session id, want 0", n)
	}

	refused := func(name string, ctx context.Context) {
		t.Helper()
		start := time.Now()
		if got, err := ReadCompactions(ctx, t.TempDir(), "ses_abc"); err == nil || !sameCompaction(got, Compaction{}) {
			t.Errorf("%s: ReadCompactions() = %+v, %v; want an error and nothing else", name, got, err)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s: took %s, want it to stop at once", name, d)
		}
	}

	oldMax, oldTimeout := maxExportOutput, exportTimeout
	t.Cleanup(func() { maxExportOutput, exportTimeout = oldMax, oldTimeout })
	maxExportOutput = len(exportJSON(compactionDone)) - 1
	refused("over the limit", context.Background())
	maxExportOutput = oldMax

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	refused("an ended context", ended)

	fakeOpencode(t, fakeAttempt{})
	refused("exit 1", context.Background())

	fakeOpencode(t, fakeAttempt{exportFIFO: newFIFO(t, func() {})})
	exportTimeout = 200 * time.Millisecond
	refused("its own time limit", context.Background())
}

// newFIFO is a named pipe that calls opened when a process writes to it.
func newFIFO(t *testing.T, opened func()) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		if _, err := os.ReadFile(path); err == nil {
			opened()
		}
	}()
	return path
}

// passedDeadline is a context whose deadline passes when pass is called.
type passedDeadline struct {
	context.Context
	done chan struct{}
}

func (c passedDeadline) Done() <-chan struct{} { return c.done }
func (c passedDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
func (c passedDeadline) pass() { close(c.done) }

func TestRunCompaction(t *testing.T) {
	shortBackoff(t)
	completed := ParseOutput(readFixture(t, "completed.ndjson")).Usage
	summary := Usage{Input: 7000, Output: 300}
	// run is Run with compaction on, and the number of exports it read. The
	// runs have no DataDir, like a review's, and a fake export fails when the
	// data directory is gone.
	run := func(t *testing.T, ctx context.Context, change func(*Options), attempts ...fakeAttempt) (RunResult, int) {
		t.Helper()
		count := fakeOpencode(t, attempts...)
		opts := testOptions(time.Minute)
		opts.Compaction = true
		if change != nil {
			change(&opts)
		}
		start := time.Now()
		got := Run(ctx, opts)
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("Run() took %s, want no long wait", d)
		}
		seen, _ := os.ReadFile(filepath.Join(filepath.Dir(count), "seen"))
		for _, dir := range envValues(strings.Split(string(seen), "\n"), "XDG_DATA_HOME") {
			if _, err := os.Stat(dir); !os.IsNotExist(err) || !strings.HasPrefix(filepath.Base(dir), config.DataDirPrefix) {
				t.Errorf("data directory %s after the run: %v, want the runner's own, removed", dir, err)
			}
		}
		return got, exportCount(t, count)
	}
	check := func(t *testing.T, got RunResult, want Compaction) {
		t.Helper()
		if got.Compaction == nil || !sameCompaction(*got.Compaction, want) {
			t.Errorf("Compaction = %+v, want %+v", got.Compaction, want)
		}
	}

	t.Run("off", func(t *testing.T) {
		got, exports := run(t, context.Background(), func(o *Options) { o.Compaction = false },
			fakeAttempt{fixture: "completed.ndjson", export: exportJSON(compactionDone)})
		if got.Status != StatusCompleted || got.Compaction != nil || got.Usage != completed || exports != 0 {
			t.Errorf("Run() = %+v with %d exports, want completed, no compaction and no export", got, exports)
		}
	})
	t.Run("on, over 2 attempts", func(t *testing.T) {
		got, exports := run(t, context.Background(), nil,
			fakeAttempt{fixture: "rate_limited.ndjson", code: 1, export: exportJSON(compactionDone, compactionRefused)},
			fakeAttempt{fixture: "completed.ndjson", export: exportJSON(compactionDone)})
		all := Usage{Input: 21100, Output: 920}
		check(t, got, Compaction{Count: 2, Usage: all})
		steps := completed.Add(ParseOutput(readFixture(t, "rate_limited.ndjson")).Usage)
		if got.Status != StatusCompleted || got.Usage != steps.Add(all) || exports != 2 {
			t.Errorf("Run() = %+v with %d exports, want completed, 2 exports and usage %+v", got, exports, steps.Add(all))
		}
		var sum Usage
		for _, s := range got.Steps {
			sum = sum.Add(s.Usage)
		}
		if sum != steps {
			t.Errorf("the steps add up to %+v, want %+v without the summaries", sum, steps)
		}
	})
	t.Run("a failed read", func(t *testing.T) {
		read := captureStderr(t)
		got, _ := run(t, context.Background(), func(o *Options) { o.LogPrefix = "[review 1/1]" }, fakeAttempt{fixture: "completed.ndjson"})
		check(t, got, Compaction{Unread: true})
		if got.Status != StatusCompleted || got.Output != fixtureReview || got.Usage != completed {
			t.Errorf("Run() = %+v, want the completed review", got)
		}
		if log := read(); !strings.Contains(log, "[review 1/1]   Warning: could not check if the context was compacted: opencode session failed: exit status 1\n") || strings.Contains(log, fakeExportError) {
			t.Errorf("stderr = %q, want the warning with the reason and no text from opencode", log)
		}
	})
	t.Run("an export it can't parse", func(t *testing.T) {
		read := captureStderr(t)
		got, _ := run(t, context.Background(), nil, fakeAttempt{fixture: "completed.ndjson", export: `{"messages":[{"type":"SECRETBODY" SECRETBODY`})
		check(t, got, Compaction{Unread: true})
		if log := read(); !strings.Contains(log, "compacted: opencode's session export is not valid JSON\n") || strings.Contains(log, "SECRETBODY") {
			t.Errorf("stderr = %q, want the reason and no text of the export", log)
		}
	})
	t.Run("no session id", func(t *testing.T) {
		got, exports := run(t, context.Background(), nil, fakeAttempt{stderr: "boom", code: 1, export: exportJSON(compactionDone)})
		check(t, got, Compaction{})
		if exports != 0 {
			t.Errorf("read %d exports, want 0", exports)
		}
	})
	t.Run("cancelled with no session id", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, exports := run(t, ctx, nil, fakeAttempt{fixture: "completed.ndjson", export: exportJSON(compactionDone)})
		check(t, got, Compaction{})
		if got.Status != StatusFailed || exports != 0 {
			t.Errorf("Run() = %+v with %d exports, want failed and 0", got, exports)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		read := captureStderr(t)
		ctx, cancel := context.WithCancelCause(context.Background())
		got, exports := run(t, ctx, func(o *Options) { o.OnUsage = func(Usage) { cancel(stopCause{}) } },
			fakeAttempt{fixture: "timeout.ndjson", sleep: "30", export: exportJSON(compactionDone)})
		check(t, got, Compaction{Unread: true})
		if got.Cause == nil || got.Cause.Kind != CauseCancelled || exports != 0 {
			t.Errorf("Run() = %+v with %d exports, want cancelled and 0", got, exports)
		}
		if log := read(); strings.Contains(log, "could not check") {
			t.Errorf("stderr = %q, want no warning about a read that did not start", log)
		}
	})
	t.Run("cancelled while it reads", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		got, exports := run(t, ctx, nil,
			fakeAttempt{fixture: "completed.ndjson", exportFIFO: newFIFO(t, func() { cancel(stopCause{}) })})
		check(t, got, Compaction{Unread: true})
		if got.Status != StatusCompleted || exports != 1 {
			t.Errorf("Run() = %+v with %d exports, want the completed review and 1", got, exports)
		}
	})
	t.Run("timed out", func(t *testing.T) {
		ctx := passedDeadline{context.Background(), make(chan struct{})}
		var once sync.Once
		got, _ := run(t, ctx, func(o *Options) {
			o.OnUsage = func(Usage) { once.Do(ctx.pass) }
			o.Stop = context.Background()
		}, fakeAttempt{fixture: "timeout.ndjson", sleep: "30", export: exportJSON(compactionDone)})
		check(t, got, Compaction{Count: 1, Usage: summary})
		if got.Cause == nil || got.Cause.Kind != CauseTimeout {
			t.Errorf("Run() = %+v, want a timeout", got)
		}
	})
	// The review's context has the budget as its deadline, so after it only Stop
	// shows a signal.
	for _, tt := range []struct {
		name    string
		reading bool // the signal comes while the export runs
		exports int
	}{
		{"a signal after the deadline", false, 0},
		{"a signal after the deadline, while it reads", true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			signal, cancel := context.WithCancelCause(context.Background())
			ctx := passedDeadline{signal, make(chan struct{})}
			a := fakeAttempt{fixture: "timeout.ndjson", sleep: "30", export: exportJSON(compactionDone)}
			if tt.reading {
				a.exportFIFO = newFIFO(t, func() { cancel(stopCause{}) })
			}
			read := captureStderr(t)
			var once sync.Once
			got, exports := run(t, ctx, func(o *Options) {
				o.Stop = signal
				o.OnUsage = func(Usage) {
					once.Do(func() {
						ctx.pass()
						if !tt.reading {
							cancel(stopCause{})
						}
					})
				}
			}, a)
			check(t, got, Compaction{Unread: true})
			if got.Cause == nil || got.Cause.Kind != CauseTimeout || exports != tt.exports {
				t.Errorf("Run() = %+v with %d exports, want a timeout and %d", got, exports, tt.exports)
			}
			if warned := strings.Contains(read(), "could not check"); warned != tt.reading {
				t.Errorf("warned = %v, want %v: only a read that started can fail", warned, tt.reading)
			}
		})
	}
	t.Run("stopped on a quota error", func(t *testing.T) {
		got, _ := run(t, context.Background(), nil,
			fakeAttempt{fixture: "quota_openai.ndjson", sleep: "30", export: exportJSON(compactionDone)})
		check(t, got, Compaction{Count: 1, Usage: summary})
		if got.Cause == nil || got.Cause.ProviderClass != ClassQuota {
			t.Errorf("Run() = %+v, want class quota", got)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		got, _ := run(t, context.Background(), nil,
			fakeAttempt{fixture: "no_answer.ndjson", export: exportJSON(compactionDone, compactionDone)})
		const want = "opencode compacted the context 2 times, and the run ended before the model produced a review."
		if got.Status != StatusFailed || got.Cause.Kind != CauseNoAnswer || got.Cause.Message() != want || got.Output != "" {
			t.Errorf("Run() = %+v, message %q; want no_answer with %q", got, got.Cause.Message(), want)
		}
	})
}

// opencode reports only the overflow when the summary that should recover from
// it fails. The export has the summary's own error, and it gives the cause,
// the class and the retries that a visible error gives.
func TestRunHiddenSummaryFailure(t *testing.T) {
	shortBackoff(t)
	const overflow = "The model's context window overflowed after 6 steps"
	for _, tt := range []struct {
		name, export string
		kind         CauseKind
		class        ProviderClass
		status       int
		message      string // its start
		runs         int
	}{
		{"quota", exportJSON(compactionQuota), CauseOpencodeError, ClassQuota, 429,
			"opencode reported provider.rate-limit (HTTP 429): Too many requests.", 1},
		{"server error", exportJSON(`{"type":"compaction","status":"failed","error":{"type":"provider.internal","message":"mock internal error","status":500}}`),
			CauseOpencodeError, ClassNone, 500,
			"opencode reported provider.internal (HTTP 500): mock internal error. Gave up after 2 attempts.", 2},
		{"summary not accepted", exportJSON(compactionRefused), CauseContextOverflow, ClassNone, 0, compactionRefusedMessage, 1},
		{"another overflow", exportJSON(`{"type":"compaction","status":"failed","error":{"type":"provider.invalid-request","message":"prompt is too long: 9 tokens","status":400}}`),
			CauseContextOverflow, ClassNone, 0, overflow, 1},
		{"unreadable error", exportJSON(`{"type":"compaction","status":"failed"}`), CauseContextOverflow, ClassNone, 0, overflow, 1},
		{"last one completed", exportJSON(compactionQuota, compactionDone), CauseContextOverflow, ClassNone, 0, overflow, 1},
		{"no export", "", CauseContextOverflow, ClassNone, 0, overflow, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			read := captureStderr(t)
			count := fakeOpencode(t, fakeAttempt{fixture: "context_overflow.ndjson", code: 1, export: tt.export})
			opts := testOptions(time.Minute)
			opts.Compaction = true
			got := Run(context.Background(), opts)
			c := got.Cause
			if got.Status != StatusFailed || c == nil {
				t.Fatalf("Run() = %+v, want failed", got)
			}
			if c.Kind != tt.kind || c.ProviderClass != tt.class || c.ProviderStatus != tt.status {
				t.Errorf("cause = %+v, want %s, class %q, status %d", c, tt.kind, tt.class, tt.status)
			}
			if msg := c.Message(); !strings.HasPrefix(msg, tt.message) || (tt.message != overflow && msg != tt.message) {
				t.Errorf("Message() = %q, want %q", msg, tt.message)
			}
			if n := runCount(t, count); n != tt.runs {
				t.Errorf("opencode ran %d times, want %d", n, tt.runs)
			}
			if strings.Contains(read(), "SECRETBODY") || strings.Contains(c.Message(), "SECRETBODY") {
				t.Error("the provider's body is in the log or the message")
			}
		})
	}
}

func TestClassifyCompactionError(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, event string
		kind        CauseKind
		class       ProviderClass
		message     string
	}{
		{"summary not accepted", `{"type":"compaction.failed","message":"Compaction summary did not match the required template"}`,
			CauseContextOverflow, ClassNone, compactionRefusedMessage},
		{"summary cut at the max output", `{"type":"compaction.failed","message":"Compaction summary reached the output token limit"}`,
			CauseContextOverflow, ClassNone, compactionFailedMessage + " compaction.failed: Compaction summary reached the output token limit."},
		{"no reason", `{"type":"compaction.failed"}`,
			CauseContextOverflow, ClassNone, compactionFailedMessage},
		{"interrupted", `{"type":"compaction.interrupted","message":"Compaction was interrupted"}`,
			CauseContextOverflow, ClassNone, compactionFailedMessage + " compaction.interrupted: Compaction was interrupted."},
		{"quota", `{"type":"provider.quota","message":"You exceeded your current quota.","status":429}`,
			CauseOpencodeError, ClassQuota, "opencode reported provider.quota (HTTP 429): You exceeded your current quota."},
	} {
		a := attempt{
			transcript: ParseOutput([]byte(`{"type":"error","sessionID":"ses_abc","error":` + tt.event + "}\n")),
			runErr:     errors.New("exit status 1"), exitCode: 1,
		}
		status, c := classify(a, Options{Timeout: time.Minute}, 0)
		if status != StatusFailed || c.Kind != tt.kind || c.ProviderClass != tt.class || c.Message() != tt.message {
			t.Errorf("%s: classify() = %s, %+v, message %q; want failed, %s, class %q, %q",
				tt.name, status, c, c.Message(), tt.kind, tt.class, tt.message)
		}
	}
}

func TestCauseMessage_NoAnswerAfterCompaction(t *testing.T) {
	t.Parallel()
	for n, want := range map[int]string{
		1: "opencode compacted the context 1 time, and the run ended before the model produced a review.",
		2: "opencode compacted the context 2 times, and the run ended before the model produced a review.",
	} {
		if got := (Cause{Kind: CauseNoAnswer, Steps: 3, FinishReason: "stop", Compactions: n}).Message(); got != want {
			t.Errorf("Message() = %q, want %q", got, want)
		}
	}
}

// setCallerEnv sets variables that a command requireClosedCommand checks must
// not get from its caller.
func setCallerEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OPENCODE_API_KEY", "secret-key")
	t.Setenv("GITLAB_TOKEN", "secret-token")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

// requireClosedCommand checks the last call of a fake opencode: its arguments,
// no key, token or proxy, and empty directories of its own.
func requireClosedCommand(t *testing.T, countFile, args, dataDir string) {
	t.Helper()
	out, err := os.ReadFile(filepath.Join(filepath.Dir(countFile), "seen"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(out), "\n")
	if lines[0] != "ARGS "+args {
		t.Errorf("args line = %q, want %q", lines[0], args)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "OPENCODE_API_KEY") || strings.HasPrefix(l, "GITLAB_TOKEN") || strings.HasPrefix(l, "HTTPS_PROXY") {
			t.Errorf("env holds %q, want no key, token or proxy", strings.SplitN(l, "=", 2)[0])
		}
	}
	for _, want := range []string{"XDG_DATA_HOME=" + dataDir, "OPENCODE_DISABLE_AUTOUPDATE=true", "OPENCODE_DISABLE_PROJECT_CONFIG=true", "OPENCODE_CONFIG_PROJECT_DISABLE=true", "OPENCODE_DISABLE_CLAUDE_CODE=true"} {
		if !slices.Contains(lines, want) {
			t.Errorf("env has no %s", want)
		}
	}
	// The config and cache directories are empty ones of its own, in its state
	// directory: the caller's HOME can be read-only, and its config is not for
	// this command.
	state := envValues(lines, "XDG_STATE_HOME")
	if len(state) != 1 || !strings.HasPrefix(filepath.Base(state[0]), config.StateDirPrefix) {
		t.Fatalf("XDG_STATE_HOME = %q, want one directory of its own", state)
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		dir := envValues(lines, name)
		if len(dir) != 1 || filepath.Dir(dir[0]) != state[0] || !slices.Contains(lines, "EMPTY "+dir[0]) {
			t.Errorf("%s = %q, want one empty directory in %s", name, dir, state[0])
		}
	}
	if _, err := os.Stat(state[0]); !os.IsNotExist(err) {
		t.Errorf("%s after the command: %v, want it removed", state[0], err)
	}
	// cwd and PWD are one empty directory of its own, not the caller's.
	cwd, _ := os.Getwd()
	f := strings.Fields(lines[1])
	if len(f) != 3 || f[2] == cwd || realPath(f[1]) != realPath(f[2]) {
		t.Errorf("cwd line = %q, want one directory that is not %s", lines[1], cwd)
	}
	if lines[2] != "FILES " {
		t.Errorf("files line = %q, want an empty directory", lines[2])
	}
}

// RootCause is what a caller that reads the session itself (a scan) uses.
func TestCompactionRootCause(t *testing.T) {
	t.Parallel()
	quota := &EventError{Name: "provider.quota", Message: "You exceeded your current quota.", StatusCode: 429, ResponseBody: "SECRETBODY"}
	overflow := Cause{Kind: CauseContextOverflow, Steps: 3, ErrorName: "provider.invalid-request", ErrorMessage: "prompt is too long",
		StatusCode: 400, OtherErrors: []string{"unknown: x", "provider.quota: You exceeded your current quota."}}
	replaced := Cause{Kind: CauseOpencodeError, Steps: 3, ErrorName: "provider.quota", ErrorMessage: "You exceeded your current quota.",
		StatusCode: 429, ProviderClass: ClassQuota, ProviderStatus: 429, OtherErrors: []string{"unknown: x"}}
	timeout := Cause{Kind: CauseTimeout}
	for _, tt := range []struct {
		name    string
		cause   *Cause
		failure *EventError
		want    *Cause
	}{
		{"a hidden quota error", &overflow, quota, &replaced},
		{"no failure", &overflow, nil, &overflow},
		{"an unreadable failure", &overflow, &EventError{Name: unreadableError}, &overflow},
		{"another cause", &timeout, quota, &timeout},
		{"a completed run", nil, quota, nil},
	} {
		before := overflow
		if got := (Compaction{Failure: tt.failure}).RootCause(tt.cause); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: RootCause() = %+v, want %+v", tt.name, got, tt.want)
		}
		if !reflect.DeepEqual(overflow, before) || len(overflow.OtherErrors) != 2 {
			t.Fatalf("%s: RootCause changed the cause it got: %+v", tt.name, overflow)
		}
	}
}
