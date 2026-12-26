package config

import (
	"strconv"
	"strings"
)

// The rules the after-summary section ends with.
const (
	ReviewSummaryRule = "If the conversation above was summarized, read these files again before you give your final answer."
	ScanSummaryRule   = "If the conversation above was summarized, read your findings and coverage files in the output directory before you continue."
)

// AfterSummarySection is the end of the agent prompt of a run with compaction.
// opencode's summary replaces a run's message and attached files, but not the
// agent prompt, so the section holds the task, the attached files and what to
// do with them. task is written as it is, into the system prompt: the caller
// must quote every name from the reviewed repository in it, and put no model
// text in it. files are pergent's own temp files; they are quoted too.
func AfterSummarySection(task string, files []string, rule string) string {
	var b strings.Builder
	b.WriteString("## After a summary\n\n" +
		"When the context is full, the conversation above is replaced by a summary. Your task stays this:\n\n")
	b.WriteString(task + "\n\n")
	if len(files) > 0 {
		b.WriteString("These files were attached to your task:\n")
		for _, f := range files {
			b.WriteString("- " + strconv.Quote(f) + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString(rule)
	return b.String()
}
