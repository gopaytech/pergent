package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gopaytech/pergent/internal/result"
	"github.com/gopaytech/pergent/internal/runner"
	"github.com/gopaytech/pergent/internal/sarif"
	"github.com/gopaytech/pergent/internal/scan"
)

const (
	updateToken = "update-token-1"
	// updateWait is how long a test waits for something that must happen.
	updateWait = 20 * time.Second
)

// updateServer records the updates and answers them from a list, repeating
// the last answer. With hold it answers nothing until release or until the
// client goes away.
type updateServer struct {
	*httptest.Server
	held    chan struct{}
	release func()
	answers []int

	mu     sync.Mutex
	bodies [][]byte
	auth   []string
}

func newUpdateServer(t *testing.T, hold bool, answers ...int) *updateServer {
	t.Helper()
	s := &updateServer{held: make(chan struct{}), answers: answers}
	s.release = sync.OnceFunc(func() { close(s.held) })
	if !hold {
		s.release()
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		n := len(s.bodies)
		s.bodies = append(s.bodies, body)
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		select {
		case <-r.Context().Done():
			return
		case <-s.held:
		}
		w.WriteHeader(s.answers[min(n, len(s.answers)-1)])
	}))
	t.Cleanup(func() {
		s.release()
		s.Close()
	})
	return s
}

func (s *updateServer) posts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// update is the envelope of the i-th post, from 0.
func (s *updateServer) update(t *testing.T, i int) scan.Envelope {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var env scan.Envelope
	if err := json.Unmarshal(s.bodies[i], &env); err != nil {
		t.Fatalf("update %d: %v\n%s", i, err, s.bodies[i])
	}
	return env
}

// findings is a valid findings.json with n results, 1 or 2.
func findings(t *testing.T, n int) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(scanFixtures, "findings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []json.RawMessage
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(records[:n])
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// putFindings replaces findings.json in one step, so no check sees half of it.
func putFindings(t *testing.T, dir, data string) {
	t.Helper()
	writeFile(t, dir, "findings.tmp", data)
	if err := os.Rename(filepath.Join(dir, "findings.tmp"), filepath.Join(dir, "findings.json")); err != nil {
		t.Fatal(err)
	}
}

// lockedBuffer is a log a test can read while the scan still writes it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// liveScan is a runScan call whose opencode runs until the test ends it, so
// the test writes the files and sends the ticks.
type liveScan struct {
	*scanTest
	// stderr replaces scanTest's.
	stderr lockedBuffer
	t      *testing.T
	head   string
	out    string // the output folder, set once opencode runs
	result string // the final envelope's file
	// seen is what opencode was started with.
	seen runner.Options
	end  chan runner.RunResult
	exit chan int
	// polls counts the stats reads, and tokens is what each one gives.
	polls, tokens atomic.Int32
}

// startScan starts a scan that sends its updates to url. With f, f is its
// opencode, and out stays empty.
func startScan(t *testing.T, url string, f *fakeScan, args ...string) *liveScan {
	t.Helper()
	t.Setenv("PERGENT_RESULT_TOKEN", updateToken)
	t.Setenv("PERGENT_SCAN_UPDATE_URL", url)
	repo, head := scanClone(t, nil)
	l := &liveScan{scanTest: newScanTest(), t: t, head: head, result: resultFile(t),
		end: make(chan runner.RunResult, 1), exit: make(chan int, 1)}
	l.tokens.Store(70)
	started := make(chan runner.Options, 1)
	run := func(ctx context.Context, o runner.Options) runner.RunResult {
		started <- o
		select {
		case res := <-l.end:
			return res
		case <-ctx.Done():
			return stoppedRun(ctx)
		}
	}
	if f != nil {
		run = f.run(t)
	}
	stats := func(ctx context.Context, dir string) (runner.Stats, error) {
		l.polls.Add(1)
		return fixedStats(int(l.tokens.Load()))(ctx, dir)
	}
	args = append([]string{"--repo-path", repo, "--skill", scanSkillDir(t), "--result", l.result}, args...)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		d := l.deps(run, stats)
		d.Stderr = &l.stderr
		l.exit <- runScan(ctx, args, d)
	}()
	t.Cleanup(func() {
		cancel()
		<-ended
	})
	if f == nil {
		select {
		case l.seen = <-started:
			l.out = outputDirOf(t, l.seen.Message)
		case <-time.After(updateWait):
			t.Fatal("opencode was not started")
		}
	}
	return l
}

