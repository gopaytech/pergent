package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeServer struct {
	srv          *httptest.Server
	mu           sync.Mutex
	requests     int
	statuses     []map[string]any
	bundleCode   int
	bundle409    int
	bundle       map[string]any
	statusCode   int
	waitSeconds  int
	sleeps       []time.Duration
	nameFilePath string
	exe          string
	defaultName  string
	stderrW      io.Writer
	// dl answers any other path, such as a download. Nil means 404.
	dl func(w http.ResponseWriter, r *http.Request)
}

func newFakeServer(t *testing.T, bundle map[string]any) *fakeServer {
	t.Helper()
	// The inner command must start with "agent" or "scan". A test script drops
	// that word and runs the rest with sh.
	if a, ok := bundle["args"].([]string); ok && len(a) > 0 && a[0] != "agent" && a[0] != "scan" {
		bundle["args"] = append([]string{"agent"}, a...)
	}
	f := &fakeServer{bundleCode: 200, bundle: bundle, statusCode: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests++
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/actors/actor-1/bundle":
			if f.bundle409 != 0 {
				if f.bundle409 > 0 {
					f.bundle409--
				}
				w.WriteHeader(409)
				return
			}
			if f.bundleCode != 200 {
				w.WriteHeader(f.bundleCode)
				return
			}
			_ = json.NewEncoder(w).Encode(f.bundle)
		case r.Method == http.MethodPost && r.URL.Path == "/actors/actor-1/status":
			body, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			f.statuses = append(f.statuses, m)
			if f.statusCode != 200 {
				w.WriteHeader(f.statusCode)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]int{"wait_seconds": f.waitSeconds})
		default:
			if f.dl != nil {
				f.dl(w, r)
				return
			}
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	f.nameFilePath = filepath.Join(t.TempDir(), "name")
	if err := os.WriteFile(f.nameFilePath, []byte("actor-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.exe = filepath.Join(t.TempDir(), "fake-pergent")
	if err := os.WriteFile(f.exe, []byte("#!/bin/sh\nshift\nexec /bin/sh \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeServer) run(t *testing.T, token string, environ []string, args ...string) (int, string) {
	t.Helper()
	var stderr bytes.Buffer
	var errW io.Writer = &stderr
	if f.stderrW != nil {
		errW = f.stderrW
	}
	if args == nil {
		args = []string{"--base-url", f.srv.URL, "--name-file", f.nameFilePath}
	}
	code := runActorRun(context.Background(), args, actorRunDeps{
		Getenv: func(k string) string {
			if k == "PERGENT_RESULT_TOKEN" {
				return token
			}
			return ""
		},
		Environ:         func() []string { return environ },
		Stderr:          errW,
		Executable:      func() (string, error) { return f.exe, nil },
		DefaultNameFile: f.defaultName,
		HTTP:            f.srv.Client(),
		Sleep:           func(d time.Duration) { f.sleeps = append(f.sleeps, d) },
	})
	return code, stderr.String()
}

func (f *fakeServer) post(i int) (string, int, string) {
	s := f.statuses[i]
	return s["step"].(string), int(s["exit_code"].(float64)), s["log_tail"].(string)
}

func TestActorRunReview(t *testing.T) {
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "echo hi; exit 0"},
		"checkout": map[string]any{"script": "exit 0"},
	})
	f.waitSeconds = 12
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 2 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if s, c, _ := f.post(0); s != "checkout" || c != 0 {
		t.Errorf("post 0 = %s/%d", s, c)
	}
	s, c, tail := f.post(1)
	if s != "exit" || c != 0 || !strings.Contains(tail, "hi") {
		t.Errorf("post 1 = %s/%d %q", s, c, tail)
	}
	if len(f.sleeps) != 1 || f.sleeps[0] != 12*time.Second {
		t.Errorf("sleeps = %v", f.sleeps)
	}
}

func TestActorRunSecurity(t *testing.T) {
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "exit 4"}, "checkout": nil,
	})
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 4 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 1 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if s, c, _ := f.post(0); s != "exit" || c != 4 {
		t.Errorf("post = %s/%d", s, c)
	}
	if len(f.sleeps) != 0 {
		t.Errorf("sleeps = %v", f.sleeps)
	}
}

func TestActorRunCheckoutFails(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "touch " + marker},
		"checkout": map[string]any{"script": "exit 5"},
	})
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 5 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 1 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if s, c, _ := f.post(0); s != "checkout" || c != 5 {
		t.Errorf("post = %s/%d", s, c)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("inner ran after a failed checkout")
	}
}

