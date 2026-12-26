package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gopaytech/pergent/internal/config"
)

func TestBuildCommand(t *testing.T) {
	ctx := context.Background()
	cmd := BuildCommand(ctx, "/tmp/config.json", []string{"/tmp/diff.patch"}, "Review the attached diff", ".")

	found := false
	for _, env := range cmd.Env {
		if env == "OPENCODE_CONFIG=/tmp/config.json" {
			found = true
		}
	}
	if !found {
		t.Error("OPENCODE_CONFIG not set in command env")
	}
	if !slices.Contains(cmd.Env, "OPENCODE_DISABLE_PROJECT_CONFIG=true") {
		t.Error("OPENCODE_DISABLE_PROJECT_CONFIG not set in command env")
	}

	args := cmd.Args
	if args[0] != "opencode" {
		t.Errorf("command = %q, want %q", args[0], "opencode")
	}

	hasRun := false
	hasDiffFile := false
	hasFormat := false
	hasMessage := false
	hasAgent := false
	for i, arg := range args {
		if arg == "--agent" && i+1 < len(args) && args[i+1] == config.AgentName {
			hasAgent = true
		}
		if arg == "run" {
			hasRun = true
		}
		if arg == "--file" && i+1 < len(args) && args[i+1] == "/tmp/diff.patch" {
			hasDiffFile = true
		}
		if arg == "--format" && i+1 < len(args) && args[i+1] == "json" {
			hasFormat = true
		}
		if arg == "Review the attached diff" {
			hasMessage = true
		}
	}
	if !hasRun {
		t.Error("missing 'run' subcommand")
	}
	if !hasDiffFile {
		t.Error("missing --file flag for diff")
	}
	if !hasFormat {
		t.Error("missing --format json flag")
	}
	if !hasMessage {
		t.Error("missing message argument")
	}
	if !hasAgent {
		t.Errorf("missing --agent %s flag", config.AgentName)
	}
}

// opencode needs neither platform token, and a change under review can reach
// its environment (a /proc/self/environ link, say), so only a run with
// pergent's generated config, which has opencode use OPENCODE_API_KEY, drops
// them. opencode's own config may use one to sign in to a provider.
func TestBuildCommand_PlatformTokens(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "gh-secret")
	t.Setenv("GITLAB_TOKEN", "gl-secret")
	has := func(env []string, name string) bool {
		return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
	}

	generated := BuildCommand(context.Background(), "/tmp/config.json", nil, "m", ".")
	for _, name := range []string{"GITHUB_TOKEN", "GITLAB_TOKEN"} {
		if has(generated.Env, name) {
			t.Errorf("%s in the env of a run with a generated config", name)
		}
	}
	own := BuildCommand(context.Background(), "", nil, "m", ".")
	for _, name := range []string{"GITHUB_TOKEN", "GITLAB_TOKEN"} {
		if !has(own.Env, name) {
			t.Errorf("%s missing from the env of a run with opencode's own config", name)
		}
	}
}

// The config's "pergent-*" rule allows reading everything under a directory it
// matches, so opencode's data directory (auth.json) must not start that way.
func TestNewDataDir_OutsideTheTempAllowRule(t *testing.T) {
	dir, err := NewDataDir()
	if err != nil {
		t.Fatalf("NewDataDir() error: %v", err)
	}
	defer os.RemoveAll(dir)
	if name := filepath.Base(dir); strings.HasPrefix(name, "pergent-") || !strings.HasPrefix(name, config.DataDirPrefix) {
		t.Errorf("data dir = %q, want %q* and not pergent-*", name, config.DataDirPrefix)
	}
}

func TestBuildCommand_NoDiffFile(t *testing.T) {
	ctx := context.Background()
	cmd := BuildCommand(ctx, "/tmp/config.json", nil, "Say hello", ".")

	hasFile := false
	for _, arg := range cmd.Args {
		if arg == "--file" {
			hasFile = true
		}
	}
	if hasFile {
		t.Error("should not have --file flag when there are no files")
	}
}

func TestBuildCommand_NoConfig(t *testing.T) {
	ctx := context.Background()
	cmd := BuildCommand(ctx, "", []string{"/tmp/diff.patch"}, "Review", ".")

	for _, env := range cmd.Env {
		if env == "OPENCODE_CONFIG=" {
			t.Error("should not set empty OPENCODE_CONFIG")
		}
		if env == "OPENCODE_DISABLE_PROJECT_CONFIG=true" {
			t.Error("should not disable project config when using opencode's own config")
		}
	}
	if slices.Contains(cmd.Args, "--agent") {
		t.Error("should not pass --agent when using opencode's own config")
	}
}

func TestBuildCommand_MultipleFiles(t *testing.T) {
	ctx := context.Background()
	files := []string{"/tmp/diff.patch", "/tmp/changed-files.md", "/tmp/previous-findings.json"}
	cmd := BuildCommand(ctx, "/tmp/config.json", files, "Review the attached diff", ".")

	var got []string
	for i, arg := range cmd.Args {
		if arg == "--file" && i+1 < len(cmd.Args) {
			got = append(got, cmd.Args[i+1])
		}
	}
	if !slices.Equal(got, files) {
		t.Errorf("--file values = %q, want %q in order", got, files)
	}
	if n := len(cmd.Args); n < 2 || cmd.Args[n-2] != "--" || cmd.Args[n-1] != "Review the attached diff" {
		t.Errorf("args = %q, want the message last, after --", cmd.Args)
	}
}

// fakeAttempt is what one run of the fake opencode does.
type fakeAttempt struct {
	fixture string // testdata file to print on stdout
	stdout  string // literal stdout, used when fixture is empty
	stderr  string
	code    int
	sleep   string // seconds to hang after printing, to trigger the timeout
	// export is what `opencode session export` prints after this attempt. ""
	// or a data directory that does not exist makes it fail with
	// fakeExportError on stderr.
	export string
	// exportFIFO, when set, is a named pipe the export opens before it hangs.
	exportFIFO string
}

const fakeExportError = "EXPORT-ERROR-TEXT"

