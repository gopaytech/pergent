package scan

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gopaytech/pergent/internal/jsonschema"
)

func priorManifest() Manifest {
	m := cfManifest()
	m.State = []string{"findings.json", "coverage-ledger.json"}
	return m
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWritePriorStateFiles(t *testing.T) {
	t.Parallel()
	skill := copyFixtures(t, "report-schema.json")
	out := t.TempDir()
	p := Prior{State: map[string]string{
		"findings.json":        "[ ]\n",
		"coverage-ledger.json": `{"a":  1}`,
		"other.json":           "no",
	}}
	pr, err := WritePrior(p, priorManifest(), schemaOf(t, skill), out)
	dir := pr.Run
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(out, "run-1") {
		t.Fatalf("dir = %q", dir)
	}
	if got := readFile(t, filepath.Join(dir, "findings.json")); got != "[ ]\n" {
		t.Errorf("findings = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "coverage-ledger.json")); got != `{"a":  1}` {
		t.Errorf("ledger = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "other.json")); err == nil {
		t.Error("a key not in the manifest was written")
	}
}

func decodeRecords(t *testing.T, text string) []map[string]any {
	t.Helper()
	var recs []map[string]any
	if err := json.Unmarshal([]byte(text), &recs); err != nil {
		t.Fatal(err)
	}
	return recs
}

func TestWritePriorDismissalReplaces(t *testing.T) {
	t.Parallel()
	skill := copyFixtures(t, "report-schema.json")
	state := `[{"verdict":"confirmed","fingerprint":"f1","title":"old","description":"d","trace":[{"kind":"sink","file":"a.go","line":3}],"execution":{"attacker_perspective":"a","observed_result":"o"},"remediation":{"strategy":"s"},"severity":{"overall_severity":"high"},"confidence":{"score":"high"}},
{"verdict":"needs_validation","fingerprint":"f2","title":"keep","description":"d","trace":[{"kind":"entrypoint","file":"b.go","line":1}],"validation_plan":{"local":"l","deployment":"d"}}]`
	p := Prior{
		State:     map[string]string{"findings.json": state},
		Dismissed: []Dismissed{{Fingerprint: "f1", Title: "Weak hash", File: "a/b.go", Line: 12, Reason: "false_positive", Comment: "It is a test key."}},
	}
	pr, err := WritePrior(p, priorManifest(), schemaOf(t, skill), t.TempDir())
	dir := pr.Run
	if err != nil {
		t.Fatal(err)
	}
	recs := decodeRecords(t, readFile(t, filepath.Join(dir, "findings.json")))
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	r := recs[0]
	if r["verdict"] != "rejected" || r["fingerprint"] != "f1" || r["title"] != "Weak hash" {
		t.Errorf("record = %v", r)
	}
	if r["reason"] != "A maintainer dismissed this finding as a false positive. It is a test key." {
		t.Errorf("reason = %q", r["reason"])
	}
	if r["description"] != "Weak hash" || r["claimed_root_cause"] != "Weak hash" {
		t.Errorf("text fields = %v", r)
	}
	if recs[1]["fingerprint"] != "f2" || recs[1]["verdict"] != "needs_validation" {
		t.Errorf("other record = %v", recs[1])
	}
}

func TestWritePriorDismissalAdds(t *testing.T) {
	t.Parallel()
	skill := copyFixtures(t, "report-schema.json")
	reasons := map[string]string{
		"false_positive":  "a false positive",
		"wont_fix":        "won't fix",
		"used_in_tests":   "used in tests",
		"mitigated":       "mitigated",
		"acceptable_risk": "an acceptable risk",
	}
	for reason, words := range reasons {
		p := Prior{Dismissed: []Dismissed{{Fingerprint: "f9", Title: "T", File: "x.go", Line: 0, Reason: reason}}}
		pr, err := WritePrior(p, priorManifest(), schemaOf(t, skill), t.TempDir())
		dir := pr.Run
		if err != nil {
			t.Fatal(err)
		}
		text := readFile(t, filepath.Join(dir, "findings.json"))
		recs := decodeRecords(t, text)
		if len(recs) != 1 || recs[0]["verdict"] != "rejected" || recs[0]["fingerprint"] != "f9" {
			t.Fatalf("records = %v", recs)
		}
		if want := "A maintainer dismissed this finding as " + words + "."; recs[0]["reason"] != want {
			t.Errorf("reason = %q, want %q", recs[0]["reason"], want)
		}
		raw, err := jsonschema.Decode([]byte(text), 1<<20, 64)
		if err != nil {
			t.Fatal(err)
		}
		schema, err := jsonschema.Compile([]byte(readFile(t, filepath.Join(skill, "report-schema.json"))))
		if err != nil {
			t.Fatal(err)
		}
		if errs := schema.Validate(raw); len(errs) > 0 {
			t.Fatalf("schema: %v", errs)
		}
		trace := recs[0]["trace"].([]any)[0].(map[string]any)
		if trace["kind"] != "sink" || trace["file"] != "x.go" || trace["scope"] != "x.go" || trace["line"].(float64) != 1 {
			t.Errorf("trace = %v", trace)
		}
	}
}

func TestWritePriorDropsBadDismissals(t *testing.T) {
	t.Parallel()
	skill := copyFixtures(t, "report-schema.json")
	p := Prior{Dismissed: []Dismissed{
		{Fingerprint: "ok", Title: "Fine", File: "a.go", Line: 2, Reason: "mitigated"},
		{Fingerprint: "blank", Title: "  ​ ", File: "a.go", Line: 2, Reason: "mitigated"},
		{Fingerprint: "nofile", Title: "T", File: "", Line: 2, Reason: "mitigated"},
		{Fingerprint: "ok", Title: "Second", File: "a.go", Line: 2, Reason: "wont_fix"},
	}}
	pr, err := WritePrior(p, priorManifest(), schemaOf(t, skill), t.TempDir())
	dir := pr.Run
	if err != nil {
		t.Fatal(err)
	}
	recs := decodeRecords(t, readFile(t, filepath.Join(dir, "findings.json")))
	if len(recs) != 1 || recs[0]["title"] != "Fine" {
		t.Fatalf("records = %v", recs)
	}
	// With no usable schema, no dismissal is written (fail closed).
	pr, err = WritePrior(p, priorManifest(), schemaOf(t, t.TempDir()), t.TempDir())
	dir = pr.Run
	if err != nil || dir != "" {
		t.Errorf("no schema: dir = %q, err = %v", dir, err)
	}
	// A state findings.json that is not a record list drops the dismissals, keeps the state.
	p.State = map[string]string{"findings.json": `{"x":1}`}
	pr, err = WritePrior(p, priorManifest(), schemaOf(t, skill), t.TempDir())
	dir = pr.Run
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "findings.json")); got != `{"x":1}` {
		t.Errorf("findings = %q", got)
	}
}

func TestWritePriorNone(t *testing.T) {
	t.Parallel()
	skill := copyFixtures(t, "report-schema.json")
	for name, p := range map[string]Prior{
		"empty":           {},
		"only other keys": {State: map[string]string{"other.json": "x"}},
	} {
		out := t.TempDir()
		pr, err := WritePrior(p, priorManifest(), schemaOf(t, skill), out)
		dir := pr.Run
		if err != nil || dir != "" {
			t.Errorf("%s: dir = %q, err = %v", name, dir, err)
		}
		if _, err := os.Stat(filepath.Join(out, "run-1")); err == nil {
			t.Errorf("%s: run-1 was made", name)
		}
	}
}

func TestReadPriorRefuses(t *testing.T) {
	t.Parallel()
	write := func(t *testing.T, s string) string {
		path := filepath.Join(t.TempDir(), "prior.json")
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	entry := func(k, v string) string {
		m := map[string]any{"fingerprint": "f1", "title": "t", "file": "a.go", "line": 1, "reason": "false_positive"}
		if k != "" {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return string(b)
	}

	t.Run("good", func(t *testing.T) {
		p, err := ReadPrior(write(t, `{"state":{"findings.json":"[]"},"dismissed":[`+entry("rule", "go-sql")+`]}`))
		if err != nil {
			t.Fatal(err)
		}
		if p.State["findings.json"] != "[]" || len(p.Dismissed) != 1 || p.Dismissed[0].Rule != "go-sql" {
			t.Errorf("prior = %+v", p)
		}
	})
	t.Run("file level", func(t *testing.T) {
		for name, content := range map[string]string{
			"unknown key":            `{"state":{},"extra":1}`,
			"unknown entry key":      `{"dismissed":[{"fingerprint":"f1","title":"t","file":"a","line":1,"reason":"mitigated","x":1}]}`,
			"duplicate key":          `{"state":{},"state":{}}`,
			"not json":               `nope`,
			"state not text":         `{"state":{"findings.json":1}}`,
			"too big":                `{"state":{"findings.json":"` + strings.Repeat("a", MaxPrior) + `"}}`,
			"unknown continue key":   `{"state":{},"continue":{"skill_commit":"x","extra":1}}`,
			"continue not an object": `{"state":{},"continue":[]}`,
			"skill commit not text":  `{"state":{},"continue":{"skill_commit":1}}`,
		} {
			if _, err := ReadPrior(write(t, content)); err == nil {
				t.Errorf("%s: no error", name)
			}
		}
		if _, err := ReadPrior(filepath.Join(t.TempDir(), "none.json")); err == nil {
			t.Error("missing file: no error")
		}
	})
	t.Run("bad entries dropped", func(t *testing.T) {
		bad := []string{
			entry("reason", "because"),
			entry("fingerprint", "-x"),
			entry("comment", strings.Repeat("c", 1001)),
			entry("rule", strings.Repeat("r", 201)),
		}
		p, err := ReadPrior(write(t, `{"dismissed":[`+strings.Join(bad, ",")+`,`+entry("comment", strings.Repeat("c", 1000))+`]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Dismissed) != 1 || len(p.Dismissed[0].Comment) != 1000 {
			t.Errorf("dismissed = %d entries, want the one good entry", len(p.Dismissed))
		}
	})
}

// secretLayout writes text as a Kubernetes Secret item: the real file is in a
// timestamped folder, ..data links to it, ..data_tmp is a leftover link of an
// update, and prior.json links to ..data/prior.json. It returns the
// prior.json path.
func secretLayout(t *testing.T, text string) string {
	t.Helper()
	in := t.TempDir()
	stamp := filepath.Join(in, "..2026_11_27_10_00_00.000000001")
	if err := os.Mkdir(stamp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stamp, "prior.json"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"..data":     filepath.Base(stamp),
		"..data_tmp": filepath.Base(stamp),
		"prior.json": "..data/prior.json",
	} {
		if err := os.Symlink(target, filepath.Join(in, link)); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(in, "prior.json")
}

func TestReadPriorSecretLayout(t *testing.T) {
	t.Parallel()
	t.Run("read through the links", func(t *testing.T) {
		t.Parallel()
		p, err := ReadPrior(secretLayout(t, `{"state":{"findings.json":"[]"},"dismissed":[]}`))
		if err != nil {
			t.Fatalf("ReadPrior() error: %v", err)
		}
		if p.State["findings.json"] != "[]" {
			t.Errorf("prior = %+v", p)
		}
	})
	t.Run("the resolved file is still checked", func(t *testing.T) {
		t.Parallel()
		big := secretLayout(t, `{"state":{"findings.json":"`+strings.Repeat("a", MaxPrior)+`"}}`)
		if _, err := ReadPrior(big); !errors.Is(err, ErrTooBig) {
			t.Errorf("a link to a file over MaxPrior: error %v, want ErrTooBig", err)
		}
		dir := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(dir, "prior.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPrior(filepath.Join(dir, "prior.json")); !errors.Is(err, ErrNotRegular) {
			t.Errorf("a link to a folder: error %v, want ErrNotRegular", err)
		}
		if err := os.Symlink("gone.json", filepath.Join(dir, "dangling.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPrior(filepath.Join(dir, "dangling.json")); err == nil {
			t.Error("a dangling link: no error")
		}
	})
}

const pinnedCommit = "c1c8a8c1471069fb0e188eeaff69b8e8db6564a8"

func TestReadPriorContinue(t *testing.T) {
	t.Parallel()
	withFiles := func(v string) string {
		if v == "" {
			return `{"state":{},"continue":{"skill_commit":"` + pinnedCommit + `"}}`
		}
		return `{"state":{},"continue":{"skill_commit":"` + pinnedCommit + `","changed_files":` + v + `}}`
	}
	tests := []struct {
		name    string
		content string
		want    []string // nil = unknown
		empty   bool     // want a non-nil empty list
	}{
		{name: "list", content: withFiles(`["src/a.go","b.go"]`), want: []string{"src/a.go", "b.go"}},
		{name: "empty list", content: withFiles(`[]`), empty: true},
		{name: "null", content: withFiles(`null`)},
		{name: "missing key", content: withFiles("")},
		{name: "absolute", content: withFiles(`["/etc/x"]`)},
		{name: "dot dot part", content: withFiles(`["a/../b"]`)},
		{name: "dot part", content: withFiles(`["./a.go"]`)},
		{name: "empty part", content: withFiles(`["a//b"]`)},
		{name: "trailing slash", content: withFiles(`["a/"]`)},
		{name: "dot dot in a name is fine", content: withFiles(`["docs/v1..v2.md"]`), want: []string{"docs/v1..v2.md"}},
		{name: "backslash", content: withFiles(`["a\\b"]`)},
		{name: "nul", content: withFiles(`["a\u0000b"]`)},
		{name: "newline", content: withFiles(`["a\nb"]`)},
		{name: "carriage return", content: withFiles(`["a\rb"]`)},
		{name: "empty path", content: withFiles(`["ok.go",""]`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "prior.json")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			p, err := ReadPrior(path)
			if err != nil {
				t.Fatal(err)
			}
			if p.Continue == nil || p.Continue.SkillCommit != pinnedCommit {
				t.Fatalf("continue = %+v", p.Continue)
			}
			got := p.Continue.ChangedFiles
			switch {
			case tt.empty:
				if got == nil || len(*got) != 0 {
					t.Errorf("changed files = %v, want an empty list", got)
				}
			case tt.want == nil:
				if got != nil {
					t.Errorf("changed files = %v, want unknown", *got)
				}
			default:
				if got == nil || strings.Join(*got, "|") != strings.Join(tt.want, "|") {
					t.Errorf("changed files = %v, want %v", got, tt.want)
				}
			}
		})
	}
	for name, content := range map[string]string{
		"continue null": `{"state":{},"continue":null}`,
		"no continue":   `{"state":{}}`,
	} {
		path := filepath.Join(t.TempDir(), "prior.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := ReadPrior(path)
		if err != nil || p.Continue != nil {
			t.Errorf("%s: continue = %+v, err = %v", name, p.Continue, err)
		}
	}
}

func TestWritePriorContinue(t *testing.T) {
	t.Parallel()
	skill := copyFixtures(t, "report-schema.json")
	list := func(s ...string) *[]string { return &s }
	dismissal := Dismissed{Fingerprint: "f9", Title: "T", File: "x.go", Line: 1, Reason: "mitigated"}
	both := map[string]string{"findings.json": "[]", "coverage-ledger.json": "[]"}
	tests := []struct {
		name        string
		cont        *Continue
		state       map[string]string
		dismissed   []Dismissed
		wantLedger  bool
		wantChanged *string // nil = no file
		wantIgnored string
	}{
		{name: "no continue", state: both, wantLedger: true},
		{name: "same skill, list", cont: &Continue{pinnedCommit, list("src/a.go", "b.go")}, state: both, wantLedger: true, wantChanged: ptr("src/a.go\nb.go\n")},
		{name: "same skill, empty list", cont: &Continue{pinnedCommit, list()}, state: both, wantLedger: true, wantChanged: ptr("")},
		{name: "same skill, unknown", cont: &Continue{pinnedCommit, nil}, state: both, wantLedger: true},
		{name: "same skill, no ledger in state", cont: &Continue{pinnedCommit, list("a.go")}, state: map[string]string{"findings.json": "[]"}},
		{name: "skill changed", cont: &Continue{strings.Repeat("0", 40), list("a.go")}, state: both, wantIgnored: ContinueSkillChanged},
		{name: "empty skill commit", cont: &Continue{"", list("a.go")}, state: both, wantIgnored: ContinueSkillChanged},
		{name: "skill changed with a dismissal", cont: &Continue{strings.Repeat("0", 40), list("a.go")}, state: both, dismissed: []Dismissed{dismissal}, wantIgnored: ContinueSkillChanged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := priorManifest()
			m.Commit = pinnedCommit
			out := t.TempDir()
			p := Prior{State: tt.state, Dismissed: tt.dismissed, Continue: tt.cont}
			pr, err := WritePrior(p, m, schemaOf(t, skill), out)
			if err != nil {
				t.Fatal(err)
			}
			if pr.Run != filepath.Join(out, "run-1") {
				t.Fatalf("run = %q", pr.Run)
			}
			if pr.ContinueIgnored != tt.wantIgnored {
				t.Errorf("continue ignored = %q, want %q", pr.ContinueIgnored, tt.wantIgnored)
			}
			_, err = os.Stat(filepath.Join(pr.Run, "coverage-ledger.json"))
			if (err == nil) != tt.wantLedger {
				t.Errorf("ledger written = %v, want %v", err == nil, tt.wantLedger)
			}
			if _, ok := p.State["coverage-ledger.json"]; ok != (len(tt.state) == 2) {
				t.Error("the input state was changed")
			}
			if tt.wantChanged == nil {
				if pr.ChangedFiles != "" {
					t.Errorf("changed files path = %q, want none", pr.ChangedFiles)
				}
				if _, err := os.Stat(filepath.Join(out, ChangedFilesName)); err == nil {
					t.Error("changed-files.txt was written")
				}
			} else {
				if pr.ChangedFiles != filepath.Join(out, ChangedFilesName) {
					t.Fatalf("changed files path = %q", pr.ChangedFiles)
				}
				if got := readFile(t, pr.ChangedFiles); got != *tt.wantChanged {
					t.Errorf("changed-files.txt = %q, want %q", got, *tt.wantChanged)
				}
				info, err := os.Stat(pr.ChangedFiles)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("mode = %v", info.Mode())
				}
			}
			if len(tt.dismissed) > 0 {
				recs := decodeRecords(t, readFile(t, filepath.Join(pr.Run, "findings.json")))
				if len(recs) != 1 || recs[0]["verdict"] != "rejected" {
					t.Errorf("findings = %v", recs)
				}
			}
		})
	}
}

func ptr(s string) *string { return &s }

func TestSkipLine(t *testing.T) {
	t.Parallel()
	want := "Changed files: /w/prior/changed-files.txt lists every repository path that changed since the prior run, one per line. A prior covered unit in this run's scope stays covered with `prior_covered_same_source` only when none of its prior reviewed_paths is a changed path or a folder that holds one, and no changed path is a new file in its area that no prior unit reviewed. Then copy its owner and evidence, and do not hunt it again: copy only its local_checks with method source, each unchanged, set its reviewed_paths to the union of their reviewed_paths, and keep its attempts, result_fingerprints and unresolved empty. Every other prior covered unit, and one with no source check, is current work."
	if got := SkipLine("/w/prior/changed-files.txt"); got != want {
		t.Errorf("SkipLine() = %q", got)
	}
}
