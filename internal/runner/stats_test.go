package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseStats(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("testdata", "stats.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseStats(data)
	if err != nil {
		t.Fatalf("ParseStats() error: %v", err)
	}
	want := Stats{
		Sessions: 1, Subagents: 2, Steps: 7,
		Tokens: Usage{Input: 1200, Output: 340, Reasoning: 50, CacheRead: 9000, CacheWrite: 800},
		Models: []ModelStats{
			{Provider: "acme", Model: "big-model", Steps: 4, Tokens: Usage{Input: 1000, Output: 300, Reasoning: 50, CacheRead: 8000, CacheWrite: 700}},
			{Provider: "acme", Model: "small-model", Steps: 3, Tokens: Usage{Input: 200, Output: 40, CacheRead: 1000, CacheWrite: 100}},
		},
	}
	if got.Sessions != want.Sessions || got.Subagents != want.Subagents || got.Steps != want.Steps || got.Tokens != want.Tokens ||
		!slices.Equal(got.Models, want.Models) {
		t.Errorf("ParseStats() = %+v, want %+v", got, want)
	}
}

func TestParseStatsRefusesBad(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"not json":       "opencode: no database",
		"negative":       `{"sessions":1,"tokens":{"input":-1,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}`,
		"negative model": `{"models":[{"model":{"id":"m","providerID":"p"},"steps":1,"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":-5}}}]}`,
		"negative steps": `{"steps":-1}`,
		// Not usage: a zero would drop the sub-agents from the budget while
		// the source still says stats.
		"empty object":  `{}`,
		"null":          `null`,
		"an error":      `{"error":"no database"}`,
		"no tokens":     `{"sessions":1,"steps":3}`,
		"null tokens":   `{"sessions":1,"tokens":null}`,
		"no sessions":   `{"tokens":{"input":1,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}`,
		"null sessions": `{"sessions":null,"tokens":{"input":1,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}`,
	} {
		if _, err := ParseStats([]byte(in)); err == nil {
			t.Errorf("%s: ParseStats() error = nil, want an error", name)
		}
	}
}

func TestReadStatsCommand(t *testing.T) {
	count := fakeOpencode(t, fakeAttempt{fixture: "stats.json"})
	t.Setenv("OPENCODE_API_KEY", "secret-key")
	t.Setenv("GITLAB_TOKEN", "secret-token")
	data := t.TempDir()

	got, err := ReadStats(context.Background(), data)
	if err != nil {
		t.Fatalf("ReadStats() error: %v", err)
	}
	if got.Subagents != 2 || len(got.Models) != 2 {
		t.Errorf("ReadStats() = %+v, want the fixture", got)
	}
	requireClosedCommand(t, count, "stats --standalone --all --models --json", data)
}

func TestReadStatsFails(t *testing.T) {
	fakeOpencode(t, fakeAttempt{stdout: "no", stderr: "boom", code: 1})
	if _, err := ReadStats(context.Background(), t.TempDir()); err == nil {
		t.Error("ReadStats() error = nil, want one for a failed opencode")
	}
	fakeOpencode(t, fakeAttempt{stdout: "not json"})
	if _, err := ReadStats(context.Background(), t.TempDir()); err == nil {
		t.Error("ReadStats() error = nil, want one for output that is not JSON")
	}
}