// fakeOpencode puts an `opencode` script on PATH that replays fixtures. Call n
// of the script uses attempts[n-1] (the last entry repeats). It returns the
// file that counts how often the script ran, exports not included. Beside it,
// "seen" has the arguments, the directory, the empty ones among its config and
// cache directories and the environment of the last call, and "exports" a line
// for each export.
func fakeOpencode(t *testing.T, attempts ...fakeAttempt) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	dir := t.TempDir()
	for i, a := range attempts {
		prefix := filepath.Join(dir, fmt.Sprint(i+1))
		if a.fixture != "" {
			data, err := os.ReadFile(filepath.Join("testdata", a.fixture))
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(prefix+".out", data, 0644)
		}
		if a.fixture == "" && a.stdout != "" {
			os.WriteFile(prefix+".out", []byte(a.stdout), 0644)
		}
		os.WriteFile(prefix+".err", []byte(a.stderr), 0644)
		os.WriteFile(prefix+".code", []byte(fmt.Sprint(a.code)), 0644)
		if a.sleep != "" {
			os.WriteFile(prefix+".sleep", []byte(a.sleep), 0644)
		}
		if a.export != "" {
			os.WriteFile(prefix+".export", []byte(a.export), 0644)
		}
		if a.exportFIFO != "" {
			os.WriteFile(prefix+".fifo", []byte(a.exportFIFO), 0644)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
dir=%q
last=%d
{ echo "ARGS $*"; echo "PWD $(pwd) $PWD"; echo "FILES $(ls -A)"
  for d in "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME"; do [ -d "$d" ] && [ -z "$(ls -A "$d")" ] && echo "EMPTY $d"; done
  env; } > "$dir/seen"
if [ "$1" = session ]; then
  n=$(cat "$dir/count" 2>/dev/null || echo 1)
  [ "$n" -gt "$last" ] && n=$last
  echo "$*" >> "$dir/exports"
  [ -f "$dir/$n.fifo" ] && echo opened > "$(cat "$dir/$n.fifo")" && exec sleep 30
  [ -d "$XDG_DATA_HOME" ] && [ -f "$dir/$n.export" ] && exec cat "$dir/$n.export"
  echo %s >&2
  exit 1
fi
printf '%%s\n' "$@" > "$dir/args"
n=$(cat "$dir/count" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$dir/count"
[ "$n" -gt "$last" ] && n=$last
[ -f "$dir/$n.out" ] && cat "$dir/$n.out"
cat "$dir/$n.err" >&2
[ -f "$dir/$n.sleep" ] && exec sleep "$(cat "$dir/$n.sleep")"
exit "$(cat "$dir/$n.code")"
`, dir, len(attempts), fakeExportError)
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0755)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return filepath.Join(dir, "count")
}

func runCount(t *testing.T, countFile string) int {
	t.Helper()
	data, err := os.ReadFile(countFile)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return n
}

// exportCount is how often the fake opencode exported a session.
func exportCount(t *testing.T, countFile string) int {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(filepath.Dir(countFile), "exports"))
	return strings.Count(string(data), "\n")
}

func testOptions(timeout time.Duration) Options {
	return Options{SkillName: "review", ConfigPath: "/tmp/config.json", Message: "Review", RepoPath: ".", Timeout: timeout, StepLimit: 20}
}

func shortBackoff(t *testing.T) {
	t.Helper()
	old := retryBackoff
	retryBackoff = 10 * time.Millisecond
	t.Cleanup(func() { retryBackoff = old })
}

func TestRun_Completed(t *testing.T) {
	fakeOpencode(t, fakeAttempt{fixture: "completed.ndjson"})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusCompleted || got.Output != fixtureReview {
		t.Errorf("Run() = %+v, want the completed review", got)
	}
}

// readArgs returns the arguments of the last fake opencode call.
func readArgs(t *testing.T, countFile string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(countFile), "args"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// A run that continues a session passes --continue, and stops as soon as
// opencode's output names another session: opencode starts a new one when it
// finds none to continue, and that one knows nothing of the first run.
func TestRun_ContinueSession(t *testing.T) {
	const session = "ses_1a2b3c4d5e6fXyZ" // completed.ndjson's

	t.Run("a plain run", func(t *testing.T) {
		count := fakeOpencode(t, fakeAttempt{fixture: "completed.ndjson"})
		got := Run(context.Background(), testOptions(time.Minute))
		if got.Status != StatusCompleted || got.SessionID != session {
			t.Errorf("Run() = %+v, want completed in session %s", got, session)
		}
		if args := readArgs(t, count); slices.Contains(args, "--continue") || slices.Contains(args, "--session") {
			t.Errorf("args %q, want no session flag", args)
		}
	})
	t.Run("the same session", func(t *testing.T) {
		count := fakeOpencode(t, fakeAttempt{fixture: "completed.ndjson"})
		opts := testOptions(time.Minute)
		opts.Session = session
		got := Run(context.Background(), opts)
		if got.Status != StatusCompleted || got.SessionID != session {
			t.Errorf("Run() = %+v, want completed in session %s", got, session)
		}
		args := readArgs(t, count)
		i, dash := slices.Index(args, "--continue"), slices.Index(args, "--")
		if i < 0 || dash < i || !slices.Contains(args, "--standalone") || slices.Contains(args, "--session") {
			t.Errorf("args %q, want --standalone and --continue before --, and no --session", args)
		}
	})
	for _, tt := range []struct{ name, sleep string }{{"another session", "30"}, {"another session that ends first", ""}} {
		t.Run(tt.name, func(t *testing.T) {
			fakeOpencode(t, fakeAttempt{fixture: "completed.ndjson", sleep: tt.sleep})
			opts := testOptions(time.Minute)
			opts.Session = "ses_other"
			start := time.Now()
			got := Run(context.Background(), opts)
			if time.Since(start) > 10*time.Second {
				t.Errorf("Run() took %s, want opencode stopped at once", time.Since(start))
			}
			if got.Status != StatusFailed || got.Cause == nil || got.Cause.Kind != CauseWrongSession || got.Output != "" {
				t.Fatalf("Run() = %+v, want a wrong_session failure", got)
			}
			if msg := got.Cause.Message(); !strings.Contains(msg, "did not continue the session") {
				t.Errorf("Message() = %q", msg)
			}
		})
	}
}

func TestRun_Timeout(t *testing.T) {
	fakeOpencode(t, fakeAttempt{fixture: "timeout.ndjson", sleep: "30"})

	start := time.Now()
	got := Run(context.Background(), testOptions(2*time.Second))
	if time.Since(start) > 15*time.Second {
		t.Errorf("Run() took %s, want it to stop soon after the timeout", time.Since(start))
	}
	if got.Status != StatusFailed || got.Cause.Kind != CauseTimeout {
		t.Fatalf("Run() = %+v, want a timeout", got)
	}
	c := got.Cause
	if c.Steps != 3 || c.LastTool != "read" || !strings.HasSuffix(c.LastToolTarget, "service/store.go") || c.Timeout != 2*time.Second {
		t.Errorf("cause = %+v, want step 3, last tool read on service/store.go, timeout 2s", c)
	}
	if got.Output != "" {
		t.Errorf("Output = %q, want empty: in-progress text is not a review", got.Output)
	}
}

func TestRun_ExitErrorReportsStderr(t *testing.T) {
	stderr := "\x1b[91mError\x1b[0m: something broke\n  at startup (index.js:1)\n"
	fakeOpencode(t, fakeAttempt{fixture: "no_answer.ndjson", stderr: stderr, code: 3})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause.Kind != CauseExitError || got.Cause.ExitCode != 3 {
		t.Fatalf("Run() = %+v, want exit code 3", got)
	}
	want := []string{"Error: something broke", "  at startup (index.js:1)"}
	if !slices.Equal(got.Cause.StderrLines, want) {
		t.Errorf("StderrLines = %q, want %q", got.Cause.StderrLines, want)
	}
}

func TestRun_RetriesTransientErrors(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t,
		fakeAttempt{fixture: "fetch_failed.ndjson", code: 1},
		fakeAttempt{fixture: "fetch_failed.ndjson", code: 1},
		fakeAttempt{fixture: "completed.ndjson"},
	)

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusCompleted || got.Output != fixtureReview {
		t.Errorf("Run() = %+v, want the review from the third attempt", got)
	}
	if n := runCount(t, count); n != 3 {
		t.Errorf("opencode ran %d times, want 3", n)
	}
}

func TestRun_RetriesExhausted(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t, fakeAttempt{fixture: "fetch_failed.ndjson", code: 1})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause.Kind != CauseOpencodeError {
		t.Fatalf("Run() = %+v, want the transient error", got)
	}
	if n := runCount(t, count); n != maxRetries+1 {
		t.Errorf("opencode ran %d times, want %d", n, maxRetries+1)
	}
	want := "opencode reported unknown: fetch failed: ECONNRESET. Gave up after 4 attempts."
	if msg := got.Cause.Message(); msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
}

// opencode already retried a provider error before reporting it, so pergent
// starts the run once more and no further.
func TestRun_ProviderErrorRetriedOnce(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t, fakeAttempt{
		stdout: `{"type":"error","error":{"type":"provider.internal","message":"mock internal error","status":500}}` + "\n", code: 1})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause.Kind != CauseOpencodeError {
		t.Fatalf("Run() = %+v, want the provider error", got)
	}
	if got.Cause.Attempts != 2 || runCount(t, count) != 2 || maxProviderRetries != 1 {
		t.Errorf("attempts = %d, runs = %d, want 2 and 2", got.Cause.Attempts, runCount(t, count))
	}
	want := "opencode reported provider.internal (HTTP 500): mock internal error. Gave up after 2 attempts."
	if msg := got.Cause.Message(); msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
}

func TestRun_ProviderErrorRetrySucceeds(t *testing.T) {
	shortBackoff(t)
	fakeOpencode(t,
		fakeAttempt{fixture: "rate_limited.ndjson", code: 1},
		fakeAttempt{fixture: "completed.ndjson"},
	)
	if got := Run(context.Background(), testOptions(time.Minute)); got.Status != StatusCompleted {
		t.Errorf("Run() = %+v, want the review from the second attempt", got)
	}
}

func TestRun_NonProviderTransientRetriedThreeTimes(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t, fakeAttempt{
		stdout: `{"type":"error","error":{"type":"unknown","message":"connection reset"}}` + "\n", code: 1})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause.Kind != CauseOpencodeError {
		t.Fatalf("Run() = %+v, want the error", got)
	}
	if got.Cause.Attempts != 4 || runCount(t, count) != 4 {
		t.Errorf("attempts = %d, runs = %d, want 4 and 4", got.Cause.Attempts, runCount(t, count))
	}
}

func TestRun_NoRetryWithoutTimeLeft(t *testing.T) {
	old := retryBackoff
	retryBackoff = time.Hour
	t.Cleanup(func() { retryBackoff = old })
	count := fakeOpencode(t, fakeAttempt{fixture: "rate_limited.ndjson", code: 1})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause.Kind != CauseOpencodeError {
		t.Fatalf("Run() = %+v, want the provider error", got)
	}
	if n := runCount(t, count); n != 1 {
		t.Errorf("opencode ran %d times, want 1: the backoff doesn't fit in the timeout", n)
	}
}

func TestRun_NoRetryForPermanentErrors(t *testing.T) {
	shortBackoff(t)
	for _, fixture := range []string{"auth_error.ndjson", "context_overflow.ndjson"} {
		t.Run(fixture, func(t *testing.T) {
			count := fakeOpencode(t, fakeAttempt{fixture: fixture, code: 1})

			got := Run(context.Background(), testOptions(time.Minute))
			if got.Status != StatusFailed {
				t.Fatalf("Run() = %+v, want failed", got)
			}
			if n := runCount(t, count); n != 1 {
				t.Errorf("opencode ran %d times, want 1", n)
			}
		})
	}
}

func TestRelativeTo(t *testing.T) {
	repo := t.TempDir()
	tests := []struct{ path, want string }{
		{filepath.Join(repo, "service", "store.go"), filepath.Join("service", "store.go")},
		{"/elsewhere/file.go", "/elsewhere/file.go"},
		{"relative/file.go", "relative/file.go"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := relativeTo(repo, tt.path); got != tt.want {
			t.Errorf("relativeTo(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

// opencode starts children (language servers, tools); killing only opencode
// leaves them running. A timed-out run must take its whole process group.
func TestRun_TimeoutKillsChildren(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The child is not exec'd, so it outlives a kill of the shell alone.
	script := "#!/bin/sh\nsleep 60 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	start := time.Now()
	got := Run(context.Background(), testOptions(time.Second))
	if got.Status != StatusFailed || got.Cause == nil || got.Cause.Kind != CauseTimeout {
		t.Fatalf("Run() = %+v, want a timeout", got)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("Run() took %s, want it back soon after the timeout, not after waitDelay", d)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the fake opencode wrote no child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("child process %d is still running after the run ended", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stopCause is a context cause that says why the review stopped, like the
// one agent mode sets after SIGTERM.
type stopCause struct{}

func (stopCause) Error() string      { return "stopped by a signal" }
func (stopCause) StopReason() string { return "the review was cancelled" }

// A run stopped because the review's context ended is a cancellation, not an
// exit error ("signal: killed"), and it stays failed.
func TestRun_CancelledByTheReview(t *testing.T) {
	fakeOpencode(t, fakeAttempt{fixture: "timeout.ndjson", sleep: "30"})
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel(stopCause{})
	}()

	start := time.Now()
	got := Run(ctx, testOptions(time.Minute))
	if time.Since(start) > 15*time.Second {
		t.Errorf("Run() took %s, want it to stop soon after the cancel", time.Since(start))
	}
	if got.Status != StatusFailed || got.Cause == nil || got.Cause.Kind != CauseCancelled {
		t.Fatalf("Run() = %+v, want a cancelled failure", got)
	}
	// How far the fake opencode got depends on the machine's load, so only the
	// reason is checked here; the classify tests pin the step wording.
	if want := "Not finished: the review was cancelled; opencode was stopped "; !strings.HasPrefix(got.Cause.Message(), want) {
		t.Errorf("message = %q, want it to start with %q", got.Cause.Message(), want)
	}
	if got.Output != "" {
		t.Errorf("Output = %q, want empty", got.Output)
	}
}

// A plain cancel (CI mode's Ctrl+C) has no StopReason.
func TestRun_CancelledWithoutReason(t *testing.T) {
	fakeOpencode(t, fakeAttempt{fixture: "timeout.ndjson", sleep: "30"})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	got := Run(ctx, testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause == nil || got.Cause.Kind != CauseCancelled {
		t.Fatalf("Run() = %+v, want a cancelled failure", got)
	}
	if !strings.HasPrefix(got.Cause.Message(), "Not finished: the review was cancelled;") {
		t.Errorf("message = %q", got.Cause.Message())
	}
}

func TestRun_StopsPastStepLimit(t *testing.T) {
	// opencode asks the model to stop on the last step but doesn't enforce it.
	fakeOpencode(t, fakeAttempt{fixture: "runaway.ndjson", sleep: "30"})
	opts := testOptions(time.Minute)
	opts.StepLimit = 3

	start := time.Now()
	got := Run(context.Background(), opts)
	if time.Since(start) > 15*time.Second {
		t.Errorf("Run() took %s, want it stopped at the step limit, not the timeout", time.Since(start))
	}
	if got.Status != StatusFailed || got.Cause.Kind != CauseStepLimit || got.Cause.StepLimit != 3 {
		t.Errorf("Run() = %+v, want a step-limit failure", got)
	}
}

func TestRun_RetryUsesRootError(t *testing.T) {
	shortBackoff(t)
	// The generic follow-up error must not make a permanent error look transient.
	count := fakeOpencode(t, fakeAttempt{fixture: "model_not_found.ndjson", code: 1})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed || got.Cause.ErrorMessage != "Model not found: openai/my-model." {
		t.Fatalf("Run() = %+v, want the model-not-found error", got)
	}
	if n := runCount(t, count); n != 1 {
		t.Errorf("opencode ran %d times, want 1", n)
	}
}

func TestRun_TimeoutElapsedCountsFromReviewStart(t *testing.T) {
	fakeOpencode(t, fakeAttempt{fixture: "timeout.ndjson", sleep: "30"})

	opts := testOptions(2 * time.Second)
	opts.Budget = 10 * time.Second
	opts.ReviewStart = time.Now().Add(-8 * time.Second)
	got := Run(context.Background(), opts)
	if got.Status != StatusFailed || got.Cause.Kind != CauseTimeout {
		t.Fatalf("Run() = %+v, want a timeout", got)
	}
	c := got.Cause
	if c.Budget != 10*time.Second || c.Elapsed < 10*time.Second || c.Elapsed > 20*time.Second {
		t.Errorf("cause = %+v, want budget 10s and the review's elapsed time (about 10s)", c)
	}
	if !strings.HasPrefix(c.Message(), "Timed out after 10s (review budget 10s) ") {
		t.Errorf("Message() = %q, want it to state the review budget", c.Message())
	}
}

// usageStep is a step_finish line with the given token counts.
func usageStep(in, out int) string {
	return fmt.Sprintf(`{"type":"step_finish","part":{"type":"step-finish","reason":"tool-calls","tokens":{"total":%d,"input":%d,"output":%d}}}`+"\n", in+out, in, out)
}

// usageStepCache is usageStep with cache.read set.
func usageStepCache(in, out, cacheRead int) string {
	return fmt.Sprintf(`{"type":"step_finish","part":{"type":"step-finish","reason":"tool-calls","tokens":{"total":%d,"input":%d,"output":%d,"cache":{"read":%d}}}}`+"\n", in+out+cacheRead, in, out, cacheRead)
}

func TestRun_UsageAcrossAttempts(t *testing.T) {
	shortBackoff(t)
	rateLimited, err := os.ReadFile(filepath.Join("testdata", "rate_limited.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's own step_finish counts too, so build both attempts from
	// one step_finish each followed by the error.
	errLine := ""
	for _, l := range strings.Split(string(rateLimited), "\n") {
		if strings.Contains(l, `"type":"error"`) {
			errLine = l + "\n"
		}
	}
	completed := `{"type":"step_start","part":{"type":"step-start"}}` + "\n" +
		`{"type":"text","part":{"type":"text","text":"done"}}` + "\n" +
		strings.Replace(usageStepCache(7, 2, 25), "tool-calls", "stop", 1)
	fakeOpencode(t,
		fakeAttempt{stdout: `{"type":"step_start","part":{"type":"step-start"}}` + "\n" + usageStepCache(5, 1, 40) + errLine, code: 1},
		fakeAttempt{stdout: completed},
	)

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", got)
	}
	if want := (Usage{Input: 12, Output: 3, CacheRead: 65}); got.Usage != want {
		t.Errorf("Usage = %+v, want %+v", got.Usage, want)
	}
}

func TestRun_ExcludeEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	script := fmt.Sprintf("#!/bin/sh\nenv > %q\ncat <<'EOF'\n%sEOF\n", envFile,
		`{"type":"step_start","part":{"type":"step-start"}}`+"\n"+
			`{"type":"text","part":{"type":"text","text":"ok"}}`+"\n"+
			`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`+"\n")
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0755)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AWS_DROP_ME", "x")
	t.Setenv("AWS_KEEP_ME", "y")

	opts := testOptions(time.Minute)
	opts.ExcludeEnv = []string{"AWS_DROP_ME"}
	if got := Run(context.Background(), opts); got.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", got)
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "AWS_DROP_ME") {
		t.Errorf("opencode's environment still has AWS_DROP_ME")
	}
	if !strings.Contains(string(data), "AWS_KEEP_ME=y") {
		t.Errorf("opencode's environment lost an unrelated variable")
	}
}

func TestRun_OwnDataDirPerRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := fmt.Sprintf("#!/bin/sh\necho \"$XDG_DATA_HOME $(cat \"$XDG_DATA_HOME/opencode/auth.json\")\" >> %q\ncat <<'EOF'\n%sEOF\n", seen,
		`{"type":"step_start","part":{"type":"step-start"}}`+"\n"+
			`{"type":"text","part":{"type":"text","text":"ok"}}`+"\n"+
			`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`+"\n")
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0755)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	shared := filepath.Join(dir, "share")
	os.MkdirAll(filepath.Join(shared, "opencode"), 0700)
	if err := os.WriteFile(filepath.Join(shared, "opencode", "auth.json"), []byte(`{"k":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", shared)

	for range 2 {
		if got := Run(context.Background(), testOptions(time.Minute)); got.Status != StatusCompleted {
			t.Fatalf("Run() = %+v, want completed", got)
		}
	}
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("opencode ran %d times, want 2: %q", len(lines), data)
	}
	var dirs []string
	for _, line := range lines {
		d, auth, _ := strings.Cut(line, " ")
		if d == shared || d == "" {
			t.Errorf("XDG_DATA_HOME = %q, want a directory of the run's own", d)
		}
		if auth != `{"k":1}` {
			t.Errorf("auth.json in the run's data directory = %q, want the user's", auth)
		}
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("data directory %s still exists after the run (err %v)", d, err)
		}
		dirs = append(dirs, d)
	}
	if dirs[0] == dirs[1] {
		t.Errorf("both runs used data directory %s", dirs[0])
	}
}

// captureStderr sends os.Stderr to a file for the test and returns a func
// that reads what was written.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = old; f.Close() })
	return func() string {
		data, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}

func TestRun_StderrPassthroughRedacted(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "sk-secret-value-123")
	fakeOpencode(t, fakeAttempt{fixture: "completed.ndjson", stderr: "auth with sk-secret-value-123 failed\nlast line, no newline"})
	read := captureStderr(t)

	opts := testOptions(time.Minute)
	opts.LogPrefix = "[review 1/1]"
	if got := Run(context.Background(), opts); got.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", got)
	}
	out := read()
	if strings.Contains(out, "sk-secret-value-123") {
		t.Errorf("opencode's stderr reached pergent's stderr unredacted:\n%s", out)
	}
	for _, want := range []string{"[review 1/1] auth with [REDACTED] failed\n", "[review 1/1] last line, no newline\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("stderr = %q, want it to contain %q", out, want)
		}
	}
}