func (l *liveScan) sendTick() {
	l.t.Helper()
	select {
	case l.tick <- time.Now():
	case <-time.After(updateWait):
		l.t.Fatal("the scan takes no tick")
	}
}

// tickUntil sends ticks until ok.
func (l *liveScan) tickUntil(what string, ok func() bool) {
	l.t.Helper()
	for deadline := time.Now().Add(updateWait); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatalf("waited %s for %s", updateWait, what)
		}
		l.sendTick()
	}
}

// waitPosts sends ticks until the server has n posts. The scan may not have
// the answer of the last one yet: waitLog waits for that.
func (l *liveScan) waitPosts(s *updateServer, n int) {
	l.t.Helper()
	l.tickUntil("a post", func() bool { return s.posts() >= n })
}

// waitLog waits until the scan logged line.
func (l *liveScan) waitLog(line string) {
	l.t.Helper()
	for deadline := time.Now().Add(updateWait); !strings.Contains(l.stderr.String(), line+"\n"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatalf("waited %s for the log line %q", updateWait, line)
		}
	}
}

// waitStats sends ticks until the scan has the answer of a stats read that
// started after the call: the next read starts only then.
func (l *liveScan) waitStats() {
	l.t.Helper()
	n := l.polls.Load()
	l.tickUntil("a stats read", func() bool { return l.polls.Load() >= n+2 })
}

// wait returns the final envelope. The scan must exit 0.
func (l *liveScan) wait() scan.Envelope {
	l.t.Helper()
	select {
	case code := <-l.exit:
		if code != 0 {
			l.t.Fatalf("exit %d, want 0; stderr:\n%s", code, l.stderr.String())
		}
	case <-time.After(updateWait):
		l.t.Fatal("no final result")
	}
	return readEnvelope(l.t, l.result)
}

// finish lets opencode end on its own and returns the final envelope.
func (l *liveScan) finish() scan.Envelope {
	l.t.Helper()
	l.end <- runner.RunResult{Status: runner.StatusCompleted, Output: "done"}
	return l.wait()
}

func resultsOf(env scan.Envelope) int { return len(env.SARIF.Runs[0].Results) }

// updateLines are the log lines about updates.
func updateLines(logs string) []string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "update") {
			out = append(out, line)
		}
	}
	return out
}