func TestActorRunBadPath(t *testing.T) {
	root := t.TempDir()
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "exit 0"},
		"files": []map[string]any{{"path": "in/x", "mode": 0, "data": base64.StdEncoding.EncodeToString([]byte("x"))}},
	})
	t.Chdir(root)
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 70 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 1 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if s, c, _ := f.post(0); s != "bundle" || c != 70 {
		t.Errorf("post = %s/%d", s, c)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Errorf("wrote %d entries under the root", len(entries))
	}
}

func TestActorRunBundle401(t *testing.T) {
	f := newFakeServer(t, nil)
	f.bundleCode = 401
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 70 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 1 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if s, c, _ := f.post(0); s != "bundle" || c != 70 {
		t.Errorf("post = %s/%d", s, c)
	}
}

func TestActorRunStatusDown(t *testing.T) {
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "exit 0"},
	})
	f.statusCode = 503
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
}

func TestActorRunUsage(t *testing.T) {
	f := newFakeServer(t, map[string]any{"version": 1, "args": []string{"-c", "exit 0"}})
	f.defaultName = filepath.Join(t.TempDir(), "no-such-default")
	for _, args := range [][]string{
		{"--name-file", f.nameFilePath},
		{"--base-url=ftp://x", "--name-file", f.nameFilePath},
		{"--base-url=https://u:p@x", "--name-file", f.nameFilePath},
		{"--base-url", f.srv.URL}, // the default name file does not exist
		{"--base-url", f.srv.URL, "--name-file", filepath.Join(t.TempDir(), "missing")},
	} {
		if code, _ := f.run(t, "PLACEHOLDER", nil, args...); code != 2 {
			t.Errorf("%v: exit = %d", args, code)
		}
	}
	empty := filepath.Join(t.TempDir(), "empty")
	_ = os.WriteFile(empty, []byte(" \n"), 0o644)
	if code, _ := f.run(t, "PLACEHOLDER", nil, "--base-url", f.srv.URL, "--name-file", empty); code != 2 {
		t.Errorf("empty name: exit = %d", code)
	}
	if f.requests != 0 {
		t.Errorf("requests = %d", f.requests)
	}
	// The message names the path and keeps the cause.
	_, msg := f.run(t, "PLACEHOLDER", nil, "--base-url", f.srv.URL)
	if !strings.Contains(msg, f.defaultName) || !strings.Contains(msg, "no such file") {
		t.Errorf("message = %q", msg)
	}
}

func TestActorRunDefaultNameFile(t *testing.T) {
	f := newFakeServer(t, map[string]any{"version": 1, "args": []string{"-c", "exit 0"}})
	f.defaultName = f.nameFilePath
	code, msg := f.run(t, "PLACEHOLDER", nil, "--base-url", f.srv.URL)
	if code != 0 {
		t.Fatalf("exit = %d: %s", code, msg)
	}
	if len(f.statuses) != 1 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
}

func TestActorRunNoToken(t *testing.T) {
	f := newFakeServer(t, map[string]any{"version": 1, "args": []string{"-c", "exit 0"}})
	if code, _ := f.run(t, "", nil); code != 2 {
		t.Fatalf("exit = %d", code)
	}
	if f.requests != 0 {
		t.Errorf("requests = %d", f.requests)
	}
}

func TestActorRunEnvKept(t *testing.T) {
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", `printf %s "$OPENCODE_API_KEY"`},
		"env": map[string]string{"OPENCODE_API_KEY": "real"},
	})
	code, _ := f.run(t, "PLACEHOLDER", []string{"OPENCODE_API_KEY=PLACEHOLDER"})
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if _, _, tail := f.post(0); tail != "PLACEHOLDER" {
		t.Errorf("tail = %q", tail)
	}
}

func TestActorRunBundleNotReadyThenOK(t *testing.T) {
	f := newFakeServer(t, map[string]any{"version": 1, "args": []string{"-c", "exit 0"}})
	f.bundle409 = 5
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.sleeps) != 5 {
		t.Fatalf("sleeps = %v", f.sleeps)
	}
	for _, d := range f.sleeps {
		if d != 2*time.Second {
			t.Errorf("sleep = %v", d)
		}
	}
}

func TestActorRunBundleNeverReady(t *testing.T) {
	f := newFakeServer(t, nil)
	f.bundle409 = -1
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 70 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 1 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if s, c, _ := f.post(0); s != "bundle" || c != 70 {
		t.Errorf("post = %s/%d", s, c)
	}
}

