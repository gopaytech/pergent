package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// main passes the compaction setting to the review in CI mode, and says so
// when it has no effect. The stub opencode copies the config it is given.
func TestMain_CompactionInPlatformMode(t *testing.T) {
	record := filepath.Join(t.TempDir(), "config.json")
	script := "#!/bin/sh\n[ -n \"$OPENCODE_CONFIG\" ] && cat \"$OPENCODE_CONFIG\" >> \"" + record + "\"\nexit 0\n"
	run := platformMain(t, "COMPACTION",
		`[{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-a\n+b\n"}]`, script)
	if run == nil {
		return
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
			// A later entry wins over an earlier one.
			out := run(t, tt.args, append([]string{"PERGENT_COMPACTION="}, tt.env...)...)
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