func TestScanUpdateSent(t *testing.T) {
	scanEnv(t, nil)
	srv := newUpdateServer(t, true, 204)
	l := startScan(t, srv.URL, nil)
	copyFile(t, filepath.Join(scanFixtures, "coverage-ledger.json"), filepath.Join(l.out, "coverage-ledger.json"))
	copyFile(t, filepath.Join(scanFixtures, "run-metadata.json"), filepath.Join(l.out, "run-metadata.json"))
	putFindings(t, l.out, findings(t, 2))
	l.waitPosts(srv, 1)
	// While the first post is held no other check starts. So every later
	// check has the usage of these reads.
	l.waitStats()
	l.tokens.Store(90)
	l.waitStats()
	srv.release()
	l.waitLog("scan: sent an update with 2 findings")
	for range 3 {
		l.sendTick()
	}
	l.waitStats()
	if n := srv.posts(); n != 1 {
		t.Fatalf("%d posts of one version, want 1", n)
	}
	if srv.auth[0] != "Bearer "+updateToken {
		t.Errorf("authorization %q", srv.auth[0])
	}
	env := srv.update(t, 0)
	if env.Status != "partial" || env.Reason != "the scan is still running" || resultsOf(env) != 2 || env.Commit != l.head {
		t.Errorf("update: status %q reason %q, %d results, commit %q", env.Status, env.Reason, resultsOf(env), env.Commit)
	}
	if env.Usage.Source != "stream" {
		t.Errorf("usage %+v, want the stream's: no stats were read before the first tick", env.Usage)
	}
	if len(env.State) != 2 || env.State["findings.json"] == "" || env.State["coverage-ledger.json"] == "" {
		t.Errorf("state %v, want both state files", env.State)
	}

	putFindings(t, l.out, findings(t, 1))
	l.waitPosts(srv, 2)
	l.waitLog("scan: sent an update with 1 findings")
	env = srv.update(t, 1)
	if resultsOf(env) != 1 {
		t.Errorf("second update: %d results, want 1", resultsOf(env))
	}
	if env.Usage.Source != "stats_poll" || env.Usage.Tokens.Input != 90 || env.Usage.Subagents != 2 {
		t.Errorf("second update: usage %+v, want the last stats read", env.Usage)
	}

	if env := l.finish(); env.Status != "complete" || env.Reason != "" || resultsOf(env) != 1 {
		t.Errorf("final: status %q reason %q, %d results; want complete, 1", env.Status, env.Reason, resultsOf(env))
	}
	if n := srv.posts(); n != 2 {
		t.Errorf("%d posts, want 2", n)
	}
	logs := l.stderr.String()
	want := []string{"scan: sent an update with 2 findings", "scan: sent an update with 1 findings"}
	if got := updateLines(logs); !slices.Equal(got, want) {
		t.Errorf("log lines %q, want %q", got, want)
	}
	if strings.Contains(logs, updateToken) || strings.Contains(logs, srv.URL) {
		t.Errorf("the log holds the token or the URL:\n%s", logs)
	}
}

// An update says about the scan what the final envelope says. The session is
// read only at the end, so its compactions are unread.
func TestScanUpdateEnvelope(t *testing.T) {
	scanEnv(t, nil)
	prior := t.TempDir()
	writeFile(t, prior, "prior.json", `{"state":{"findings.json":"[]","coverage-ledger.json":"[]"},"dismissed":[],`+
		`"continue":{"skill_commit":"0000000000000000000000000000000000000000","changed_files":["a.go"]}}`)
	srv := newUpdateServer(t, false, 204)
	l := startScan(t, srv.URL, nil, "--compaction", "--categories", "injection,obvious", "--prior", filepath.Join(prior, "prior.json"))
	putFindings(t, l.out, findings(t, 2))
	l.waitPosts(srv, 1)
	final, env := l.finish(), srv.update(t, 0)
	if env.Commit != final.Commit || env.Skill != final.Skill || !slices.Equal(env.Categories, final.Categories) ||
		env.ContinueIgnored != final.ContinueIgnored {
		t.Errorf("update %+v, final %+v: want the same commit, skill, categories and continue_ignored", env, final)
	}
	if len(env.Categories) != 2 || env.ContinueIgnored != "the skill changed" {
		t.Errorf("categories %v, continue_ignored %q", env.Categories, env.ContinueIgnored)
	}
	if env.Compaction == nil || !env.Compaction.Unread || env.Compaction.Count != 0 {
		t.Errorf("compaction %+v, want unread", env.Compaction)
	}
}

// updateTest is an updater on its own, with one check at a time.
type updateTest struct {
	*scanUpdater
	t    *testing.T
	dir  string
	logs bytes.Buffer
}

func newUpdateTest(t *testing.T, url string) *updateTest {
	t.Helper()
	m, _, schema, err := loadScanSkill(scanSkillDir(t))
	if err != nil {
		t.Fatal(err)
	}
	u := &updateTest{t: t, dir: t.TempDir()}
	u.scanUpdater = newScanUpdater(context.Background(), log.New(&u.logs, "", 0), result.Target{URL: url, Token: updateToken},
		scan.EndInput{Commit: scanSHA, Manifest: m}, schema, u.dir)
	t.Cleanup(func() { u.stop() })
	return u
}

// check runs n whole checks.
func (u *updateTest) check(n int) {
	u.t.Helper()
	for range n {
		u.tick(scan.Usage{})
		select {
		case <-u.checking:
		case <-time.After(updateWait):
			u.t.Fatal("the check does not end")
		}
	}
}