func TestStderrWriter(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp-secret-value-456")
	for _, tt := range []struct {
		name, prefix string
		writes       []string
		want         string
	}{
		{"prefix per line", "[s 1/2]", []string{"a\nb", "c\n\nd\n"}, "[s 1/2] a\n[s 1/2] bc\n[s 1/2] \n[s 1/2] d\n"},
		{"partial last line flushed", "[s 1/2]", []string{"a\nta", "il"}, "[s 1/2] a\n[s 1/2] tail\n"},
		{"no prefix keeps the bytes", "", []string{"a\r\nb", "c"}, "a\r\nbc"},
		{"secret split across writes", "", []string{"x ghp-secret-", "value-456 y\n"}, "x [REDACTED] y\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := &stderrWriter{w: &buf, prefix: tt.prefix}
			for _, s := range tt.writes {
				if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
					t.Fatalf("Write(%q) = %d, %v", s, n, err)
				}
			}
			w.Flush()
			if got := buf.String(); got != tt.want {
				t.Errorf("output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBuildCommand_Standalone(t *testing.T) {
	for _, cfg := range []string{"/tmp/config.json", ""} {
		cmd := BuildCommand(context.Background(), cfg, []string{"/tmp/d.patch"}, "m", ".")
		want := []string{"run", "--standalone", "--format", "json"}
		if len(cmd.Args) < 5 || !slices.Equal(cmd.Args[1:5], want) {
			t.Errorf("config %q: args = %v, want them to start with %v", cfg, cmd.Args, want)
		}
	}
}

// opencode 2.3.2 reads OPENCODE_CONFIG_PROJECT_DISABLE first and the legacy
// OPENCODE_DISABLE_PROJECT_CONFIG only when it is unset, so a caller's
// "false" in the new name would turn the checkout's config back on. Both are
// set, each exactly once. OPENCODE_CONFIG_CONTENT is merged over the config
// file and OPENCODE_CLI_CONFIG_CONTENT is read too, so a caller's copy of
// either is dropped. With opencode's own config all of them stay as they were.
func TestBuildCommand_ProjectConfigAndInjectedConfig(t *testing.T) {
	t.Setenv("OPENCODE_CONFIG_PROJECT_DISABLE", "false")
	t.Setenv("OPENCODE_DISABLE_PROJECT_CONFIG", "false")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":{"*":"allow"}}`)
	t.Setenv("OPENCODE_CLI_CONFIG_CONTENT", `{"x":1}`)
	values := func(env []string, name string) []string {
		var out []string
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, name+"="); ok {
				out = append(out, v)
			}
		}
		return out
	}

	generated := BuildCommand(context.Background(), "/tmp/config.json", nil, "m", ".").Env
	for _, name := range []string{"OPENCODE_CONFIG_PROJECT_DISABLE", "OPENCODE_DISABLE_PROJECT_CONFIG"} {
		if got := values(generated, name); !slices.Equal(got, []string{"true"}) {
			t.Errorf("generated config: %s = %q, want exactly [true]", name, got)
		}
	}
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CLI_CONFIG_CONTENT"} {
		if got := values(generated, name); len(got) != 0 {
			t.Errorf("generated config: %s = %q, want it removed", name, got)
		}
	}

	own := BuildCommand(context.Background(), "", nil, "m", ".").Env
	for name, want := range map[string]string{
		"OPENCODE_CONFIG_PROJECT_DISABLE": "false",
		"OPENCODE_DISABLE_PROJECT_CONFIG": "false",
		"OPENCODE_CONFIG_CONTENT":         `{"permission":{"*":"allow"}}`,
		"OPENCODE_CLI_CONFIG_CONTENT":     `{"x":1}`,
	} {
		if got := values(own, name); !slices.Equal(got, []string{want}) {
			t.Errorf("own config: %s = %q, want the caller's [%s]", name, got, want)
		}
	}
}

