package actor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckPathsRefuses(t *testing.T) {
	for _, p := range []string{"in/x", "/in/../x", "/in//x", ""} {
		if err := CheckPaths(Bundle{Files: []File{{Path: p}}}); err == nil {
			t.Errorf("Files %q: want error", p)
		} else if !strings.Contains(err.Error(), p) {
			t.Errorf("Files %q: error %q does not name the path", p, err)
		}
		if err := CheckPaths(Bundle{Downloads: []Download{{Path: p}}}); err == nil {
			t.Errorf("Downloads %q: want error", p)
		} else if !strings.Contains(err.Error(), p) {
			t.Errorf("Downloads %q: error %q does not name the path", p, err)
		}
	}
}

func TestCheckPathsAccepts(t *testing.T) {
	b := Bundle{
		Files:     []File{{Path: "/in/instructions.md"}},
		Downloads: []Download{{Path: "/workspace/.pergent/graph.json"}},
	}
	if err := CheckPaths(b); err != nil {
		t.Fatalf("CheckPaths = %v", err)
	}
}

func TestWriteFiles(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "deep", "er", "a.txt")
	b := filepath.Join(root, "b.txt")
	err := WriteFiles([]File{
		{Path: a, Mode: 0o600, Data: []byte("A")},
		{Path: b, Mode: 0, Data: []byte("B")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{a: 0o600, b: 0o644} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
	if d, _ := os.ReadFile(a); string(d) != "A" {
		t.Errorf("a content = %q", d)
	}
}

func TestMergeEnvKeepsBase(t *testing.T) {
	base := []string{"PERGENT_RESULT_TOKEN=PLACEHOLDER", "OPENCODE_API_KEY=PLACEHOLDER", "GIT_TOKEN=PLACEHOLDER"}
	add := map[string]string{
		"PERGENT_RESULT_TOKEN": "real",
		"OPENCODE_API_KEY":     "real",
		"GIT_TOKEN":            "real",
		"OPENCODE_MODEL":       "m",
	}
	got := MergeEnv(base, add)
	want := append(append([]string{}, base...), "OPENCODE_MODEL=m")
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("MergeEnv = %v, want %v", got, want)
	}
}

func TestMergeEnvSortedAdditions(t *testing.T) {
	got := MergeEnv(nil, map[string]string{"B": "2", "A": "1", "C": "3"})
	if strings.Join(got, ",") != "A=1,B=2,C=3" {
		t.Fatalf("MergeEnv = %v", got)
	}
}

func TestRunCheckout(t *testing.T) {
	var out bytes.Buffer
	code, err := RunCheckout(context.Background(),
		Checkout{Script: "echo out; echo err >&2; exit 3", Dir: t.TempDir()}, os.Environ(), &out)
	if err != nil || code != 3 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "out") || !strings.Contains(out.String(), "err") {
		t.Fatalf("out = %q", out.String())
	}
}

func TestRunCheckoutSetsDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "made")
	var out bytes.Buffer
	code, err := RunCheckout(context.Background(),
		Checkout{Script: "pwd; echo $FOO", Dir: dir, Env: map[string]string{"FOO": "bar"}}, os.Environ(), &out)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v out=%q", code, err, out.String())
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 || lines[0] != real || lines[1] != "bar" {
		t.Fatalf("out = %q, want dir %q and FOO=bar", out.String(), real)
	}
}

func TestRunInnerExitCode(t *testing.T) {
	code, err := RunInner(context.Background(), "/bin/sh", []string{"-c", "exit 7"}, os.Environ(), &bytes.Buffer{})
	if err != nil || code != 7 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestRunInnerNoBinary(t *testing.T) {
	if _, err := RunInner(context.Background(), "/nope", nil, os.Environ(), &bytes.Buffer{}); err == nil {
		t.Fatal("want error")
	}
}

func TestRunCheckoutBaseEnvWins(t *testing.T) {
	var out bytes.Buffer
	_, err := RunCheckout(context.Background(),
		Checkout{Script: "echo $FOO", Dir: t.TempDir(), Env: map[string]string{"FOO": "b"}}, []string{"FOO=a"}, &out)
	if err != nil || strings.TrimSpace(out.String()) != "a" {
		t.Fatalf("err=%v out=%q", err, out.String())
	}
}

func TestRunCheckoutHeldPipeDoesNotBlock(t *testing.T) {
	old := waitDelay
	waitDelay = 200 * time.Millisecond
	defer func() { waitDelay = old }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	// The background sleep holds stdout open after sh is killed.
	RunCheckout(ctx, Checkout{Script: "sleep 30 & sleep 30", Dir: t.TempDir()}, os.Environ(), &bytes.Buffer{})
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("RunCheckout blocked for %s", d)
	}
}