func TestScanUpdateSkips(t *testing.T) {
	const notValid = "scan: findings.json is not valid yet, so no update was sent"
	for _, c := range []struct {
		name  string
		write func(t *testing.T, dir string)
		log   []string
	}{
		{"missing", func(*testing.T, string) {}, nil},
		{"half a file", func(t *testing.T, dir string) {
			all := findings(t, 2)
			putFindings(t, dir, all[:len(all)/2])
		}, []string{notValid}},
		{"a link", func(t *testing.T, dir string) {
			writeFile(t, dir, "real.json", findings(t, 2))
			if err := os.Symlink(filepath.Join(dir, "real.json"), filepath.Join(dir, "findings.json")); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"over 5 MiB", func(t *testing.T, dir string) {
			putFindings(t, dir, findings(t, 2)+strings.Repeat(" ", 5<<20))
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newUpdateServer(t, false, 204)
			u := newUpdateTest(t, srv.URL)
			c.write(t, u.dir)
			u.check(3)
			if n := srv.posts(); n != 0 {
				t.Fatalf("%d posts, want none", n)
			}
			putFindings(t, u.dir, findings(t, 2))
			u.check(1)
			if n := srv.posts(); n != 1 {
				t.Errorf("%d posts once the file is valid, want 1", n)
			}
			want := append(slices.Clone(c.log), "scan: sent an update with 2 findings")
			if got := updateLines(u.logs.String()); !slices.Equal(got, want) {
				t.Errorf("log lines %q, want %q", got, want)
			}
		})
	}
	t.Run("a sarif skill", func(t *testing.T) {
		scanEnv(t, nil)
		srv := newUpdateServer(t, false, 204)
		l := startScan(t, srv.URL, nil, "--skill", sarifSkill(t))
		data, err := json.Marshal(sarif.Empty(sarif.Driver{Name: "x"}))
		if err != nil {
			t.Fatal(err)
		}
		putFindings(t, l.out, string(data))
		l.waitStats()
		if env := l.finish(); env.Status != "complete" {
			t.Errorf("status %q reason %q, want complete", env.Status, env.Reason)
		}
		if n := srv.posts(); n != 0 {
			t.Errorf("%d posts, want none", n)
		}
	})
}

func TestScanUpdateAnswers(t *testing.T) {
	sent := []string{"scan: sent an update with 2 findings", "scan: sent an update with 1 findings"}
	noMore := func(code string) []string {
		return []string{"scan: no more updates: the server replied " + code}
	}
	refused := func(code string) []string {
		return []string{"warning: an update was refused: server replied " + code}
	}
	notSent := func(code string) []string {
		return []string{"warning: an update was not sent: server replied " + code}
	}
	// Each case does 3 checks of one version, then 2 of a changed one.
	for _, c := range []struct {
		name        string
		answers     []int
		same, after int // the posts after each part
		log         []string
	}{
		{"200", []int{200}, 1, 2, sent},
		{"204", []int{204}, 1, 2, sent},
		{"401", []int{401}, 1, 1, noMore("401")},
		{"404", []int{404}, 1, 1, noMore("404")},
		{"405", []int{405}, 1, 1, noMore("405")},
		{"409", []int{409}, 1, 1, noMore("409")},
		{"413", []int{413}, 1, 2, refused("413")},
		{"422", []int{422}, 1, 2, refused("422")},
		{"302", []int{302}, 3, 5, notSent("302")},
		{"403", []int{403}, 3, 5, notSent("403")},
		{"429", []int{429}, 3, 5, notSent("429")},
		{"503", []int{503}, 3, 5, notSent("503")},
		{"each code once", []int{503, 500, 503, 422, 204}, 3, 4, slices.Concat(notSent("503"), notSent("500"), refused("422"))},
		{"sent on a later try", []int{503, 204}, 2, 3, slices.Concat(notSent("503"), sent)},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newUpdateServer(t, false, c.answers...)
			u := newUpdateTest(t, srv.URL)
			putFindings(t, u.dir, findings(t, 2))
			u.check(3)
			if n := srv.posts(); n != c.same {
				t.Errorf("%d posts of the first version, want %d", n, c.same)
			}
			putFindings(t, u.dir, findings(t, 1))
			u.check(2)
			if n := srv.posts(); n != c.after {
				t.Errorf("%d posts after the change, want %d", n, c.after)
			}
			if got := updateLines(u.logs.String()); !slices.Equal(got, c.log) {
				t.Errorf("log lines %q, want %q", got, c.log)
			}
			// Every valid version is kept, whatever the server says.
			if s := u.stop(); s == nil || len(s.Out.Results) != 1 {
				t.Errorf("kept %+v, want the changed version", s)
			}
		})
	}
	t.Run("no answer", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		u := newUpdateTest(t, srv.URL)
		putFindings(t, u.dir, findings(t, 2))
		u.check(3)
		putFindings(t, u.dir, findings(t, 1))
		u.check(2)
		logs := u.logs.String()
		got := updateLines(logs)
		if len(got) != 1 || !strings.HasPrefix(got[0], "warning: an update was not sent: request failed: ") {
			t.Errorf("log lines %q, want one warning", got)
		}
		if strings.Contains(logs, updateToken) || strings.Contains(logs, srv.URL) {
			t.Errorf("the log holds the token or the URL: %s", logs)
		}
		if s := u.stop(); s == nil || len(s.Out.Results) != 1 {
			t.Errorf("kept %+v, want the changed version", s)
		}
	})
}