func TestBuildCommand_StripsRiskyInheritedEnv(t *testing.T) {
	stripped := []string{"OPENCODE_CONFIG_DIR", "OPENCODE_FLAGS", "OPENCODE_DB", "OPENCODE_TEST_HOME", "OPENCODE_SIMULATE"}
	for _, name := range stripped {
		t.Setenv(name, "inherited")
	}
	t.Setenv("OPENCODE_DISABLE_AUTOUPDATE", "false")
	values := func(env []string, name string) []string {
		var out []string
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, name+"="); ok {
				out = append(out, v)
			}
		}
		return out
	}

	generated := BuildCommand(context.Background(), "/tmp/config.json", nil, "m", ".").Env
	for _, name := range stripped {
		if got := values(generated, name); len(got) != 0 {
			t.Errorf("generated config: %s = %q, want it removed", name, got)
		}
	}
	if got := values(generated, "OPENCODE_DISABLE_AUTOUPDATE"); !slices.Equal(got, []string{"true"}) {
		t.Errorf("generated config: OPENCODE_DISABLE_AUTOUPDATE = %q, want exactly [true]", got)
	}

	own := BuildCommand(context.Background(), "", nil, "m", ".").Env
	for _, name := range stripped {
		if got := values(own, name); !slices.Equal(got, []string{"inherited"}) {
			t.Errorf("own config: %s = %q, want the caller's value", name, got)
		}
	}
	if got := values(own, "OPENCODE_DISABLE_AUTOUPDATE"); !slices.Equal(got, []string{"false"}) {
		t.Errorf("own config: OPENCODE_DISABLE_AUTOUPDATE = %q, want the caller's [false]", got)
	}
}

