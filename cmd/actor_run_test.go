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
}

func newFakeServer(t *testing.T, bundle map[string]any) *fakeServer {
	t.Helper()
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
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	f.nameFilePath = filepath.Join(t.TempDir(), "name")
	if err := os.WriteFile(f.nameFilePath, []byte("actor-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeServer) run(t *testing.T, token string, environ []string, args ...string) (int, string) {
	t.Helper()
	var stderr bytes.Buffer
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
		Environ:    func() []string { return environ },
		Stderr:     &stderr,
		Executable: func() (string, error) { return "/bin/sh", nil },
		HTTP:       f.srv.Client(),
		Sleep:      func(d time.Duration) { f.sleeps = append(f.sleeps, d) },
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
	for _, args := range [][]string{
		{"--name-file", f.nameFilePath},
		{"--base-url=ftp://x", "--name-file", f.nameFilePath},
		{"--base-url=https://u:p@x", "--name-file", f.nameFilePath},
		{"--base-url", f.srv.URL},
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
