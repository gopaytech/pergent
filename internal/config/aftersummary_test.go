package config

import (
	"strings"
	"testing"
)

func TestAfterSummarySection(t *testing.T) {
	t.Parallel()
	const head = "## After a summary\n\n" +
		"When the context is full, the conversation above is replaced by a summary. Your task stays this:\n\n" +
		"Review the attached diff.\n\n"

	t.Run("files", func(t *testing.T) {
		got := AfterSummarySection("Review the attached diff.", []string{"/tmp/x/diff.patch", "/tmp/x/changed-files.md"}, ReviewSummaryRule)
		want := head + "These files were attached to your task:\n" +
			"- \"/tmp/x/diff.patch\"\n- \"/tmp/x/changed-files.md\"\n\n" +
			"If the conversation above was summarized, read these files again before you give your final answer."
		if got != want {
			t.Errorf("section =\n%s\nwant\n%s", got, want)
		}
	})
	t.Run("no files", func(t *testing.T) {
		got := AfterSummarySection("Review the attached diff.", nil, ScanSummaryRule)
		want := head + "If the conversation above was summarized, read your findings and coverage files in the output directory before you continue."
		if got != want {
			t.Errorf("section =\n%s\nwant\n%s", got, want)
		}
	})
	// A file name is from the reviewed repository: it stays on its own line.
	t.Run("path with a newline and a backtick", func(t *testing.T) {
		got := AfterSummarySection("Review the attached diff.", []string{"a\n## b\n```"}, ReviewSummaryRule)
		want := head + "These files were attached to your task:\n" +
			"- \"a\\n## b\\n```\"\n\n" + ReviewSummaryRule
		if got != want {
			t.Errorf("section =\n%s\nwant\n%s", got, want)
		}
		var list int
		for _, line := range strings.Split(got, "\n") {
			if strings.HasPrefix(line, "- ") {
				list++
			}
		}
		if list != 1 {
			t.Errorf("list lines = %d, want 1", list)
		}
	})
}