func TestBuildCommand_DisablesClaudeCodeWithGeneratedConfigOnly(t *testing.T) {
	const v = "OPENCODE_DISABLE_CLAUDE_CODE=true"
	if cmd := BuildCommand(context.Background(), "/tmp/config.json", nil, "m", "."); !slices.Contains(cmd.Env, v) {
		t.Errorf("generated config: %s not set", v)
	}
	if cmd := BuildCommand(context.Background(), "", nil, "m", "."); slices.Contains(cmd.Env, v) {
		t.Errorf("own config: %s is set, want the user's setup untouched", v)
	}
}

func TestRunAttempt_OwnStateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := fmt.Sprintf("#!/bin/sh\necho \"$XDG_STATE_HOME\" >> %q\ncat <<'EOF'\n%sEOF\n", seen,
		`{"type":"step_start","part":{"type":"step-start"}}`+"\n"+
			`{"type":"text","part":{"type":"text","text":"ok"}}`+"\n"+
			`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`+"\n")
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0755)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	shared := filepath.Join(dir, "state")
	t.Setenv("XDG_STATE_HOME", shared)

	if got := Run(context.Background(), testOptions(time.Minute)); got.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", got)
	}
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	d := strings.TrimSpace(string(data))
	if d == "" || d == shared {
		t.Fatalf("XDG_STATE_HOME = %q, want a directory of the run's own", d)
	}
	if filepath.Dir(d) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(d), config.StateDirPrefix) {
		t.Errorf("state dir = %q, want %s%s*", d, os.TempDir(), config.StateDirPrefix)
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Errorf("state directory still exists after the run (err %v)", err)
	}
}

