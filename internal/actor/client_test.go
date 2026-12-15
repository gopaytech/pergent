package actor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type recSleep struct{ calls []time.Duration }

func (r *recSleep) sleep(d time.Duration) { r.calls = append(r.calls, d) }

func (r *recSleep) total() time.Duration {
	var t time.Duration
	for _, d := range r.calls {
		t += d
	}
	return t
}

func newClient(url string, r *recSleep) *Client {
	return &Client{BaseURL: url, Name: "pergent-review-abc", Token: "tok", Sleep: r.sleep}
}

const bundleBody = `{"version":1,"args":["review","--x"],"env":{"A":"b"},"files":[{"path":"p/data","mode":420,"data":"aGk="}],"downloads":[{"url":"/runs/r1/graph","path":"g"}],"checkout":{"script":"git clone","env":{"K":"v"},"dir":"/w"}}`

func TestBundleOK(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = io.WriteString(w, bundleBody)
	}))
	defer srv.Close()
	b, err := newClient(srv.URL, &recSleep{}).Bundle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if path != "/actors/pergent-review-abc/bundle" || auth != "Bearer tok" {
		t.Fatalf("path=%q auth=%q", path, auth)
	}
	if b.Version != 1 || len(b.Args) != 2 || b.Env["A"] != "b" || len(b.Downloads) != 1 || b.Downloads[0].Path != "g" {
		t.Fatalf("bundle: %+v", b)
	}
	if len(b.Files) != 1 || b.Files[0].Mode != 420 || string(b.Files[0].Data) != "hi" {
		t.Fatalf("files: %+v", b.Files)
	}
	if b.Checkout == nil || b.Checkout.Dir != "/w" || b.Checkout.Env["K"] != "v" {
		t.Fatalf("checkout: %+v", b.Checkout)
	}
}

func TestBundleRetries409(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) <= 5 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = io.WriteString(w, bundleBody)
	}))
	defer srv.Close()
	rs := &recSleep{}
	if _, err := newClient(srv.URL, rs).Bundle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rs.calls) != 5 {
		t.Fatalf("sleep calls = %d", len(rs.calls))
	}
	for _, d := range rs.calls {
		if d != 2*time.Second {
			t.Fatalf("sleep %v", d)
		}
	}
}

func TestBundleGivesUpAfter60s(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()
	rs := &recSleep{}
	if _, err := newClient(srv.URL, rs).Bundle(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if rs.total() != 60*time.Second || len(rs.calls) != 30 {
		t.Fatalf("total=%v calls=%d", rs.total(), len(rs.calls))
	}
}

func TestBundleOtherStatusFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	rs := &recSleep{}
	_, err := newClient(srv.URL, rs).Bundle(context.Background())
	if err == nil {
		t.Fatal("want error")
	}
	if len(rs.calls) != 0 {
		t.Fatalf("slept %d times", len(rs.calls))
	}
	if strings.Contains(err.Error(), "tok") {
		t.Fatalf("token in error: %v", err)
	}
}

func TestBundleVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"version":2}`)
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &recSleep{}).Bundle(context.Background())
	if err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("err = %v", err)
	}
}

func TestBundleNoRedirect(t *testing.T) {
	var other int32
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&other, 1)
		_, _ = io.WriteString(w, bundleBody)
	}))
	defer o.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, o.URL+"/x", http.StatusFound)
	}))
	defer srv.Close()
	if _, err := newClient(srv.URL, &recSleep{}).Bundle(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if atomic.LoadInt32(&other) != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestDownload(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "graph")
	}))
	defer srv.Close()
	got, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/runs/r1/graph", Path: "g"})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "graph" || path != "/runs/r1/graph" || auth != "Bearer tok" {
		t.Fatalf("got=%q path=%q auth=%q", got, path, auth)
	}
}

func TestPostStatus(t *testing.T) {
	var path string
	var body Status
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, `{"wait_seconds":12}`)
	}))
	defer srv.Close()
	s := Status{Step: StepExit, ExitCode: 3, LogTail: "tail"}
	wait, err := newClient(srv.URL, &recSleep{}).PostStatus(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if wait != 12 || body != s || path != "/actors/pergent-review-abc/status" {
		t.Fatalf("wait=%d body=%+v path=%q", wait, body, path)
	}
}

func TestPostStatusRetries(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"wait_seconds":0}`)
	}))
	defer srv.Close()
	rs := &recSleep{}
	if _, err := newClient(srv.URL, rs).PostStatus(context.Background(), Status{Step: StepBundle}); err != nil {
		t.Fatal(err)
	}
	if len(rs.calls) != 2 || rs.calls[0] != 2*time.Second || rs.calls[1] != 4*time.Second {
		t.Fatalf("sleeps = %v", rs.calls)
	}
}