// A version that was sent and comes back is kept again, but not sent again.
func TestScanUpdateSameVersionAgain(t *testing.T) {
	srv := newUpdateServer(t, false, 204)
	u := newUpdateTest(t, srv.URL)
	for _, data := range []string{findings(t, 2), `[{"verdict":`, findings(t, 2)} {
		putFindings(t, u.dir, data)
		u.check(2)
	}
	if n := srv.posts(); n != 1 {
		t.Errorf("%d posts, want 1", n)
	}
	if s := u.stop(); s == nil || len(s.Out.Results) != 2 {
		t.Errorf("kept %+v, want the version that was sent", s)
	}
}

func TestScanUpdateStop(t *testing.T) {
	t.Run("no updater", func(t *testing.T) {
		var u *scanUpdater
		u.tick(scan.Usage{})
		if s := u.stop(); s != nil {
			t.Errorf("stop = %+v, want nil", s)
		}
	})
	t.Run("no check ran", func(t *testing.T) {
		srv := newUpdateServer(t, false, 204)
		u := newUpdateTest(t, srv.URL)
		putFindings(t, u.dir, findings(t, 2))
		for range 2 {
			if s := u.stop(); s != nil {
				t.Errorf("stop = %+v, want nil", s)
			}
		}
		u.tick(scan.Usage{})
		if u.checking != nil || srv.posts() != 0 {
			t.Error("a check started after stop")
		}
	})
	t.Run("a check after the end", func(t *testing.T) {
		srv := newUpdateServer(t, false, 204)
		u := newUpdateTest(t, srv.URL)
		putFindings(t, u.dir, findings(t, 2))
		u.cancel()
		u.scanUpdater.check(scan.Usage{}) // no check runs beside the test
		if u.kept == nil || len(u.kept.Out.Results) != 2 {
			t.Errorf("kept %+v, want the valid version", u.kept)
		}
		if srv.posts() != 0 {
			t.Error("a post after the end")
		}
	})
	t.Run("a post under way", func(t *testing.T) {
		srv := newUpdateServer(t, true, 204)
		u := newUpdateTest(t, srv.URL)
		putFindings(t, u.dir, findings(t, 2))
		u.tick(scan.Usage{})
		for deadline := time.Now().Add(updateWait); srv.posts() == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no post")
			}
		}
		if s := u.stop(); s == nil || len(s.Out.Results) != 2 {
			t.Errorf("stop = %+v, want the version of the post", s)
		}
		if got := u.logs.String(); got != "" {
			t.Errorf("log %q, want none: stop cancelled the post", got)
		}
	})
}

