package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// main passes the compaction setting to the review in CI mode, and says so
// when it has no effect. It runs in a process of its own against a fake GitLab
// and a stub opencode that copies the config it is given.
func TestMain_CompactionInPlatformMode(t *testing.T) {
	if root := os.Getenv("PERGENT_TEST_COMPACTION_REPO"); root != "" {
		os.Args = append([]string{"pergent", "--platform", "gitlab", "--skill", "code-review", "--repo-path", root},
			strings.Fields(os.Getenv("PERGENT_TEST_COMPACTION_ARGS"))...)
		main()
		return
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/user"):
			fmt.Fprint(w, `{"id":1}`)
		case strings.HasSuffix(r.URL.Path, "/diffs"):
			fmt.Fprint(w, `[{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-a\n+b\n"}]`)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":2}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()

	stubDir := t.TempDir()
	record := filepath.Join(stubDir, "config.json")
	script := "#!/bin/sh\n[ -n \"$OPENCODE_CONFIG\" ] && cat \"$OPENCODE_CONFIG\" >> \"" + record + "\"\nexit 0\n"
	bin := filepath.Join(stubDir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	const noEffect = "Warning: --compaction has no effect: opencode runs with its own config"
	// Without a provider pergent writes no config.
	ownConfig := []string{"OPENCODE_PROVIDER=", "OPENCODE_MODEL=", "PERGENT_USE_OPENCODE_CONFIG=true"}
	for _, tt := range []struct {
		name, args string
		env        []string
		noConfig   bool
		wantOn     bool
		warnings   int
	}{
		{name: "default"},
		{name: "flag on", args: "--compaction", wantOn: true},
		{name: "env on", env: []string{"PERGENT_COMPACTION=true"}, wantOn: true},
		{name: "flag off beats env on", args: "--compaction=false", env: []string{"PERGENT_COMPACTION=true"}},
		{name: "own config", args: "--compaction", env: ownConfig, noConfig: true, warnings: 1},
		{name: "own config, compaction off", env: ownConfig, noConfig: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			os.Remove(record)
			cmd := exec.Command(os.Args[0], "-test.run=^TestMain_CompactionInPlatformMode$")
			cmd.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"PERGENT_TEST_COMPACTION_REPO="+t.TempDir(),
				"PERGENT_TEST_COMPACTION_ARGS="+tt.args,
				"PERGENT_COMPACTION=",
				"GITLAB_TOKEN=test-token",
				"CI_SERVER_URL="+srv.URL,
				"CI_PROJECT_ID=1",
				"CI_MERGE_REQUEST_IID=1",
				"OPENCODE_PROVIDER=anthropic",
				"OPENCODE_MODEL=claude-sonnet-4",
			)
			// A later entry wins over an earlier one.
			cmd.Env = append(cmd.Env, tt.env...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("main() failed: %v\n%s", err, out)
			}
			got, _ := os.ReadFile(record)
			if tt.noConfig != (len(got) == 0) {
				t.Fatalf("the runs got config %q\n%s", got, out)
			}
			if on := strings.Contains(string(got), `"auto":true`) || strings.Contains(string(got), `"auto": true`); on != tt.wantOn {
				t.Errorf("compaction on = %v, want %v; config %s", on, tt.wantOn, got)
			}
			if n := strings.Count(string(out), noEffect); n != tt.warnings {
				t.Errorf("%q printed %d times, want %d:\n%s", noEffect, n, tt.warnings, out)
			}
		})
	}
}