// opencode 2 takes its project directory from $PWD, which the caller's
// environment sets to the caller's own directory.
func TestBuildCommandSetsPWDToTheRepo(t *testing.T) {
	t.Setenv("PWD", "/somewhere/else")
	repo := t.TempDir()
	cmd := BuildCommand(context.Background(), "/tmp/config.json", nil, "m", repo)
	var pwds []string
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "PWD=") {
			pwds = append(pwds, kv)
		}
	}
	if len(pwds) != 1 || pwds[0] != "PWD="+repo {
		t.Errorf("PWD entries = %v, want exactly PWD=%s", pwds, repo)
	}
}

func envValues(env []string, name string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestBuildCommand_AllowListWithGeneratedConfig(t *testing.T) {
	t.Setenv("PERGENT_OPENCODE_ENV", "")
	set := map[string]string{
		"CI_DEPLOY_SECRET":               "s",
		"OTEL_EXPORTER_OTLP_ENDPOINT":    "http://collector",
		"OPENCODE_CONFIG_DIR":            "/evil",
		"GITHUB_TOKEN":                   "gh",
		"AWS_REGION":                     "eu-west-1",
		"GOOGLE_APPLICATION_CREDENTIALS": "/c.json",
		"LC_ALL":                         "C",
		"HTTPS_PROXY":                    "http://proxy",
		"OPENCODE_API_KEY":               "key",
		"NODE_EXTRA_CA_CERTS":            "/ca.pem",
	}
	for k, v := range set {
		t.Setenv(k, v)
	}
	env := BuildCommand(context.Background(), "/tmp/config.json", nil, "m", ".").Env
	for _, gone := range []string{"CI_DEPLOY_SECRET", "OTEL_EXPORTER_OTLP_ENDPOINT", "OPENCODE_CONFIG_DIR", "GITHUB_TOKEN"} {
		if got := envValues(env, gone); len(got) != 0 {
			t.Errorf("%s = %q, want it absent", gone, got)
		}
	}
	for _, kept := range []string{"AWS_REGION", "GOOGLE_APPLICATION_CREDENTIALS", "LC_ALL", "HTTPS_PROXY", "OPENCODE_API_KEY", "NODE_EXTRA_CA_CERTS", "PATH"} {
		if got := envValues(env, kept); len(got) != 1 || (set[kept] != "" && got[0] != set[kept]) {
			t.Errorf("%s = %q, want the inherited value once", kept, got)
		}
	}

	t.Setenv("PERGENT_OPENCODE_ENV", " OTEL_EXPORTER_OTLP_ENDPOINT ")
	env = BuildCommand(context.Background(), "/tmp/config.json", nil, "m", ".").Env
	if got := envValues(env, "OTEL_EXPORTER_OTLP_ENDPOINT"); !slices.Equal(got, []string{"http://collector"}) {
		t.Errorf("listed OTEL = %q, want it passed", got)
	}
	if got := envValues(env, "CI_DEPLOY_SECRET"); len(got) != 0 {
		t.Errorf("CI_DEPLOY_SECRET = %q, want it still absent", got)
	}

	// A refused name in the hatch passes nothing extra.
	t.Setenv("PERGENT_OPENCODE_ENV", "OPENCODE_CONFIG_DIR,OTEL_EXPORTER_OTLP_ENDPOINT")
	env = BuildCommand(context.Background(), "/tmp/config.json", nil, "m", ".").Env
	if got := envValues(env, "OPENCODE_CONFIG_DIR"); len(got) != 0 {
		t.Errorf("OPENCODE_CONFIG_DIR = %q, want it absent", got)
	}
	if got := envValues(env, "OTEL_EXPORTER_OTLP_ENDPOINT"); len(got) != 0 {
		t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT = %q, want a bad list to pass nothing at all", got)
	}

	own := BuildCommand(context.Background(), "", nil, "m", ".").Env
	for k, v := range set {
		if got := envValues(own, k); !slices.Equal(got, []string{v}) {
			t.Errorf("own config: %s = %q, want the caller's %q", k, got, v)
		}
	}
}

func TestRun_StepsAcrossAttempts(t *testing.T) {
	shortBackoff(t)
	// opencode runs in RepoPath, so it must exist: point the fixtures' paths at it.
	repo := t.TempDir()
	fixture := func(name string) string {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "/builds/repo", repo)
	}
	fakeOpencode(t, fakeAttempt{stdout: fixture("rate_limited.ndjson"), code: 1}, fakeAttempt{stdout: fixture("completed.ndjson")})
	opts := testOptions(time.Minute)
	opts.RepoPath = repo

	got := Run(context.Background(), opts)
	if got.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", got)
	}
	var attempts []int
	var sum Usage
	reads := 0
	for _, s := range got.Steps {
		attempts = append(attempts, s.Attempt)
		sum = sum.Add(s.Usage)
		for _, c := range s.Tools {
			if c.Tool != "other" && c.Target != TargetRepository {
				t.Errorf("tool call %+v, want target %q", c, TargetRepository)
			}
			if c.Tool == "read" {
				reads++
			}
		}
	}
	if want := []int{1, 1, 2, 2, 2, 2}; !slices.Equal(attempts, want) {
		t.Errorf("attempts = %v, want %v", attempts, want)
	}
	if sum != got.Usage {
		t.Errorf("sum of step usage = %+v, want Usage %+v", sum, got.Usage)
	}
	want := 0
	for _, f := range []string{"rate_limited.ndjson", "completed.ndjson"} {
		b, err := os.ReadFile(filepath.Join("testdata", f))
		if err != nil {
			t.Fatal(err)
		}
		want += strings.Count(string(b), `"tool":"read"`)
	}
	if reads != want || got.ToolTotals.Read.Calls != want {
		t.Errorf("read calls: steps %d, totals %d, want %d", reads, got.ToolTotals.Read.Calls, want)
	}
}