func TestScanUpdateDoesNotBlock(t *testing.T) {
	scanEnv(t, nil)
	srv := newUpdateServer(t, true, 204)
	l := startScan(t, srv.URL, nil)
	copyFile(t, filepath.Join(scanFixtures, "run-metadata.json"), filepath.Join(l.out, "run-metadata.json"))
	putFindings(t, l.out, findings(t, 2))
	l.waitPosts(srv, 1)
	l.waitStats() // the stats reads go on
	putFindings(t, l.out, findings(t, 1))
	l.waitStats()
	if n := srv.posts(); n != 1 {
		t.Errorf("%d posts while the first is held, want 1", n)
	}
	if env := l.finish(); env.Status != "complete" || resultsOf(env) != 1 {
		t.Errorf("final: status %q reason %q, %d results; want complete, 1", env.Status, env.Reason, resultsOf(env))
	}
	if n := srv.posts(); n != 1 {
		t.Errorf("%d posts, want 1", n)
	}
	if got := updateLines(l.stderr.String()); len(got) != 0 {
		t.Errorf("log lines %q, want none: the scan's end cancelled the post", got)
	}
}

func TestScanUpdateBrokenAtTheEnd(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer int
		log    string
	}{
		{"sent", 204, "scan: sent an update with 2 findings"},
		{"refused with 404", 404, "scan: no more updates: the server replied 404"},
	} {
		t.Run(c.name, func(t *testing.T) {
			scanEnv(t, nil)
			srv := newUpdateServer(t, false, c.answer)
			l := startScan(t, srv.URL, nil)
			all := findings(t, 2)
			putFindings(t, l.out, all)
			l.waitPosts(srv, 1)
			l.waitLog(c.log)
			putFindings(t, l.out, all[:len(all)/2])
			env := l.finish()
			const reason = "findings.json did not pass the skill's schema check; the findings are from an earlier update"
			if env.Status != "partial" || env.Reason != reason || resultsOf(env) != 2 {
				t.Errorf("status %q reason %q, %d results; want partial, %q, 2", env.Status, env.Reason, resultsOf(env), reason)
			}
		})
	}
}

func TestScanUpdateOff(t *testing.T) {
	scanEnv(t, nil)
	l := startScan(t, "", nil)
	all := findings(t, 2)
	putFindings(t, l.out, all)
	l.waitStats()
	putFindings(t, l.out, all[:len(all)/2])
	env := l.finish()
	if env.Status != "failed" || env.Reason != "findings.json did not pass the skill's schema check" || resultsOf(env) != 0 {
		t.Errorf("status %q reason %q, %d results; want failed, the schema check, none", env.Status, env.Reason, resultsOf(env))
	}
	if got := updateLines(l.stderr.String()); len(got) != 0 {
		t.Errorf("log lines %q, want none", got)
	}
}

func TestScanUpdateRedacts(t *testing.T) {
	const key = "sk-live-0123456789abcdef"
	scanEnv(t, map[string]string{"OPENCODE_API_KEY": key})
	srv := newUpdateServer(t, false, 204)
	l := startScan(t, srv.URL, nil)
	const text = "The search term is joined into a query."
	data := strings.Replace(findings(t, 2), text, "The key is "+key+".", 1)
	if !strings.Contains(data, key) {
		t.Fatal("the fixture has no such description")
	}
	putFindings(t, l.out, data)
	l.waitPosts(srv, 1)
	l.finish()
	if body := string(srv.bodies[0]); strings.Contains(body, key) || !strings.Contains(body, "The key is [REDACTED].") {
		t.Errorf("the update is not redacted:\n%s", body)
	}
}