func TestActorRunPlaceholderTokensKept(t *testing.T) {
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", `printf "%s,%s" "$PERGENT_RESULT_TOKEN" "$GIT_TOKEN"`},
		"env": map[string]string{"PERGENT_RESULT_TOKEN": "real", "GIT_TOKEN": "real"},
	})
	code, _ := f.run(t, "PLACEHOLDER", []string{"PERGENT_RESULT_TOKEN=PLACEHOLDER", "GIT_TOKEN=PLACEHOLDER"})
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if _, _, tail := f.post(0); tail != "PLACEHOLDER,PLACEHOLDER" {
		t.Errorf("tail = %q", tail)
	}
}

func TestActorRunCheckoutStatusDown(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "touch " + marker},
		"checkout": map[string]any{"script": "exit 0"},
	})
	f.statusCode = 503
	code, msg := f.run(t, "PLACEHOLDER", nil)
	if code != 70 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(msg, "checkout status not delivered; not running the agent") {
		t.Errorf("stderr = %q", msg)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the agent ran without a delivered checkout status")
	}
	for _, s := range f.statuses {
		if s["step"] != "checkout" {
			t.Errorf("unexpected post %v", s)
		}
	}
}

func TestActorRunBadArgs(t *testing.T) {
	for _, args := range [][]string{{}, {"review", "x"}} {
		root := t.TempDir()
		f := newFakeServer(t, map[string]any{
			"version": 1, "args": args,
			"files": []map[string]any{{"path": filepath.Join(root, "x"), "mode": 0, "data": base64.StdEncoding.EncodeToString([]byte("x"))}},
		})
		// newFakeServer must not rewrite these.
		f.bundle["args"] = args
		code, _ := f.run(t, "PLACEHOLDER", nil)
		if code != 70 {
			t.Fatalf("%v: exit = %d", args, code)
		}
		if len(f.statuses) != 1 {
			t.Fatalf("%v: posts = %d", args, len(f.statuses))
		}
		if s, c, _ := f.post(0); s != "bundle" || c != 70 {
			t.Errorf("post = %s/%d", s, c)
		}
		if _, err := os.Stat(filepath.Join(root, "x")); err == nil {
			t.Errorf("%v: a file was written", args)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestActorRunBrokenStderr(t *testing.T) {
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "echo hello"},
		"checkout": map[string]any{"script": "echo co"},
	})
	f.stderrW = brokenWriter{}
	code, _ := f.run(t, "PLACEHOLDER", nil)
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if len(f.statuses) != 2 {
		t.Fatalf("posts = %d", len(f.statuses))
	}
	if _, _, tail := f.post(1); !strings.Contains(tail, "hello") {
		t.Errorf("tail = %q", tail)
	}
}

func TestActorRunCheckoutEnvIsProcessEnv(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	f := newFakeServer(t, map[string]any{
		"version": 1, "args": []string{"-c", "exit 0"},
		"env":      map[string]string{"ONLY_BUNDLE": "yes"},
		"checkout": map[string]any{"script": `printf "%s|%s" "$ONLY_BUNDLE" "$FROM_PROC" > ` + out},
	})
	code, _ := f.run(t, "PLACEHOLDER", []string{"FROM_PROC=p", "PATH=/usr/bin:/bin"})
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	got, _ := os.ReadFile(out)
	if string(got) != "|p" {
		t.Errorf("checkout env = %q", got)
	}
}

// dlBundle is a bundle with the given downloads and an inner script that
// prints "ran" so a test can see that the agent started.
func dlBundle(downloads ...map[string]any) map[string]any {
	return map[string]any{"version": 1, "args": []string{"-c", "echo ran"}, "downloads": downloads}
}

func TestActorRunDownloadNoResultGoesOn(t *testing.T) {
	dir := t.TempDir()
	f := newFakeServer(t, dlBundle(map[string]any{"url": "/runs/r/rev", "path": filepath.Join(dir, "rev.json")}))
	f.dl = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Pergent-Result", "none")
		w.WriteHeader(404)
	}
	code, stderr := f.run(t, "tok", nil)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "rev.json")); err == nil {
		t.Fatal("a file was written for a no-result download")
	}
}

func TestActorRunDownload404WithoutHeaderFails(t *testing.T) {
	dir := t.TempDir()
	f := newFakeServer(t, dlBundle(map[string]any{"url": "/runs/r/rev", "path": filepath.Join(dir, "rev.json")}))
	code, _ := f.run(t, "tok", nil)
	if code != 70 {
		t.Fatalf("code = %d, want 70", code)
	}
	if step, c, _ := f.post(0); step != "bundle" || c != 70 {
		t.Fatalf("status = %s %d", step, c)
	}
}

