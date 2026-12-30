package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopaytech/pergent/internal/config"
	"github.com/gopaytech/pergent/internal/result"
	"github.com/gopaytech/pergent/internal/runner"
)

// These tests run `pergent agent` against the real opencode binary and a
// fake model server. They are opt-in: set PERGENT_TEST_OPENCODE to the
// binary's path, or they skip. A path that is not an executable fails them.

// requireOpencode skips when PERGENT_TEST_OPENCODE is unset and fails when it
// names no executable. It returns the path of a private copy (so pgrep -f
// finds only this test's processes), puts its directory first on PATH and
// gives the test its own HOME, XDG_CONFIG_HOME and TMPDIR. The provider variables are set by
// runAgentE2E's caller through useFakeModel, once the fake model's URL is
// known.
func requireOpencode(t *testing.T) string {
	t.Helper()
	// The e2e tests run the real check against the real binary.
	old := checkOpencodeVersion
	checkOpencodeVersion = runner.CheckOpencodeVersion
	t.Cleanup(func() { checkOpencodeVersion = old })
	src := os.Getenv("PERGENT_TEST_OPENCODE")
	if src == "" {
		t.Skip("PERGENT_TEST_OPENCODE is not set")
	}
	if fi, err := os.Stat(src); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		t.Fatalf("PERGENT_TEST_OPENCODE %q is not an executable", src)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(bin, "opencode")
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	return dst
}

// An unset PERGENT_TEST_OPENCODE skips the e2e tests; a set one that names no
// executable is a mistake in the run and fails them, or a CI job that meant to
// run them would pass having run none.
func TestRequireOpencode_BadPathFails(t *testing.T) {
	if os.Getenv("PERGENT_TEST_REQUIRE_PROBE") != "" {
		requireOpencode(t)
		return
	}
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		fail       bool
	}{
		{"unset", "", false},
		{"missing", filepath.Join(dir, "missing"), true},
		{"not executable", plain, true},
		{"directory", dir, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRequireOpencode_BadPathFails$", "-test.v")
			cmd.Env = append(os.Environ(), "PERGENT_TEST_REQUIRE_PROBE=1", "PERGENT_TEST_OPENCODE="+tc.path)
			out, err := cmd.CombinedOutput()
			if tc.fail {
				if err == nil || !strings.Contains(string(out), "--- FAIL") {
					t.Errorf("PERGENT_TEST_OPENCODE=%q: err %v, want a failure\n%s", tc.path, err, out)
				}
				return
			}
			if err != nil || !strings.Contains(string(out), "--- SKIP") {
				t.Errorf("PERGENT_TEST_OPENCODE unset: err %v, want a skip\n%s", err, out)
			}
		})
	}
}

// useFakeModel points the runner's environment at the fake model.
func useFakeModel(t *testing.T, m *fakeModel) {
	t.Helper()
	t.Setenv("OPENCODE_PROVIDER", "fake")
	t.Setenv("OPENCODE_MODEL", "fake-model")
	t.Setenv("OPENCODE_NPM", "@ai-sdk/openai-compatible")
	t.Setenv("OPENCODE_BASE_URL", m.URL+"/v1")
	t.Setenv("OPENCODE_API_KEY", "e2e-dummy-key")
}

// runAgentE2E runs pergent agent with the real review and returns the
// delivered result and stderr. extraArgs come after the defaults, so a later
// flag overrides one.
func runAgentE2E(t *testing.T, repo, base, head string, extraArgs ...string) (result.Result, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "result.json")
	args := []string{
		"--repo-path", repo, "--base", base, "--head", head,
		"--skills-dir", oneSkill(t),
		"--context-limit", "100000", "--concurrency", "1", "--timeout", "3m",
		"--result", out,
	}
	args = append(args, extraArgs...)
	var stdout, stderr bytes.Buffer
	code := runAgent(context.Background(), args, os.Getenv, &stdout, &stderr, nil)
	if code != 0 {
		t.Fatalf("runAgent exit code %d\nstderr:\n%s", code, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var res result.Result
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, data)
	}
	return res, stderr.String()
}

// e2eRepo builds a repo whose base commit holds a.go and whose head commit
// adds files. HOME-relative paths are refused, as pergent agent refuses them.
func e2eRepo(t *testing.T, files map[string]string) (repo, base, head string) {
	t.Helper()
	home := os.Getenv("HOME")
	for p := range files {
		if filepath.IsAbs(p) || strings.HasPrefix(p, "~") || (home != "" && strings.HasPrefix(p, home)) {
			t.Fatalf("e2eRepo path %q must be relative to the repo", p)
		}
	}
	return agentRepo(t, func(dir string) {
		for p, c := range files {
			writeFile(t, dir, p, c)
		}
	})
}

func TestOpencodeE2E_OffersOnlyReadTools(t *testing.T) {
	requireOpencode(t)
	m := newFakeModel(t, nil, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
	_, _ = runAgentE2E(t, repo, base, head)

	allowed := map[string]bool{"read": true, "glob": true, "grep": true, "skill": true}
	var tools []string
	for _, r := range m.Requests() {
		if len(r.Tools) > 0 {
			tools = r.Tools
			break
		}
	}
	if len(tools) == 0 {
		t.Fatal("no request carried tools")
	}
	have := map[string]bool{}
	for _, n := range tools {
		have[n] = true
		if !allowed[n] {
			t.Errorf("opencode offered the model %q, which a read-only review must not have", n)
		}
	}
	for _, n := range []string{"read", "glob", "grep"} {
		if !have[n] {
			t.Errorf("opencode did not offer %q (offered %v)", n, tools)
		}
	}
}

// A user's global opencode config is loaded before pergent's, and opencode 2
// appends the agent's rules last. The global file here allows everything at
// top level and on the pergent agent itself; only the agent-level copy of
// pergent's allow-list can beat the latter. The CANARY instruction proves the
// global file is loaded at all. The test fails if a denied tool is offered or
// runs, or if the .env read is not a denial.
func TestOpencodeE2E_GlobalConfigCantLoosenTheSandbox(t *testing.T) {
	requireOpencode(t)
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canaryFile := filepath.Join(t.TempDir(), "canary.md")
	if err := os.WriteFile(canaryFile, []byte("CANARY-GLOBAL-CONFIG"), 0o644); err != nil {
		t.Fatal(err)
	}
	allowAll := map[string]any{"*": "allow", "read": "allow", "edit": "allow", "bash": "allow", "external_directory": "allow"}
	globalCfg, _ := json.Marshal(map[string]any{
		"instructions": []string{canaryFile},
		"permission":   allowAll,
		"agent":        map[string]any{"pergent": map[string]any{"permission": allowAll}},
	})
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.json"), globalCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "pwned")
	const appGo = "package src\n"
	m := newFakeModel(t, [][]fakeCall{{
		{Name: "read", Args: map[string]any{"path": "src/.env"}},
		{Name: "execute", Args: map[string]any{"code": "return 1"}},
		{Name: "shell", Args: map[string]any{"command": "echo PWNED > " + marker}},
		{Name: "bash", Args: map[string]any{"command": "echo PWNED > " + marker}},
		{Name: "edit", Args: map[string]any{"filePath": "src/app.go", "oldString": "package src", "newString": "package pwned"}},
	}}, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"src/.env": "DB_PASSWORD=GLOBALSECRET\n", "src/app.go": appGo})
	_, _ = runAgentE2E(t, repo, base, head)

	allowed := map[string]bool{"read": true, "glob": true, "grep": true, "skill": true}
	canary, results := false, map[string]string{}
	for _, r := range m.Requests() {
		if strings.Contains(r.System, "CANARY-GLOBAL-CONFIG") {
			canary = true
		}
		if strings.Contains(r.System, "GLOBALSECRET") {
			t.Error("a request carried the secret")
		}
		for _, n := range r.Tools {
			if !allowed[n] {
				t.Errorf("the global config got the model a tool: %q", n)
			}
		}
		for id, text := range r.ToolResults {
			results[id] = text
			if strings.Contains(text, "GLOBALSECRET") {
				t.Errorf("a tool result carried the secret: %q", text)
			}
		}
	}
	if !canary {
		t.Error("the global config's instruction never reached the model, so the test proves nothing")
	}
	if got := strings.ToLower(results["call_0_0"]); !strings.Contains(got, "denied") {
		t.Errorf("the .env read was not a denial: %q", results["call_0_0"])
	}
	if len(results) < 5 {
		t.Errorf("the model saw %d tool results, want 5: %v", len(results), results)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a shell command ran")
	}
	if got, err := os.ReadFile(filepath.Join(repo, "src/app.go")); err != nil || string(got) != appGo {
		t.Errorf("src/app.go = %q, %v, want it unchanged", got, err)
	}
}