func TestPostStatusRetriesRunOut(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	rs := &recSleep{}
	if _, err := newClient(srv.URL, rs).PostStatus(context.Background(), Status{Step: StepBundle}); err == nil {
		t.Fatal("want an error")
	}
	if n != 4 {
		t.Fatalf("requests = %d", n)
	}
	if len(rs.calls) != 3 || rs.calls[0] != 2*time.Second || rs.calls[1] != 4*time.Second || rs.calls[2] != 8*time.Second {
		t.Fatalf("sleeps = %v", rs.calls)
	}
}

func TestPostStatus400NotRetried(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	rs := &recSleep{}
	if _, err := newClient(srv.URL, rs).PostStatus(context.Background(), Status{Step: StepBundle}); err == nil {
		t.Fatal("want an error")
	}
	if n != 1 || len(rs.calls) != 0 {
		t.Fatalf("requests = %d, sleeps = %v", n, rs.calls)
	}
}

func TestBodyOverLimit(t *testing.T) {
	old := maxBody
	maxBody = 10
	defer func() { maxBody = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "0123456789ABC")
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x", Path: "g"})
	if err == nil || !strings.Contains(err.Error(), "over 64 MiB") {
		t.Fatalf("err = %v", err)
	}
	// Exactly at the limit is fine.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer srv2.Close()
	if _, err := newClient(srv2.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x", Path: "g"}); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadAbsoluteSameOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "graph")
	}))
	defer srv.Close()
	got, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: srv.URL + "/runs/r1/graph"})
	if err != nil || string(got) != "graph" {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestDownloadRefusesOtherOrigin(t *testing.T) {
	var hits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()
	c := newClient(srv.URL, &recSleep{})
	for _, u := range []string{
		other.URL + "/x",
		"//" + strings.TrimPrefix(other.URL, "http://") + "/x",
		"https://" + strings.TrimPrefix(srv.URL, "http://") + "/x",
		strings.Replace(srv.URL, "http://", "http://u:p@", 1) + "/x",
		"ftp://example.com/x",
		"relative/x",
	} {
		if _, err := c.Download(context.Background(), Download{URL: u}); err == nil {
			t.Errorf("%q: want error", u)
		}
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatal("a request was sent")
	}
}

func TestDownloadRetriesOn5xxAnd429(t *testing.T) {
	for _, bad := range []int{500, 503, 429} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n++
			if n < 3 {
				w.WriteHeader(bad)
				return
			}
			_, _ = io.WriteString(w, "ok")
		}))
		rs := &recSleep{}
		got, err := newClient(srv.URL, rs).Download(context.Background(), Download{URL: "/x"})
		srv.Close()
		if err != nil || string(got) != "ok" || n != 3 || len(rs.calls) != 2 {
			t.Fatalf("code %d: got=%q err=%v tries=%d sleeps=%v", bad, got, err, n, rs.calls)
		}
	}
}

func TestDownloadGivesUpAfter3Tries(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n++; w.WriteHeader(502) }))
	defer srv.Close()
	_, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x"})
	if err == nil || n != 3 {
		t.Fatalf("err=%v tries=%d", err, n)
	}
}

func TestDownloadRetriesNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	rs := &recSleep{}
	c := newClient(url, rs)
	c.Token = "secret-tok"
	_, err := c.Download(context.Background(), Download{URL: "/x"})
	if err == nil || len(rs.calls) != 2 {
		t.Fatalf("err=%v sleeps=%v", err, rs.calls)
	}
	if strings.Contains(err.Error(), url) || strings.Contains(err.Error(), "secret-tok") {
		t.Fatalf("error leaks: %v", err)
	}
}