func TestActorRunDownloadRetriesThenWrites(t *testing.T) {
	dir := t.TempDir()
	f := newFakeServer(t, dlBundle(map[string]any{"url": "/runs/r/rev", "path": filepath.Join(dir, "rev.json")}))
	n := 0
	f.dl = func(w http.ResponseWriter, r *http.Request) {
		n++
		if n < 3 {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, "result")
	}
	if code, stderr := f.run(t, "tok", nil); code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "rev.json"))
	if string(got) != "result" || n != 3 || len(f.sleeps) != 2 {
		t.Fatalf("got=%q tries=%d sleeps=%v", got, n, f.sleeps)
	}
}

func TestActorRunDownloadNotOptionalFailsAfterRetries(t *testing.T) {
	dir := t.TempDir()
	f := newFakeServer(t, dlBundle(map[string]any{"url": "/runs/r/rev", "path": filepath.Join(dir, "rev.json")}))
	n := 0
	f.dl = func(w http.ResponseWriter, r *http.Request) { n++; w.WriteHeader(500) }
	if code, _ := f.run(t, "tok", nil); code != 70 {
		t.Fatalf("code = %d, want 70", code)
	}
	if n != 3 {
		t.Fatalf("tries = %d, want 3", n)
	}
}

func TestActorRunOptionalDownloadFailureIsSkipped(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	cases := map[string]string{
		"server error": "/runs/r/graph",
		"refused url":  "https://other.example.com/runs/r/graph",
		"relative url": "no-slash",
	}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t, dlBundle(
				map[string]any{"url": u, "path": filepath.Join(dir, "graph.json"), "optional": true},
				map[string]any{"url": "/runs/r/good", "path": good},
			))
			f.dl = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/runs/r/good" {
					_, _ = io.WriteString(w, "ok")
					return
				}
				w.WriteHeader(500)
			}
			code, stderr := f.run(t, "secret-token", nil)
			if code != 0 {
				t.Fatalf("code = %d, stderr = %s", code, stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "graph.json")); err == nil {
				t.Fatal("a file was written")
			}
			if b, _ := os.ReadFile(good); string(b) != "ok" {
				t.Fatalf("the next download was not written: %q", b)
			}
			if !strings.Contains(stderr, "skipped") || strings.Contains(stderr, "secret-token") || strings.Contains(stderr, "other.example.com") || strings.Contains(stderr, f.srv.URL) {
				t.Fatalf("stderr = %s", stderr)
			}
		})
	}
}

func TestActorRunOptionalDownloadNeverSendsTokenToOtherHost(t *testing.T) {
	var hits int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer other.Close()
	dir := t.TempDir()
	f := newFakeServer(t, dlBundle(map[string]any{"url": other.URL + "/graph", "path": filepath.Join(dir, "g"), "optional": true}))
	if code, stderr := f.run(t, "tok", nil); code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	if hits != 0 {
		t.Fatal("the other host got a request")
	}
}

func TestActorRunEmptyDownload(t *testing.T) {
	for _, optional := range []bool{false, true} {
		dir := t.TempDir()
		f := newFakeServer(t, dlBundle(map[string]any{"url": "/runs/r/rev", "path": filepath.Join(dir, "rev.json"), "optional": optional}))
		f.dl = func(w http.ResponseWriter, r *http.Request) {}
		code, stderr := f.run(t, "tok", nil)
		want := 70
		if optional {
			want = 0
		}
		if code != want {
			t.Fatalf("optional=%v: code = %d, want %d; stderr = %s", optional, code, want, stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, "rev.json")); err == nil {
			t.Fatalf("optional=%v: a file was written", optional)
		}
	}
}

func TestActorRunOptionalDownloadTooBigIsSkipped(t *testing.T) {
	dir := t.TempDir()
	f := newFakeServer(t, dlBundle(map[string]any{"url": "/runs/r/graph", "path": filepath.Join(dir, "graph.json"), "optional": true}))
	chunk := make([]byte, 1<<20)
	f.dl = func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 65; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
	code, stderr := f.run(t, "tok", nil)
	if code != 0 || !strings.Contains(stderr, "skipped") || !strings.Contains(stderr, "64 MiB") {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "graph.json")); err == nil {
		t.Fatal("a file was written")
	}
}