func TestScanUpdateEnv(t *testing.T) {
	t.Run("opencode gets neither", func(t *testing.T) {
		scanEnv(t, nil)
		l := startScan(t, "http://127.0.0.1:1/u", nil)
		for _, name := range []string{"PERGENT_SCAN_UPDATE_URL", "PERGENT_RESULT_TOKEN"} {
			if !slices.Contains(l.seen.ExcludeEnv, name) {
				t.Errorf("ExcludeEnv %v has no %s", l.seen.ExcludeEnv, name)
			}
		}
	})
	t.Run("no token", func(t *testing.T) {
		scanEnv(t, map[string]string{"PERGENT_SCAN_UPDATE_URL": "http://127.0.0.1:1/u"})
		repo, _ := scanClone(t, nil)
		out := resultFile(t)
		st, f := newScanTest(), &fakeScan{}
		code := runScan(context.Background(), []string{"--repo-path", repo, "--skill", scanSkillDir(t), "--result", out},
			st.deps(f.run(t), fixedStats(1)))
		if code != 2 || f.calls.Load() != 0 {
			t.Fatalf("exit %d, %d runs; want 2 and none", code, f.calls.Load())
		}
		if !strings.Contains(st.stderr.String(), "usage: PERGENT_SCAN_UPDATE_URL requires PERGENT_RESULT_TOKEN\n") {
			t.Errorf("stderr:\n%s", st.stderr.String())
		}
		if env := readEnvelope(t, out); env.Status != "failed" {
			t.Errorf("status %q, want failed", env.Status)
		}
	})
}

func TestScanUpdateSignal(t *testing.T) {
	scanEnv(t, nil)
	srv := newUpdateServer(t, true, 204)
	l := startScan(t, srv.URL, nil)
	putFindings(t, l.out, findings(t, 2))
	l.waitPosts(srv, 1)
	l.signals <- syscall.SIGTERM
	env := l.wait()
	if env.Status != "partial" || env.Reason != "cancelled" || resultsOf(env) != 2 {
		t.Errorf("status %q reason %q, %d results; want partial, cancelled, 2", env.Status, env.Reason, resultsOf(env))
	}
	if got := updateLines(l.stderr.String()); len(got) != 0 {
		t.Errorf("log lines %q, want none", got)
	}
}

// The updates go on in the follow-up.
func TestScanUpdateFollowUp(t *testing.T) {
	scanEnv(t, nil)
	srv := newUpdateServer(t, false, 204)
	posted := make(chan struct{})
	f := &fakeScan{sessionID: "ses_scan", follow: func(ctx context.Context, out string, _ runner.Options) runner.RunResult {
		putFindings(t, out, findings(t, 2))
		select {
		case <-posted:
		case <-ctx.Done():
		}
		return runner.RunResult{Status: runner.StatusCompleted, Output: "done", SessionID: "ses_scan"}
	}}
	l := startScan(t, srv.URL, f)
	l.waitPosts(srv, 1)
	close(posted)
	l.wait()
	if env := srv.update(t, 0); env.Reason != "the scan is still running" || resultsOf(env) != 2 {
		t.Errorf("update: reason %q, %d results", env.Reason, resultsOf(env))
	}
}

// Past the budget a tick starts no check.
func TestScanUpdateNotPastBudget(t *testing.T) {
	srv := newUpdateServer(t, false, 204)
	u := newUpdateTest(t, srv.URL)
	tick, stopped := make(chan time.Time), make(chan struct{})
	s := &scanner{logger: log.New(io.Discard, "", 0), in: scanInputs{budget: 50}, updates: u.scanUpdater}
	stats := func(ctx context.Context, dir string) (runner.Stats, error) {
		// The check of the tick before the budget ends first, so it does not
		// see the file that Run writes.
		<-u.checking
		return fixedStats(70)(ctx, dir)
	}
	s.d = scanDeps{Tick: tick, Stats: stats, Run: func(ctx context.Context, _ runner.Options) runner.RunResult {
		<-ctx.Done()
		close(stopped)
		putFindings(t, u.dir, findings(t, 2))
		for range 3 {
			tick <- time.Now()
		}
		return stoppedRun(ctx)
	}}
	go func() { tick <- time.Now() }()
	if _, got := s.run(context.Background(), runner.Options{}, "", runUsage{}); !got.budgetHit {
		t.Fatal("the budget was not hit")
	}
	<-stopped
	if kept := u.stop(); kept != nil || srv.posts() != 0 {
		t.Errorf("kept %+v, %d posts; want no check after the budget", kept, srv.posts())
	}
}