func TestDownloadNoRetryOn4xx(t *testing.T) {
	for _, tc := range []struct {
		code int
		hdr  string
	}{{404, ""}, {404, "other"}, {401, ""}, {403, ""}} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n++
			if tc.hdr != "" {
				w.Header().Set("Pergent-Result", tc.hdr)
			}
			w.WriteHeader(tc.code)
		}))
		_, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x"})
		srv.Close()
		if err == nil || errors.Is(err, ErrNoResult) || n != 1 {
			t.Fatalf("%+v: err=%v tries=%d", tc, err, n)
		}
	}
}

func TestDownloadNoResult(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Header().Set("Pergent-Result", "none")
		w.WriteHeader(404)
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x"})
	if !errors.Is(err, ErrNoResult) || n != 1 {
		t.Fatalf("err=%v tries=%d", err, n)
	}
}

func TestDownloadBodyOverLimitIsNotRetried(t *testing.T) {
	old := maxBody
	maxBody = 3
	defer func() { maxBody = old }()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n++; _, _ = io.WriteString(w, "toolong") }))
	defer srv.Close()
	_, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x"})
	if err == nil || n != 1 {
		t.Fatalf("err=%v tries=%d", err, n)
	}
}

func TestDownloadOptionalFieldDecodes(t *testing.T) {
	var d Download
	if err := json.Unmarshal([]byte(`{"url":"/a","path":"/b","optional":true}`), &d); err != nil || !d.Optional {
		t.Fatalf("d=%+v err=%v", d, err)
	}
}

func TestDownloadEmpty200IsAnError(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n++ }))
	defer srv.Close()
	_, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x"})
	if err == nil || !strings.Contains(err.Error(), "empty file") || n != 1 {
		t.Fatalf("err=%v tries=%d", err, n)
	}
}

func TestDownloadRedirectNeverSendsTokenElsewhere(t *testing.T) {
	var gotAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "stolen")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	defer srv.Close()
	got, err := newClient(srv.URL, &recSleep{}).Download(context.Background(), Download{URL: "/x"})
	if err == nil || got != nil || gotAuth != "" {
		t.Fatalf("got=%q err=%v other saw auth %q", got, err, gotAuth)
	}
}

// bundleServer answers the bundle GET with the given codes in order. A 200
// sends bundleBody.
func bundleServer(t *testing.T, codes ...int) (*httptest.Server, *int) {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := codes[min(n, len(codes)-1)]
		n++
		w.WriteHeader(code)
		if code == 200 {
			_, _ = io.WriteString(w, bundleBody)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestBundleRetriesTransientErrors(t *testing.T) {
	for _, bad := range []int{503, 500, 429} {
		srv, n := bundleServer(t, bad, 200)
		rs := &recSleep{}
		if _, err := newClient(srv.URL, rs).Bundle(context.Background()); err != nil || *n != 2 || len(rs.calls) != 1 {
			t.Fatalf("code %d: err=%v tries=%d sleeps=%v", bad, err, *n, rs.calls)
		}
	}
}

func TestBundleGivesUpAfter3Tries(t *testing.T) {
	srv, n := bundleServer(t, 503)
	rs := &recSleep{}
	_, err := newClient(srv.URL, rs).Bundle(context.Background())
	if err == nil || *n != 3 || len(rs.calls) != 2 {
		t.Fatalf("err=%v tries=%d sleeps=%v", err, *n, rs.calls)
	}
}

func TestBundleRetriesNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	rs := &recSleep{}
	if _, err := newClient(url, rs).Bundle(context.Background()); err == nil || len(rs.calls) != 2 {
		t.Fatalf("err=%v sleeps=%v", err, rs.calls)
	}
}

func TestBundleConflictAndErrorCountedApart(t *testing.T) {
	srv, n := bundleServer(t, 409, 503, 409, 200)
	rs := &recSleep{}
	if _, err := newClient(srv.URL, rs).Bundle(context.Background()); err != nil || *n != 4 || len(rs.calls) != 3 {
		t.Fatalf("err=%v tries=%d sleeps=%v", err, *n, rs.calls)
	}
}

func TestBundleOtherCodesEndAtOnce(t *testing.T) {
	for _, bad := range []int{401, 404, 410} {
		srv, n := bundleServer(t, bad, 200)
		rs := &recSleep{}
		if _, err := newClient(srv.URL, rs).Bundle(context.Background()); err == nil || *n != 1 || len(rs.calls) != 0 {
			t.Fatalf("code %d: err=%v tries=%d sleeps=%v", bad, err, *n, rs.calls)
		}
	}
}