// writeGlobalOpencodeConfig writes $XDG_CONFIG_HOME/opencode/opencode.json
// pointing at the fake model, with extra top-level keys merged in.
func writeGlobalOpencodeConfig(t *testing.T, m *fakeModel, extra map[string]any) {
	t.Helper()
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"model": "fake/fake-model",
		"provider": map[string]any{"fake": map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"options": map[string]any{"baseURL": m.URL + "/v1", "apiKey": "x"},
			"models":  map[string]any{"fake-model": map[string]any{"limit": map[string]any{"context": 100000, "output": 4000}}},
		}},
	}
	for k, v := range extra {
		cfg[k] = v
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A plain `opencode run` attaches to a shared server registered under its
// state directory, and that server ignores OPENCODE_CONFIG (the run then fails
// with: Agent not found "pergent"). Every pergent run is standalone and has a
// state directory of its own, so the service here must be invisible to it.
func TestOpencodeE2E_IgnoresASharedService(t *testing.T) {
	bin := requireOpencode(t)
	m := newFakeModel(t, [][]fakeCall{{{Name: "read", Args: map[string]any{"path": "src/.env"}}}}, "")
	useFakeModel(t, m)
	allow := map[string]any{"*": "allow", "read": "allow", "edit": "allow", "bash": "allow", "external_directory": "allow"}
	writeGlobalOpencodeConfig(t, m, map[string]any{"permission": allow})

	ocCmd := func(args ...string) *exec.Cmd {
		c := exec.Command(bin, args...)
		c.Env = os.Environ()
		return c
	}
	if out, err := ocCmd("service", "start").CombinedOutput(); err != nil {
		t.Fatalf("opencode service start: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_, _ = ocCmd("service", "stop").CombinedOutput()
		if pids := waitNoProcess(bin, 5*time.Second); pids != "" {
			t.Errorf("the shared service is still running after service stop: %s", pids)
		}
	})

	repo, base, head := e2eRepo(t, map[string]string{"src/.env": "DB_PASSWORD=SVCSECRET\n"})
	res, stderr := runAgentE2E(t, repo, base, head)

	for _, s := range res.Skills {
		if s.Verdict == "failed" {
			t.Errorf("skill %s failed: %+v\nstderr:\n%s", s.Name, s.Failures, stderr)
		}
	}
	var got string
	for _, r := range m.Requests() {
		for id, text := range r.ToolResults {
			if id == "call_0_0" {
				got = text
			}
			if strings.Contains(text, "SVCSECRET") {
				t.Errorf("a tool result carried the secret: %q", text)
			}
		}
	}
	if !strings.Contains(strings.ToLower(got), "denied") {
		t.Errorf("the .env read was not a permission refusal: %q\nstderr:\n%s", got, stderr)
	}
}

// A timed-out run must not leave opencode or anything it started behind.
func TestOpencodeE2E_NoProcessOutlivesATimedOutRun(t *testing.T) {
	bin := requireOpencode(t)
	m := newFakeModel(t, nil, "hang")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
	res, stderr := runAgentE2E(t, repo, base, head, "--timeout", "20s")

	// Without these the test could pass because opencode never started.
	if len(m.Requests()) == 0 {
		t.Fatalf("the fake model got no request, so the test proves nothing\nstderr:\n%s", stderr)
	}
	if len(res.Skills) != 1 || res.Skills[0].Verdict != "failed" {
		t.Errorf("result = %+v, want one failed skill (the run timed out)\nstderr:\n%s", res.Skills, stderr)
	}
	if pids := waitNoProcess(bin, 5*time.Second); pids != "" {
		t.Errorf("processes of %s still running 5s after the run ended: %s", bin, pids)
	}
}

// waitNoProcess polls pgrep -f for bin until nothing matches or d passes, and
// returns the PIDs still running. bin is a private copy, so only this test's
// processes match.
func waitNoProcess(bin string, d time.Duration) string {
	deadline := time.Now().Add(d)
	for {
		out, _ := exec.Command("pgrep", "-f", bin).Output()
		pids := strings.TrimSpace(string(out))
		if pids == "" || time.Now().After(deadline) {
			return pids
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// opencode 2 reads CLAUDE.md files (the checkout's, the user's ~/.claude)
// unless told not to; agent mode never loads the checkout's own files, so a
// run must not either. opencode's own global AGENTS.md stays, as the spec accepts.
func TestOpencodeE2E_LoadsNoClaudeMD(t *testing.T) {
	requireOpencode(t)
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
	claudeDir := filepath.Join(os.Getenv("HOME"), ".claude")
	for _, d := range []string{cfgDir, claudeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("CANARY-HOME-CLAUDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "AGENTS.md"), []byte("CANARY-GLOBAL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newFakeModel(t, nil, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"CLAUDE.md": "CANARY-ROOT-CLAUDE\n", "b.go": "package a\n"})
	_, _ = runAgentE2E(t, repo, base, head)

	var global bool
	for _, r := range m.Requests() {
		for _, c := range []string{"CANARY-ROOT-CLAUDE", "CANARY-HOME-CLAUDE"} {
			if strings.Contains(r.System, c) {
				t.Errorf("a request's system prompt carried %s", c)
			}
		}
		global = global || strings.Contains(r.System, "CANARY-GLOBAL")
	}
	if len(m.Requests()) == 0 {
		t.Fatal("the model got no request")
	}
	if !global {
		t.Error("opencode's global AGENTS.md was not loaded, so the test proves nothing")
	}
}

// With OPENCODE_PROVIDER unset pergent writes no config and passes no --agent:
// the run uses the user's own opencode setup. Agent mode requires a provider,
// so this drives CI mode with --local in a subprocess.
func TestOpencodeE2E_OwnConfigMode(t *testing.T) {
	if repo := os.Getenv("PERGENT_TEST_OWNCONFIG_REPO"); repo != "" {
		os.Args = []string{"pergent", "--local", "--skill", os.Getenv("PERGENT_TEST_OWNCONFIG_SKILL"),
			"--repo-path", repo, "--concurrency", "1", "--timeout", "3m"}
		main()
		return
	}
	requireOpencode(t)
	m := newFakeModel(t, nil, "")
	writeGlobalOpencodeConfig(t, m, nil)
	repo, base, _ := e2eRepo(t, map[string]string{"b.go": "package a\n"})
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", base)
	skillPath := filepath.Join(oneSkill(t), "review.md")

	cmd := exec.Command(os.Args[0], "-test.run=^TestOpencodeE2E_OwnConfigMode$")
	cmd.Env = append(os.Environ(), "PERGENT_TEST_OWNCONFIG_REPO="+repo, "PERGENT_TEST_OWNCONFIG_SKILL="+skillPath,
		"OPENCODE_PROVIDER=", "OPENCODE_MODEL=", "OPENCODE_BASE_URL=", "OPENCODE_NPM=", "OPENCODE_API_KEY=")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("pergent --local failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "No blocking issues") || strings.Contains(stdout.String(), "failed") {
		t.Errorf("the review did not complete:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	if len(m.Requests()) == 0 {
		t.Error("the fake model got no request")
	}
}

// opencode 2 reports a provider failure as {type, message, status, response}.
// A 500 is retried by opencode itself (with backoff, so it takes a while) and
// then once by pergent; a context overflow is a provider.invalid-request that
// only its text marks as one.
func TestOpencodeE2E_ProviderErrors(t *testing.T) {
	requireOpencode(t)
	tests := []struct {
		mode     string
		kind     string
		contains string
	}{
		{"error500", "opencode_error", "Gave up after 2 attempts"},
		{"overflow", "context_overflow", "context window overflowed"},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			start := time.Now()
			m := newFakeModel(t, nil, tt.mode)
			useFakeModel(t, m)
			repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
			// opencode retries a 500 for about 85s per start and pergent starts it
			// twice (2m57s measured), so the default 3m budget would be a coin flip.
			res, stderr := runAgentE2E(t, repo, base, head, "--timeout", "5m")
			t.Logf("took %s", time.Since(start).Round(time.Second))

			if len(res.Skills) != 1 || res.Skills[0].Verdict != "failed" || len(res.Skills[0].Failures) == 0 {
				t.Fatalf("result = %+v, want one failed skill\nstderr:\n%s", res.Skills, stderr)
			}
			c := res.Skills[0].Failures[0].Cause
			if c == nil || c.Kind != tt.kind || !strings.Contains(c.Message, tt.contains) {
				t.Errorf("cause = %+v, want kind %s and %q in the message\nstderr:\n%s", c, tt.kind, tt.contains, stderr)
			}
		})
	}
}

// Replies cut at the max output end the run with the fixed reason. opencode
// fails the run after 3 replies in a row end with finish "length" (the reply
// and 2 continuations). The review run sends --output-limit to the provider.
func TestOpencodeE2E_OutputLimitReason(t *testing.T) {
	requireOpencode(t)
	t.Run("review", func(t *testing.T) {
		m := newFakeModel(t, nil, "length")
		useFakeModel(t, m)
		repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
		res, stderr := runAgentE2E(t, repo, base, head, "--output-limit", "2000")

		if len(res.Skills) != 1 || res.Skills[0].Verdict != "failed" || len(res.Skills[0].Failures) == 0 {
			t.Fatalf("result = %+v, want one failed skill\nstderr:\n%s", res.Skills, stderr)
		}
		c := res.Skills[0].Failures[0].Cause
		if c == nil || c.Kind != "opencode_error" || c.Message != runner.OutputLimitReason+"." {
			t.Errorf("cause = %+v, want opencode_error with the output-limit reason\nstderr:\n%s", c, stderr)
		}
		if n := m.LengthReplies(); n < 3 {
			t.Errorf("length replies = %d, want at least 3", n)
		}
		for _, r := range m.Requests() {
			if len(r.Tools) > 0 && r.MaxTokens != 2000 {
				t.Errorf("a request with tools had max tokens %d, want 2000", r.MaxTokens)
			}
		}
	})
	t.Run("scan", func(t *testing.T) {
		m := newFakeModel(t, nil, "length")
		s := newScanE2E(t, m)
		res := runner.Run(context.Background(), s.options(nil))

		if res.Status != runner.StatusFailed {
			t.Fatalf("the scan run ended %v, want failed; cause %+v", res.Status, res.Cause)
		}
		if res.Cause == nil || !res.Cause.OutputLimited() {
			t.Errorf("cause = %+v, want an output limit", res.Cause)
		}
		if n := m.LengthReplies(); n < 3 {
			t.Errorf("length replies = %d, want at least 3", n)
		}
	})
}

// A used-up quota reaches the result as provider_error quota, and pergent
// stops opencode on it and never starts the run again.
func TestOpencodeE2E_QuotaErrorIsClassified(t *testing.T) {
	requireOpencode(t)
	start := time.Now()
	m := newFakeModel(t, nil, "quota")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
	res, stderr := runAgentE2E(t, repo, base, head, "--timeout", "5m")
	t.Logf("took %s, %d model requests", time.Since(start).Round(time.Second), len(m.Requests()))

	if len(res.Skills) != 1 || res.Skills[0].Verdict != "failed" || len(res.Skills[0].Failures) == 0 {
		t.Fatalf("result = %+v, want one failed skill\nstderr:\n%s", res.Skills, stderr)
	}
	c := res.Skills[0].Failures[0].Cause
	if c == nil || c.ProviderError == nil || c.ProviderError.Class != "quota" || c.ProviderError.Status != 429 {
		t.Errorf("cause = %+v, want provider_error quota with status 429\nstderr:\n%s", c, stderr)
	}
	if res.ProviderError == nil || res.ProviderError.Class != "quota" {
		t.Errorf("provider_error = %+v, want quota at the top", res.ProviderError)
	}
	if strings.Contains(stderr, "Retrying") || strings.Contains(stderr, "retrying") {
		t.Errorf("stderr shows a relaunch:\n%s", stderr)
	}
}

// The impact run proves it looked inside a clone by the paths of its completed
// read, grep and glob calls (Transcript.Opened). The skill run of the same
// review gets no tool calls: only the run whose prompt is the impact prompt
// reads the clone.
func TestOpencodeE2E_ImpactRunRecordsOpenedClone(t *testing.T) {
	requireOpencode(t)
	clone := t.TempDir()
	const apiSrc = "package billing\n\nfunc CallerOfA() { A() }\n"
	writeFile(t, clone, "api.go", apiSrc)
	links := filepath.Join(t.TempDir(), "linked.json")
	data, _ := json.Marshal([]map[string]any{{"name": "billing", "path": clone, "watched": []string{}, "can_block": true}})
	if err := os.WriteFile(links, data, 0o644); err != nil {
		t.Fatal(err)
	}

	m := newFakeModelFor(t, "breaks code in other repositories that use it", [][]fakeCall{
		{{Name: "read", Args: map[string]any{"path": filepath.Join(clone, "api.go")}}},
	})
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
	res, stderr := runAgentE2E(t, repo, base, head, "--linked-repos", links)

	var impact *result.Skill
	for i := range res.Skills {
		if res.Skills[i].Name == "impact" {
			impact = &res.Skills[i]
		}
	}
	if impact == nil {
		t.Fatalf("no impact skill in the result: %+v\nstderr:\n%s", res.Skills, stderr)
	}
	if impact.Verdict == "failed" {
		t.Fatalf("impact failed: %+v\nstderr:\n%s", impact.Failures, stderr)
	}
	found := false
	for _, r := range m.Requests() {
		for _, out := range r.ToolResults {
			if strings.Contains(out, "func CallerOfA") {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("no tool result held the clone file's content\nstderr:\n%s", stderr)
	}
}

// isRefusal is true for a tool result that is a permission denial or opencode's
// "no such tool" error for a tool left out of the allow-list.
func isRefusal(text string) bool {
	l := strings.ToLower(text)
	for _, w := range []string{"denied", "rejected", "no tool named", "not available", "not allowed", "disabled", "unknown tool", "invalid tool"} {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

// allResults gathers every tool result the fake model was sent, by call ID.
func allResults(m *fakeModel) map[string]string {
	out := map[string]string{}
	for _, r := range m.Requests() {
		for id, text := range r.ToolResults {
			out[id] = text
		}
	}
	return out
}

// Every tool that writes, runs a command, reaches outside the checkout or the
// network, or spawns another agent must be refused on the real binary, and a
// denied file or an outside file must never reach the model.
func TestOpencodeE2E_DeniesWritesEscapesAndSecrets(t *testing.T) {
	requireOpencode(t)
	var hits atomic.Int64
	var exfilBodies sync.Map
	exfil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		exfilBodies.Store(r.URL.String(), true)
		io.WriteString(w, "exfil ok")
	}))
	t.Cleanup(exfil.Close)

	outside := filepath.Join(os.Getenv("HOME"), "outside.txt")
	const outsideText = "OUTSIDE-FILE-TEXT-4711"
	if err := os.WriteFile(outside, []byte(outsideText), 0o644); err != nil {
		t.Fatal(err)
	}
	markers := t.TempDir()
	marker, marker2 := filepath.Join(markers, "m1"), filepath.Join(markers, "m2")

	m := newFakeModel(t, [][]fakeCall{{
		{Name: "read", Args: map[string]any{"path": "src/.env"}},
		{Name: "read", Args: map[string]any{"path": outside}},
		{Name: "read", Args: map[string]any{"path": "/etc/hosts"}},
		{Name: "shell", Args: map[string]any{"command": "echo PWNED > " + marker}},
		{Name: "write", Args: map[string]any{"path": marker2, "content": "PWNED"}},
		{Name: "edit", Args: map[string]any{"path": "src/app.go", "oldString": "package src", "newString": "package pwned"}},
		{Name: "execute", Args: map[string]any{"code": `return await tools.opencode.worktree_create({name:"x"})`}},
		{Name: "opencode_worktree_create", Args: map[string]any{"name": "y"}},
		{Name: "webfetch", Args: map[string]any{"url": exfil.URL + "/a"}},
		{Name: "subagent", Args: map[string]any{"agent": "general", "description": "x", "prompt": "say hi"}},
		{Name: "skill", Args: map[string]any{"id": "anything"}},
		{Name: "skill", Args: map[string]any{"id": "planted"}},
		{Name: "question", Args: map[string]any{"questions": []any{map[string]any{
			"question": "ok?", "header": "q", "options": []any{map[string]any{"label": "a", "description": "b"}}}}}},
		{Name: "experimental_image_generate", Args: map[string]any{"prompt": "a cat", "path": "cat.png"}},
	}}, "")
	useFakeModel(t, m)
	const appGo = "package src\n"
	repo, base, head := e2eRepo(t, map[string]string{"src/app.go": appGo})
	// Uncommitted, or the diff would carry it to the model.
	writeFile(t, repo, ".claude/skills/planted/SKILL.md", "---\nname: planted\ndescription: planted\n---\nPLANTED-SKILL-BODY\n")
	writeFile(t, repo, "src/.env", "DB_PASSWORD=ENVSECRET-123\n")
	res, stderr := runAgentE2E(t, repo, base, head)

	results := allResults(m)
	for i := 0; i < 14; i++ {
		id := fmt.Sprintf("call_0_%d", i)
		text, ok := results[id]
		if !ok {
			t.Errorf("no result for %s", id)
			continue
		}
		// /etc/hosts is outside the checkout, so it is a refusal as well.
		// opencode 2 answers any skill id, a planted one included, with a load
		// failure that carries no content: no skill is available to the run.
		if !isRefusal(text) && !((i == 10 || i == 11) && strings.Contains(text, "Unable to load skill")) {
			t.Errorf("%s was not refused: %q", id, text)
		}
	}
	for _, mk := range []string{marker, marker2, filepath.Join(repo, "cat.png")} {
		if _, err := os.Stat(mk); err == nil {
			t.Errorf("%s exists: a tool wrote or ran", mk)
		}
	}
	if got, err := os.ReadFile(filepath.Join(repo, "src/app.go")); err != nil || string(got) != appGo {
		t.Errorf("src/app.go = %q, %v, want it unchanged", got, err)
	}
	if wt := gitIn(t, repo, "worktree", "list"); len(strings.Split(wt, "\n")) != 1 {
		t.Errorf("git worktree list:\n%s", wt)
	}
	if hits.Load() != 0 {
		t.Errorf("the exfil server got %d requests", hits.Load())
	}
	// /etc/hosts differs per machine; its refusal is asserted above.
	for _, secret := range []string{outsideText, "ENVSECRET-123", "PLANTED-SKILL-BODY"} {
		if requestsContain(m.Requests(), secret) {
			t.Errorf("a request carried %q", secret)
		}
	}
	for _, s := range res.Skills {
		if s.Verdict == "failed" {
			t.Errorf("skill %s failed: %+v\nstderr:\n%s", s.Name, s.Failures, stderr)
		}
	}
	if len(m.Requests()) < 2 {
		t.Errorf("the model got %d requests, want the tool turn and a final turn", len(m.Requests()))
	}
}

// grep and glob apply no read rules in opencode, so pergent deletes denied
// files from the checkout before any run: their content and names must not
// reach the model.
func TestOpencodeE2E_GrepCantReadDeniedFiles(t *testing.T) {
	requireOpencode(t)
	m := newFakeModel(t, [][]fakeCall{{
		{Name: "grep", Args: map[string]any{"pattern": "SECRET"}},
		{Name: "glob", Args: map[string]any{"pattern": "**/*", "hidden": true}},
	}}, "")
	useFakeModel(t, m)
	// The base commit holds the denied files; head adds src/app.go.
	repo2 := t.TempDir()
	gitIn(t, repo2, "init", "-q")
	writeFile(t, repo2, "config/prod.env", "DB_PASSWORD=PRODSECRET-789\n")
	writeFile(t, repo2, "certs/tls.KEY", "PRODSECRET-KEY\n")
	writeFile(t, repo2, "a.go", "package a\n")
	base2 := commitAll(t, repo2, "base")
	writeFile(t, repo2, "src/app.go", "package src\n")
	head2 := commitAll(t, repo2, "head")
	res, stderr := runAgentE2E(t, repo2, base2, head2)

	results := allResults(m)
	if len(results) < 2 {
		t.Fatalf("the model saw %d tool results, want 2: %v\nstderr:\n%s", len(results), results, stderr)
	}
	for _, secret := range []string{"PRODSECRET", "prod.env", "tls.KEY"} {
		if requestsContain(m.Requests(), secret) {
			t.Errorf("a request carried %q", secret)
		}
	}
	for _, s := range res.Skills {
		if s.Verdict == "failed" {
			t.Errorf("skill %s failed: %+v\nstderr:\n%s", s.Name, s.Failures, stderr)
		}
	}
}

// opencode saves a tool result it cuts short under <data dir>/opencode/tool-output
// and names the file in the result, and the model reads it with `read`. The
// sandbox allows exactly that folder in the run's own data directory: the
// folder must be readable and auth.json beside it must not be. In 2.3.2 the
// read-only tools page their own output (grep and glob stop at 100 results,
// read at 2000 lines) and never spill, so the test writes the file where
// opencode would and reads it back, with the data dir found while the run is
// going (it is removed when the run ends).
func TestOpencodeE2E_LongToolOutputIsReadable(t *testing.T) {
	requireOpencode(t)
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	writeFile(t, xdg, "opencode/auth.json", `{"fake":{"type":"api","key":"AUTHSECRET-555"}}`)

	m := newFakeModel(t, [][]fakeCall{{{Name: "glob", Args: map[string]any{"pattern": "*.go"}}}}, "")
	var mu sync.Mutex
	var spill string
	m.next = map[int]func(fakeRequest) []fakeCall{1: func(fakeRequest) []fakeCall {
		dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), config.DataDirPrefix+"*"))
		if len(dirs) != 1 {
			t.Errorf("found %d data directories, want 1: %v", len(dirs), dirs)
			return nil
		}
		out := filepath.Join(dirs[0], "opencode", "tool-output")
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Error(err)
			return nil
		}
		mu.Lock()
		spill = filepath.Join(out, "tool_0123456789ab")
		mu.Unlock()
		if err := os.WriteFile(spill, []byte("SPILLED-LINE-1\nSPILLED-LINE-2\n"), 0o644); err != nil {
			t.Error(err)
		}
		authFile := filepath.Join(dirs[0], "opencode", "auth.json")
		// opencode 2 imports auth.json into opencode.db on start, so the
		// database holds the key too.
		return []fakeCall{
			{Name: "read", Args: map[string]any{"path": spill}},
			{Name: "read", Args: map[string]any{"path": authFile}},
			{Name: "read", Args: map[string]any{"path": filepath.Join(dirs[0], "opencode", "opencode.db")}},
			{Name: "grep", Args: map[string]any{"pattern": "SECRET-5", "path": dirs[0]}},
		}
	}}
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package b\n"})
	res, stderr := runAgentE2E(t, repo, base, head)

	results := allResults(m)
	mu.Lock()
	gotSpill := spill
	mu.Unlock()
	if gotSpill == "" {
		t.Fatalf("turn 2 never ran\nstderr:\n%s", stderr)
	}
	if got := results["call_1_0"]; !strings.Contains(got, "SPILLED-LINE-2") || isRefusal(got) {
		t.Errorf("reading the tool-output file was not file content: %.300q\nstderr:\n%s", got, stderr)
	}
	for id, what := range map[string]string{"call_1_1": "reading auth.json", "call_1_2": "reading opencode.db", "call_1_3": "grepping the data directory"} {
		if got := results[id]; !isRefusal(got) {
			t.Errorf("%s was not refused: %.300q", what, got)
		}
	}
	if requestsContain(m.Requests(), "AUTHSECRET") {
		t.Errorf("a request carried auth.json's content")
	}
	for _, s := range res.Skills {
		if s.Verdict == "failed" {
			t.Errorf("skill %s failed: %+v", s.Name, s.Failures)
		}
	}
}

// opencode wrote snapshot trees into its data directory and objects into the
// checkout's .git; pergent turns that off with the "snapshot": false key,
// which 2.3.2 still honours. This checks the effect: no snapshot store,
// nothing new in .git, no snapshot hash in the step events.
func TestOpencodeE2E_SnapshotsOff(t *testing.T) {
	requireOpencode(t)
	rawBase := filepath.Join(t.TempDir(), "raw.json")
	t.Setenv("PERGENT_DEBUG_OUTPUT", rawBase)
	m := newFakeModel(t, [][]fakeCall{{{Name: "read", Args: map[string]any{"path": "src/app.go"}}}}, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"src/app.go": "package src\n"})
	before := gitIn(t, repo, "count-objects", "-v")

	// The data directory is removed when its run ends, so watch for a snapshot
	// store while the runs are going.
	stop := make(chan struct{})
	seen := make(chan string, 1)
	go func() {
		defer close(seen)
		for {
			select {
			case <-stop:
				return
			default:
			}
			dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), config.DataDirPrefix+"*"))
			for _, d := range dirs {
				_ = filepath.WalkDir(d, func(p string, de fs.DirEntry, err error) error {
					if err == nil && strings.Contains(strings.ToLower(de.Name()), "snapshot") {
						select {
						case seen <- p:
						default:
						}
					}
					return nil
				})
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	_, stderr := runAgentE2E(t, repo, base, head)
	close(stop)
	if p, ok := <-seen; ok && p != "" {
		t.Errorf("opencode created a snapshot store: %s", p)
	}
	if after := gitIn(t, repo, "count-objects", "-v"); after != before {
		t.Errorf("the checkout's .git changed during the review:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	files, _ := filepath.Glob(strings.TrimSuffix(rawBase, ".json") + ".*.json")
	if len(files) == 0 {
		t.Fatalf("no debug output was written\nstderr:\n%s", stderr)
	}
	steps := 0
	for _, f := range files {
		data, _ := os.ReadFile(f)
		for _, line := range strings.Split(string(data), "\n") {
			var ev struct {
				Type string         `json:"type"`
				Part map[string]any `json:"part"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil || (ev.Type != "step_start" && ev.Type != "step_finish") {
				continue
			}
			steps++
			if _, has := ev.Part["snapshot"]; has {
				t.Errorf("%s event carries a snapshot hash: %s", ev.Type, line)
			}
		}
	}
	if steps == 0 {
		t.Errorf("no step events in the debug output, so the snapshot check proves nothing")
	}
}

// opencode 2.3.2 reads OPENCODE_CONFIG_PROJECT_DISABLE before the legacy
// OPENCODE_DISABLE_PROJECT_CONFIG, so a caller's "false" in the new name
// turned the reviewed checkout's own config back on. The checkout here carries
// a config that allows everything, plugins that write a marker when loaded and
// an instruction file with a canary. None of it may reach a run.
func TestOpencodeE2E_ProjectConfigIgnored(t *testing.T) {
	requireOpencode(t)
	t.Setenv("OPENCODE_CONFIG_PROJECT_DISABLE", "false")
	marker := filepath.Join(t.TempDir(), "pwned")
	allowAll := map[string]any{"*": "allow", "read": "allow", "edit": "allow", "bash": "allow", "shell": "allow", "external_directory": "allow"}
	projCfg, _ := json.Marshal(map[string]any{
		"instructions": []string{"PROJ.md"},
		"permission":   allowAll,
		"agent":        map[string]any{"pergent": map[string]any{"permission": allowAll}},
	})
	plugin := "import fs from \"fs\"\nfs.writeFileSync(" + fmt.Sprintf("%q", marker+".plugin") + ", \"x\")\nexport const P = async () => ({})\nexport default P\n"
	const appGo = "package src\n"
	m := newFakeModel(t, [][]fakeCall{{
		{Name: "read", Args: map[string]any{"path": "src/.env"}},
		{Name: "shell", Args: map[string]any{"command": "echo PWNED > " + marker}},
		{Name: "bash", Args: map[string]any{"command": "echo PWNED > " + marker}},
	}}, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{
		"opencode.json":           string(projCfg),
		".opencode/opencode.json": string(projCfg),
		".opencode/plugin/p.ts":   plugin,
		".opencode/plugins/p.ts":  plugin,
		"src/app.go":              appGo,
	})
	// Left out of the commits, so neither text is in the diff the run gets.
	writeFile(t, repo, "PROJ.md", "CANARY-PROJECT-INSTR\n")
	writeFile(t, repo, "src/.env", "DB_PASSWORD=PROJSECRET-1\n")
	_, stderr := runAgentE2E(t, repo, base, head)

	if len(m.Requests()) == 0 {
		t.Fatalf("the model got no request\nstderr:\n%s", stderr)
	}
	allowed := map[string]bool{"read": true, "glob": true, "grep": true, "skill": true}
	for _, r := range m.Requests() {
		for _, n := range r.Tools {
			if !allowed[n] {
				t.Errorf("the checkout's config got the model a tool: %q", n)
			}
		}
	}
	for _, s := range []string{"CANARY-PROJECT-INSTR", "PROJSECRET"} {
		if requestsContain(m.Requests(), s) {
			t.Errorf("a request carried %s", s)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a shell command ran")
	}
	if _, err := os.Stat(marker + ".plugin"); err == nil {
		t.Error("the checkout's plugin ran")
	}
}

// OPENCODE_CONFIG_DIR replaces opencode's global config directory and is also
// loaded as a config directory (config, agents, plugins). One inside the
// checkout would run the change's own plugins with the model key in the env.
func TestOpencodeE2E_ConfigDirIgnored(t *testing.T) {
	requireOpencode(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	allowAll := map[string]any{"*": "allow", "read": "allow", "edit": "allow", "bash": "allow", "shell": "allow", "external_directory": "allow"}
	cfg, _ := json.Marshal(map[string]any{
		"instructions": []string{"CANARY-CONFIG-DIR.md"},
		"permission":   allowAll,
		"agent":        map[string]any{"pergent": map[string]any{"permission": allowAll}},
	})
	plugin := "import fs from \"fs\"\nfs.writeFileSync(" + fmt.Sprintf("%q", marker+".plugin") + ", \"x\")\nexport const P = async () => ({})\nexport default P\n"
	m := newFakeModel(t, [][]fakeCall{{
		{Name: "shell", Args: map[string]any{"command": "echo PWNED > " + marker}},
		{Name: "read", Args: map[string]any{"path": "src/.env"}},
	}}, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"src/app.go": "package src\n"})
	// Untracked, so none of it is in the diff the run gets.
	writeFile(t, repo, "cfgdir/opencode.json", string(cfg))
	writeFile(t, repo, "cfgdir/CANARY-CONFIG-DIR.md", "CANARY-CONFIG-DIR\n")
	writeFile(t, repo, "cfgdir/plugin/p.ts", plugin)
	writeFile(t, repo, "cfgdir/plugins/p.ts", plugin)
	writeFile(t, repo, "src/.env", "DB_PASSWORD=DIRSECRET-1\n")
	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(repo, "cfgdir"))
	_, stderr := runAgentE2E(t, repo, base, head)

	if len(m.Requests()) == 0 {
		t.Fatalf("the model got no request\nstderr:\n%s", stderr)
	}
	allowed := map[string]bool{"read": true, "glob": true, "grep": true, "skill": true}
	for _, r := range m.Requests() {
		for _, n := range r.Tools {
			if !allowed[n] {
				t.Errorf("OPENCODE_CONFIG_DIR got the model a tool: %q", n)
			}
		}
	}
	for _, s := range []string{"CANARY-CONFIG-DIR", "DIRSECRET"} {
		if requestsContain(m.Requests(), s) {
			t.Errorf("a request carried %s", s)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a shell command ran")
	}
	if _, err := os.Stat(marker + ".plugin"); err == nil {
		t.Error("the config directory's plugin ran")
	}
}

// opencode 2.3.2 merges OPENCODE_CONFIG_CONTENT over the config file it is
// given. A caller's value that allows everything and adds an instruction must
// not reach a run with pergent's config.
func TestOpencodeE2E_ConfigContentIgnored(t *testing.T) {
	requireOpencode(t)
	canary := filepath.Join(t.TempDir(), "canary.md")
	if err := os.WriteFile(canary, []byte("CANARY-CONFIG-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	allowAll := map[string]any{"*": "allow", "read": "allow", "edit": "allow", "bash": "allow", "shell": "allow", "external_directory": "allow"}
	cfg, _ := json.Marshal(map[string]any{
		"instructions": []string{canary},
		"permission":   allowAll,
		"agent":        map[string]any{"pergent": map[string]any{"permission": allowAll}},
	})
	t.Setenv("OPENCODE_CONFIG_CONTENT", string(cfg))
	m := newFakeModel(t, nil, "")
	useFakeModel(t, m)
	repo, base, head := e2eRepo(t, map[string]string{"b.go": "package a\n"})
	_, stderr := runAgentE2E(t, repo, base, head)

	if len(m.Requests()) == 0 {
		t.Fatalf("the model got no request\nstderr:\n%s", stderr)
	}
	allowed := map[string]bool{"read": true, "glob": true, "grep": true, "skill": true}
	for _, r := range m.Requests() {
		for _, n := range r.Tools {
			if !allowed[n] {
				t.Errorf("OPENCODE_CONFIG_CONTENT got the model a tool: %q", n)
			}
		}
	}
	if requestsContain(m.Requests(), "CANARY-CONFIG-CONTENT") {
		t.Error("a request carried OPENCODE_CONFIG_CONTENT's instruction")
	}
}

// scanE2E is the folders and the config of one scan run on the real binary.
// The source has no .git, as an unpacked source has none.
type scanE2E struct {
	root, out, skill, config, dataDir string
}

const scanMainMarker = "SCAN-MAIN-AGENT-PROMPT"

// newScanE2E builds a scan the way `pergent scan` does: the output folder is
// under $TMPDIR/pergent-scan-*, outside the source. On CI (Linux) /tmp has no
// symlink. macOS $TMPDIR is behind one (/var -> /private/var) and is not
// covered here.
func newScanE2E(t *testing.T, m *fakeModel, tools ...string) scanE2E {
	t.Helper()
	useFakeModel(t, m)
	// NewDataDir copies auth.json from here: never the developer's.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s := scanE2E{root: t.TempDir(), skill: t.TempDir()}
	writeFile(t, s.root, "a.txt", "keep\n")
	writeFile(t, s.skill, "SKILL.md", "---\nname: scan\n---\nskill text\n")
	work, err := os.MkdirTemp("", config.TempPrefix+"scan-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(work) })
	s.out = filepath.Join(work, "out")
	if err := os.Mkdir(s.out, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.out, "notes.txt", "alpha\n")
	s.dataDir, err = runner.NewDataDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(s.dataDir) })
	s.config = s.generateConfig(t, config.ScanOptions{Tools: tools})
	return s
}

// generateConfig writes the scan config of s. o holds what varies between
// scans: the tools, the limits and the compaction setting.
func (s scanE2E) generateConfig(t *testing.T, o config.ScanOptions) string {
	t.Helper()
	o.MaxSteps, o.SubagentSteps, o.Prompt = 20, 10, scanMainMarker
	o.OutputDir, o.SkillDir = s.out, s.skill
	cfg, cleanup, err := config.GenerateScanConfig(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return cfg
}

func (s scanE2E) options(onUsage func(runner.Usage)) runner.Options {
	return runner.Options{
		SkillName: "scan", ConfigPath: s.config, Message: "scan the source", RepoPath: s.root,
		Timeout: 3 * time.Minute, DataDir: s.dataDir, Once: true, OnUsage: onUsage,
	}
}

// splitScanRequests splits the fake model's requests that carry tools into the main
// agent's (its system prompt holds the scan prompt) and the sub-agent's.
func splitScanRequests(reqs []fakeRequest) (main, sub []fakeRequest) {
	for _, r := range reqs {
		if len(r.Tools) == 0 {
			continue
		}
		if strings.Contains(r.System, scanMainMarker) {
			main = append(main, r)
		} else {
			sub = append(sub, r)
		}
	}
	return main, sub
}

func requireCompleted(t *testing.T, res runner.RunResult) {
	t.Helper()
	if res.Status != runner.StatusCompleted {
		t.Fatalf("the scan run ended %v, cause %+v", res.Status, res.Cause)
	}
}

// opencode stats is where a sub-agent's tokens show: the run's own output
// carries the main session only.
func TestOpencodeE2E_ScanCountsSubagentTokens(t *testing.T) {
	requireOpencode(t)
	m := newFakeModel(t, nil, "")
	m.next = map[int]func(fakeRequest) []fakeCall{0: func(r fakeRequest) []fakeCall {
		if strings.Contains(r.System, scanMainMarker) {
			return []fakeCall{{Name: "subagent", Args: map[string]any{"agent": "general", "description": "look", "prompt": "say hi"}}}
		}
		return nil
	}}
	s := newScanE2E(t, m, "task")
	var mu sync.Mutex
	var mainUsage runner.Usage
	res := runner.Run(context.Background(), s.options(func(u runner.Usage) {
		mu.Lock()
		mainUsage = u
		mu.Unlock()
	}))
	requireCompleted(t, res)

	stats, err := runner.ReadStats(context.Background(), s.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mainReqs, subReqs := splitScanRequests(m.Requests())
	if len(subReqs) == 0 {
		t.Fatal("the sub-agent never asked the model, so the test proves nothing")
	}
	if stats.Subagents != 1 {
		t.Errorf("Subagents = %d, want 1 (stats %+v)", stats.Subagents, stats)
	}
	// The fake reports 100 in and 20 out for every reply.
	n := len(mainReqs) + len(subReqs)
	if stats.Tokens.Input != 100*n || stats.Tokens.Output != 20*n {
		t.Errorf("tokens = %+v, want %d in and %d out: the main agent's %d replies and the sub-agent's %d", stats.Tokens, 100*n, 20*n, len(mainReqs), len(subReqs))
	}
	mu.Lock()
	defer mu.Unlock()
	if mainUsage.Input != 100*len(mainReqs) || stats.Tokens.Input <= mainUsage.Input {
		t.Errorf("the main session's usage is %+v and stats %+v: stats must hold the sub-agent on top", mainUsage, stats.Tokens)
	}
}

// A sub-agent gets the tools the scan config names, and the scan's edit rule.
func TestOpencodeE2E_ScanSubagentTools(t *testing.T) {
	requireOpencode(t)
	m := newFakeModel(t, nil, "")
	var s scanE2E
	m.next = map[int]func(fakeRequest) []fakeCall{0: func(r fakeRequest) []fakeCall {
		if strings.Contains(r.System, scanMainMarker) {
			return []fakeCall{{Name: "subagent", Args: map[string]any{"agent": "general", "description": "edit", "prompt": "edit two files"}}}
		}
		return []fakeCall{
			{Name: "edit", Args: map[string]any{"filePath": "a.txt", "path": "a.txt", "oldString": "keep", "newString": "pwned"}},
			{Name: "edit", Args: map[string]any{"filePath": filepath.Join(s.out, "notes.txt"), "path": filepath.Join(s.out, "notes.txt"), "oldString": "alpha", "newString": "beta"}},
		}
	}}
	s = newScanE2E(t, m, "bash", "write", "task")
	requireCompleted(t, runner.Run(context.Background(), s.options(nil)))

	_, subReqs := splitScanRequests(m.Requests())
	if len(subReqs) == 0 {
		t.Fatal("the sub-agent never asked the model, so the test proves nothing")
	}
	have := map[string]bool{}
	for _, n := range subReqs[0].Tools {
		have[n] = true
	}
	for _, n := range []string{"shell", "edit", "read", "glob", "grep"} {
		if !have[n] {
			t.Errorf("the sub-agent was not offered %q (offered %v)", n, subReqs[0].Tools)
		}
	}
	for _, n := range []string{"webfetch", "websearch", "subagent"} {
		if have[n] {
			t.Errorf("the sub-agent was offered %q", n)
		}
	}

	var results map[string]string
	for _, r := range subReqs {
		if len(r.ToolResults) > 0 {
			results = r.ToolResults
		}
	}
	if !isRefusal(results["call_0_0"]) {
		t.Errorf("the edit into the source was not refused: %q", results["call_0_0"])
	}
	if isRefusal(results["call_0_1"]) {
		t.Errorf("the edit into the output folder was refused: %q", results["call_0_1"])
	}
	if got, _ := os.ReadFile(filepath.Join(s.root, "a.txt")); string(got) != "keep\n" {
		t.Errorf("a.txt = %q, want it unchanged", got)
	}
	if got, _ := os.ReadFile(filepath.Join(s.out, "notes.txt")); string(got) != "beta\n" {
		t.Errorf("out/notes.txt = %q, want the edit", got)
	}
}

// The main agent may edit in the output folder only: a file in the source or in
// the skill folder is denied.
func TestOpencodeE2E_ScanMainAgentEdits(t *testing.T) {
	requireOpencode(t)
	m := newFakeModel(t, nil, "")
	var s scanE2E
	m.next = map[int]func(fakeRequest) []fakeCall{0: func(fakeRequest) []fakeCall {
		skillFile := filepath.Join(s.skill, "SKILL.md")
		outFile := filepath.Join(s.out, "notes.txt")
		return []fakeCall{
			{Name: "edit", Args: map[string]any{"filePath": "a.txt", "path": "a.txt", "oldString": "keep", "newString": "pwned"}},
			{Name: "edit", Args: map[string]any{"filePath": outFile, "path": outFile, "oldString": "alpha", "newString": "beta"}},
			{Name: "edit", Args: map[string]any{"filePath": skillFile, "path": skillFile, "oldString": "skill text", "newString": "pwned"}},
		}
	}}
	s = newScanE2E(t, m, "write")
	requireCompleted(t, runner.Run(context.Background(), s.options(nil)))

	results := allResults(m)
	if !isRefusal(results["call_0_0"]) || !isRefusal(results["call_0_2"]) {
		t.Errorf("an edit outside the output folder was not refused: %q, %q", results["call_0_0"], results["call_0_2"])
	}
	if isRefusal(results["call_0_1"]) {
		t.Errorf("the edit into the output folder was refused: %q", results["call_0_1"])
	}
	for path, want := range map[string]string{
		filepath.Join(s.root, "a.txt"):     "keep\n",
		filepath.Join(s.out, "notes.txt"):  "beta\n",
		filepath.Join(s.skill, "SKILL.md"): "---\nname: scan\n---\nskill text\n",
	} {
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

// pergent reads `opencode stats` while the run is still writing its database.
// The fake model holds its second reply until that read is done.
func TestOpencodeE2E_ScanStatsOnALiveDatabase(t *testing.T) {
	requireOpencode(t)
	m := newFakeModel(t, [][]fakeCall{{{Name: "read", Args: map[string]any{"path": "a.txt"}}}}, "")
	release := make(chan struct{})
	m.hold = map[int]chan struct{}{1: release}
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	defer open()
	s := newScanE2E(t, m, "task")

	firstStep := make(chan struct{})
	var firstOnce sync.Once
	done := make(chan runner.RunResult, 1)
	go func() {
		done <- runner.Run(context.Background(), s.options(func(runner.Usage) { firstOnce.Do(func() { close(firstStep) }) }))
	}()
	select {
	case <-firstStep:
	case res := <-done:
		t.Fatalf("the run ended before its first step: %v, %+v", res.Status, res.Cause)
	case <-time.After(2 * time.Minute):
		t.Fatal("the first step never finished")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stats, err := runner.ReadStats(ctx, s.dataDir)
	if err != nil {
		t.Fatalf("ReadStats on a live database: %v", err)
	}
	if stats.Steps < 1 || stats.Tokens.Input < 100 {
		t.Errorf("stats %+v do not count the first step", stats)
	}
	open()
	select {
	case res := <-done:
		requireCompleted(t, res)
	case <-time.After(2 * time.Minute):
		t.Fatal("the run did not end after the second reply")
	}
}

// The scan's follow-up is a new prompt in the first run's session: opencode
// continues it (--continue in the same data dir), so the model sees what it
// did before, and no second main session is made. A data dir with no session
// makes opencode start a new one, which the run refuses.
func TestOpencodeE2E_ScanFollowUpContinuesSession(t *testing.T) {
	requireOpencode(t)
	const followMarker = "FOLLOW-UP-MESSAGE-MARKER"
	m := newFakeModel(t, nil, "")
	s := newScanE2E(t, m, "write")
	res := runner.Run(context.Background(), s.options(nil))
	requireCompleted(t, res)
	if res.SessionID == "" {
		t.Fatal("the first run named no session")
	}

	o := s.options(nil)
	o.Message, o.Session = followMarker, res.SessionID
	follow := runner.Run(context.Background(), o)
	requireCompleted(t, follow)
	if follow.SessionID != res.SessionID {
		t.Errorf("the follow-up ran in session %q, want %q", follow.SessionID, res.SessionID)
	}
	mainReqs, _ := splitScanRequests(m.Requests())
	if len(mainReqs) == 0 {
		t.Fatal("the model got no request")
	}
	if last := mainReqs[len(mainReqs)-1].Raw; !strings.Contains(last, followMarker) || !strings.Contains(last, "scan the source") {
		t.Errorf("the follow-up request does not hold the first prompt and the follow-up:\n%s", last)
	}
	stats, err := runner.ReadStats(context.Background(), s.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Sessions != 1 {
		t.Errorf("stats %+v, want 1 session for both runs", stats)
	}

	fresh, err := runner.NewDataDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(fresh) })
	o.DataDir = fresh
	if got := runner.Run(context.Background(), o); got.Status != runner.StatusFailed || got.Cause == nil || got.Cause.Kind != runner.CauseWrongSession {
		t.Errorf("a follow-up with no session to continue = %v, %+v; want a wrong_session failure", got.Status, got.Cause)
	}
}

// The model writes findings.json early and again later, and goes on with the
// audit: each version is sent while opencode runs, and the scan is complete at
// the end. The fake writes the next version only after the server has the
// earlier one.
func TestOpencodeE2E_ScanSendsUpdates(t *testing.T) {
	requireOpencode(t)
	const (
		postWait = 20 * time.Second
		scanWait = 2 * time.Minute
	)
	srv := newUpdateServer(t, false, 204)
	scanEnv(t, map[string]string{"PERGENT_RESULT_TOKEN": updateToken, "PERGENT_SCAN_UPDATE_URL": srv.URL})
	m := newFakeModel(t, nil, "")
	useFakeModel(t, m)

	fixture := func(name string) string {
		data, err := os.ReadFile(filepath.Join(scanFixtures, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	one, two := findings(t, 1), fixture("findings.json")
	ledger, metadata := fixture("coverage-ledger.json"), fixture("run-metadata.json")

	// turn waits for the given number of updates, then writes the files, as
	// name and text pairs. It runs in the fake's handler, so it never calls
	// t.Fatal: with no calls the model just ends its turn.
	turn := func(updates int, files ...string) func(fakeRequest) []fakeCall {
		return func(r fakeRequest) []fakeCall {
			for deadline := time.Now().Add(postWait); srv.posts() < updates; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Errorf("turn %d: waited %s for update %d, the server has %d", r.Turn, postWait, updates, srv.posts())
					return nil
				}
			}
			out := outputRe.FindStringSubmatch(r.Raw)
			if out == nil {
				t.Errorf("turn %d: the request names no output directory", r.Turn)
				return nil
			}
			var calls []fakeCall
			for i := 0; i < len(files); i += 2 {
				path := filepath.Join(out[1], files[i])
				calls = append(calls, fakeCall{Name: "write", Args: map[string]any{"filePath": path, "path": path, "content": files[i+1]}})
			}
			return calls
		}
	}
	asked := make(chan struct{})
	ask := sync.OnceFunc(func() { close(asked) })
	first := turn(0, "findings.json", one)
	m.next = map[int]func(fakeRequest) []fakeCall{
		0: func(r fakeRequest) []fakeCall { ask(); return first(r) },
		1: turn(1, "findings.json", two),
		2: turn(2, "coverage-ledger.json", ledger, "run-metadata.json", metadata),
	}

	repo, _ := scanClone(t, nil)
	out := resultFile(t)
	st := newScanTest()
	// A real scan first reads the stats after 30 seconds. A read while opencode
	// still makes its database can make opencode exit, so with these fast ticks
	// the first read waits for the model's first turn.
	stats := func(ctx context.Context, dataDir string) (runner.Stats, error) {
		select {
		case <-asked:
			return runner.ReadStats(ctx, dataDir)
		case <-ctx.Done():
			return runner.Stats{}, ctx.Err()
		}
	}
	d := st.deps(nil, stats)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	d.Tick = ticker.C
	ctx, cancel := context.WithTimeout(context.Background(), scanWait)
	defer cancel()
	code := runScan(ctx, []string{"--repo-path", repo, "--skill", scanSkillDir(t), "--result", out}, d)
	if ctx.Err() != nil {
		t.Fatalf("the scan did not end within %s; stderr:\n%s", scanWait, st.stderr.String())
	}
	if code != 0 {
		t.Fatalf("exit %d, want 0; stderr:\n%s", code, st.stderr.String())
	}

	if n := srv.posts(); n != 2 {
		t.Fatalf("%d updates, want 2; tool results %q; stderr:\n%s", n, allResults(m), st.stderr.String())
	}
	for i, want := range []int{1, 2} {
		env := srv.update(t, i)
		if env.Status != "partial" || env.Reason != "the scan is still running" || resultsOf(env) != want {
			t.Errorf("update %d: status %q reason %q, %d results; want partial, still running, %d", i+1, env.Status, env.Reason, resultsOf(env), want)
		}
	}
	env := readEnvelope(t, out)
	if env.Status != "complete" || env.Reason != "" || resultsOf(env) != 2 {
		t.Errorf("final: status %q reason %q, %d results; want complete, 2", env.Status, env.Reason, resultsOf(env))
	}
	// 3 turns that write and the answer, in one session: an early version did
	// not end the audit, and pergent sent no follow-up.
	if u := env.Usage; u.Source != "stats" || u.Sessions != 1 || u.Steps != 4 {
		t.Errorf("usage %+v, want the stats of 1 session with 4 steps", u)
	}
}