// opencode resolves its working directory, so the model reads the real path
// of a repository that is reached through a symlink. Those reads are still
// the repository.
func TestRun_RepositoryBehindASymlink(t *testing.T) {
	shortBackoff(t)
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join("testdata", "completed.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	fakeOpencode(t, fakeAttempt{stdout: strings.ReplaceAll(string(b), "/builds/repo", real)})
	opts := testOptions(time.Minute)
	opts.RepoPath = link

	got := Run(context.Background(), opts)
	reads := 0
	for _, s := range got.Steps {
		for _, c := range s.Tools {
			if c.Tool == "read" {
				reads++
				if c.Target != TargetRepository {
					t.Errorf("read %+v, want target %q", c, TargetRepository)
				}
			}
		}
	}
	if reads == 0 {
		t.Fatalf("no read calls in %+v", got.Steps)
	}
}

func TestRun_FailedRunKeepsSteps(t *testing.T) {
	shortBackoff(t)
	fakeOpencode(t, fakeAttempt{fixture: "rate_limited.ndjson", code: 1})

	got := Run(context.Background(), testOptions(time.Minute))
	if got.Status != StatusFailed {
		t.Fatalf("Run() = %+v, want failed", got)
	}
	if len(got.Steps) == 0 || got.ToolTotals.Read.Calls == 0 {
		t.Errorf("failed run lost its steps: Steps %d, ToolTotals %+v", len(got.Steps), got.ToolTotals)
	}
}

// A quota, billing or auth error is not started again: pergent.sh moves the
// review to another model, and opencode already waited out its own retries.
func TestRun_NoRelaunchForFallbackErrors(t *testing.T) {
	shortBackoff(t)
	for fixture, class := range map[string]ProviderClass{
		"quota_openai.ndjson":      ClassQuota,
		"billing_anthropic.ndjson": ClassBilling,
		"auth_error.ndjson":        ClassAuth,
	} {
		t.Run(fixture, func(t *testing.T) {
			count := fakeOpencode(t,
				fakeAttempt{fixture: fixture, code: 1},
				fakeAttempt{fixture: "completed.ndjson"},
			)
			got := Run(context.Background(), testOptions(time.Minute))
			if got.Status != StatusFailed || got.Cause == nil {
				t.Fatalf("Run() = %+v, want failed", got)
			}
			if got.Cause.ProviderClass != class || got.Cause.Attempts != 1 {
				t.Errorf("cause = %+v, want class %q after 1 attempt", got.Cause, class)
			}
			if n := runCount(t, count); n != 1 {
				t.Errorf("opencode ran %d times, want 1", n)
			}
		})
	}
}

// A rate limit is not a fallback class, so it is started again like any
// other provider error: once, since opencode 2 already retries it itself.
func TestRun_RateLimitStillRelaunched(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t,
		fakeAttempt{fixture: "rate_limited.ndjson", code: 1},
		fakeAttempt{fixture: "completed.ndjson"},
	)
	if got := Run(context.Background(), testOptions(time.Minute)); got.Status != StatusCompleted {
		t.Errorf("Run() = %+v, want the review from the second attempt", got)
	}
	if n := runCount(t, count); n != 2 {
		t.Errorf("opencode ran %d times, want 2", n)
	}

	count = fakeOpencode(t, fakeAttempt{fixture: "rate_limited.ndjson", code: 1})
	got := Run(context.Background(), testOptions(time.Minute))
	if got.Cause == nil || got.Cause.ProviderClass != ClassRateLimit || got.Cause.ProviderStatus != 429 {
		t.Errorf("cause = %+v, want rate_limit with status 429", got.Cause)
	}
	if n := runCount(t, count); n != maxProviderRetries+1 {
		t.Errorf("opencode ran %d times, want %d", n, maxProviderRetries+1)
	}
}

