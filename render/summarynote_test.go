package render

import (
	"strings"
	"testing"
)

const testSummaryNote = "Knowledge base: read 1 doc (PROJ-123). 1 failed."

func summaryNoteLine(t *testing.T, c string) int {
	t.Helper()
	i := strings.Index(c, "\n_"+testSummaryNote+"_\n\n")
	if i < 0 || strings.Count(c, testSummaryNote) != 1 {
		t.Fatalf("summary note missing or repeated:\n%s", c)
	}
	return i
}

func TestSummaryNoteAfterTheSummary(t *testing.T) {
	t.Parallel()
	one := []Skill{layoutSkill("code-review")}
	c := Comment(one, Options{SummaryNote: testSummaryNote})
	if s := strings.Index(c, "**Summary:**"); s < 0 || summaryNoteLine(t, c) < s {
		t.Errorf("note not after the summary:\n%s", c)
	}
	// Outside the fold: a collapsed summary does not hide it.
	c = Comment(one, Options{SummaryNote: testSummaryNote, Layout: lay(t, "summary:collapsed", "findings:open")})
	if end := strings.Index(c, "</details>"); end < 0 || summaryNoteLine(t, c) < end {
		t.Errorf("note inside the fold:\n%s", c)
	}
	// Several skills have no single summary; the note is written once.
	summaryNoteLine(t, Comment([]Skill{layoutSkill("a"), layoutSkill("b")}, Options{SummaryNote: testSummaryNote}))
}

func TestSummaryNoteLeftOutWithTheBlock(t *testing.T) {
	t.Parallel()
	c := Comment([]Skill{layoutSkill("code-review")}, Options{SummaryNote: testSummaryNote, Layout: lay(t, "findings:open")})
	if strings.Contains(c, "Knowledge base") {
		t.Errorf("the layout has no summary block:\n%s", c)
	}
}

func TestSummaryNoteEmptyChangesNothing(t *testing.T) {
	t.Parallel()
	skills := []Skill{layoutSkill("code-review")}
	if Comment(skills, Options{}) != Comment(skills, Options{SummaryNote: " \n"}) {
		t.Error("an empty note changed the comment")
	}
}

func TestSummaryNoteIsInert(t *testing.T) {
	t.Parallel()
	c := Comment([]Skill{layoutSkill("code-review")}, Options{SummaryNote: "# x\n@team y [z](https://example.com) <img src=x>"})
	var line string
	for _, l := range strings.Split(c, "\n") {
		if strings.HasPrefix(l, "_") && strings.Contains(l, "team y") {
			line = l
		}
	}
	if line == "" || !strings.HasSuffix(line, "_") {
		t.Fatalf("no one-line note:\n%s", c)
	}
	if strings.Contains(c, "@team") {
		t.Fatalf("raw mention:\n%s", c)
	}
	if strings.Contains(c, "[z](") || strings.Contains(c, "<img") {
		t.Fatalf("raw link or HTML:\n%s", c)
	}
	if strings.Contains(c, "\n# x") || strings.Contains(c, "\n#x") {
		t.Fatalf("heading line:\n%s", c)
	}
	for _, l := range strings.Split(c, "\n") {
		if strings.Contains(l, "team y") && l != line {
			t.Fatalf("note spans lines:\n%s", c)
		}
	}
}

func TestSummaryNoteSurvivesShortAndLimit(t *testing.T) {
	t.Parallel()
	skills, _ := bulkSkills()
	o := Options{SummaryNote: testSummaryNote}

	short := o
	short.Short = true
	summaryNoteLine(t, Comment(skills, short))

	// Every size step, also the ones no limit below reaches, such as the one
	// that drops the summaries.
	for _, l := range shrinkSteps {
		summaryNoteLine(t, render(skills, o, l))
	}

	full := len(Comment(skills, o))
	for _, max := range []int{full - 1, full / 2, full / 4, 1500} {
		lim := o
		lim.MaxLen = max
		c := Comment(skills, lim)
		if len(c) > max {
			t.Fatalf("MaxLen %d: got %d bytes", max, len(c))
		}
		summaryNoteLine(t, c)
	}
}

// Outside text in a note goes in a code span, which keeps its "_" and "#".
func TestSummaryNoteCodeSpan(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ note, want string }{
		"spans are kept": {
			"read 2 docs: `PROJ-1`, `My_doc`. 1 failed.",
			"_read 2 docs: `PROJ-1`, `My_doc`. 1 failed._",
		},
		"no span right after a bracket": {
			"read 1 doc (`PROJ-1`). 1 failed.",
			"_read 1 doc (\\`PROJ-1\\`). 1 failed._",
		},
		"a span can't hold a comment or a layout tag": {
			"read `a <!-- b` and `</details>` today.",
			"_read `a &lt;!-- b` and `&lt;/details>` today._",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := Comment([]Skill{layoutSkill("code-review")}, Options{SummaryNote: tc.note})
			if !strings.Contains(c, "\n"+tc.want+"\n\n") {
				t.Errorf("want the line %q in:\n%s", tc.want, c)
			}
		})
	}
}