func TestRun_StopsOnQuotaError(t *testing.T) {
	// The fake prints the quota error, then hangs as if opencode kept waiting.
	count := fakeOpencode(t, fakeAttempt{fixture: "quota_openai.ndjson", sleep: "60"})
	start := time.Now()
	got := Run(context.Background(), testOptions(2*time.Minute))
	if time.Since(start) > 20*time.Second {
		t.Fatalf("took %s, want an early stop", time.Since(start))
	}
	if got.Cause == nil || got.Cause.Kind != CauseOpencodeError || got.Cause.ProviderClass != ClassQuota {
		t.Fatalf("%+v", got.Cause)
	}
	if n := runCount(t, count); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

// A rate limit is no reason to stop opencode: it may still be retrying.
func TestRun_NoStopOnRateLimit(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t,
		fakeAttempt{fixture: "rate_limited.ndjson", sleep: "3"},
		fakeAttempt{fixture: "completed.ndjson"},
	)
	start := time.Now()
	got := Run(context.Background(), testOptions(time.Minute))
	if time.Since(start) < 2*time.Second {
		t.Errorf("took %s, want opencode left to exit on its own", time.Since(start))
	}
	if got.Status != StatusCompleted {
		t.Errorf("Run() = %+v, want the review from the second attempt", got)
	}
	if n := runCount(t, count); n != 2 {
		t.Errorf("opencode ran %d times, want 2", n)
	}
}

func TestRunEnvIsAddedLast(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	t.Setenv("OPENCODE_API_KEY", "key-a")
	t.Setenv("OTHER_API_KEY", "key-b")
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env.txt")
	fixture, err := filepath.Abs(filepath.Join("testdata", "completed.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nenv > %q\ncat %q\n", envPath, fixture)
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	res := Run(context.Background(), Options{
		ConfigPath: "/tmp/config.json", RepoPath: t.TempDir(), Timeout: time.Minute, Message: "m",
		ExcludeEnv: []string{"OPENCODE_API_KEY", "OTHER_API_KEY"},
		Env:        []string{"OPENCODE_API_KEY=key-b"},
	})
	if res.Status != StatusCompleted {
		t.Fatalf("status = %v", res.Status)
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	env := string(data)
	if !strings.Contains(env, "OPENCODE_API_KEY=key-b\n") || strings.Contains(env, "key-a") || strings.Contains(env, "OTHER_API_KEY") {
		t.Fatalf("env:\n%s", env)
	}
}

// fakeSeen puts an `opencode` on PATH that appends its XDG_DATA_HOME to a file
// and prints stdout, exits code. It returns that file.
func fakeSeen(t *testing.T, stdout string, code int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake opencode is a shell script")
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	out := filepath.Join(dir, "out")
	os.WriteFile(out, []byte(stdout), 0o644)
	script := fmt.Sprintf("#!/bin/sh\necho \"$XDG_DATA_HOME\" >> %q\ncat %q\nexit %d\n", seen, out, code)
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return seen
}

func TestRun_CallerDataDirKept(t *testing.T) {
	seen := fakeSeen(t, `{"type":"step_start","part":{"type":"step-start"}}`+"\n"+
		`{"type":"text","part":{"type":"text","text":"ok"}}`+"\n"+
		`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`+"\n", 0)
	data := t.TempDir()
	opts := testOptions(time.Minute)
	opts.DataDir = data
	if got := Run(context.Background(), opts); got.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", got)
	}
	out, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != data {
		t.Errorf("XDG_DATA_HOME = %q, want the caller's %q", got, data)
	}
	if _, err := os.Stat(data); err != nil {
		t.Errorf("the caller's data directory is gone after Run: %v", err)
	}
}

func TestRun_OnceNoRetry(t *testing.T) {
	shortBackoff(t)
	count := fakeOpencode(t, fakeAttempt{fixture: "fetch_failed.ndjson", code: 1})
	opts := testOptions(time.Minute)
	opts.Once = true
	got := Run(context.Background(), opts)
	if got.Status != StatusFailed || got.Cause.Attempts != 1 {
		t.Errorf("Run() = %+v, want one failed attempt", got)
	}
	if n := runCount(t, count); n != 1 {
		t.Errorf("opencode ran %d times, want 1", n)
	}
}

func TestRun_OnUsage(t *testing.T) {
	fakeSeen(t, `{"type":"step_start","part":{"type":"step-start"}}`+"\n"+
		`{"type":"step_finish","part":{"type":"step-finish","reason":"tool-calls","tokens":{"input":10,"output":2,"reasoning":1,"cache":{"read":5,"write":3}}}}`+"\n"+
		`{"type":"step_start","part":{"type":"step-start"}}`+"\n"+
		`{"type":"text","part":{"type":"text","text":"ok"}}`+"\n"+
		`{"type":"step_finish","part":{"type":"step-finish","reason":"stop","tokens":{"input":20,"output":4,"reasoning":0,"cache":{"read":6,"write":0}}}}`+"\n", 0)
	var got []Usage
	opts := testOptions(time.Minute)
	opts.OnUsage = func(total Usage) { got = append(got, total) }
	if r := Run(context.Background(), opts); r.Status != StatusCompleted {
		t.Fatalf("Run() = %+v, want completed", r)
	}
	want := []Usage{
		{Input: 10, Output: 2, Reasoning: 1, CacheRead: 5, CacheWrite: 3},
		{Input: 30, Output: 6, Reasoning: 1, CacheRead: 11, CacheWrite: 3},
	}
	if !slices.Equal(got, want) {
		t.Errorf("OnUsage totals = %+v, want %+v", got, want)
	}
}
