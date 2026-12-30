package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func snapshotManifest() Manifest {
	m := cfManifest()
	m.State = []string{"findings.json", "coverage-ledger.json"}
	return m
}

func TestReadSnapshot(t *testing.T) {
	t.Parallel()
	m, schema := snapshotManifest(), schemaOf(t, testdataDir)

	t.Run("fixtures", func(t *testing.T) {
		t.Parallel()
		s, ok := ReadSnapshot(m, schema, testdataDir)
		if !ok || !s.Out.Valid || len(s.Out.Results) != 2 {
			t.Fatalf("ok = %v, out = %+v", ok, s.Out)
		}
		if len(s.State) != 2 || s.State["findings.json"] == "" || s.State["coverage-ledger.json"] == "" {
			t.Fatalf("state = %v", s.State)
		}
	})
	t.Run("no report", func(t *testing.T) {
		t.Parallel()
		for name, mk := range map[string]func(string) error{
			"missing": func(string) error { return nil },
			"link": func(p string) error {
				target := p + ".target"
				if err := os.WriteFile(target, []byte(`[]`), 0o600); err != nil {
					return err
				}
				return os.Symlink(target, p)
			},
			"fifo": func(p string) error { return syscall.Mkfifo(p, 0o600) },
		} {
			dir := t.TempDir()
			if err := mk(filepath.Join(dir, "findings.json")); err != nil {
				t.Fatal(err)
			}
			if s, ok := ReadSnapshot(m, schema, dir); ok {
				t.Errorf("%s: ok, snapshot = %+v", name, s)
			}
			if d, ok := ReportDigest(m, dir); ok || d != "" {
				t.Errorf("%s: ReportDigest = %q, %v", name, d, ok)
			}
		}
	})
	t.Run("cut file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFindings(t, dir, `[{"verdict":"conf`)
		s, ok := ReadSnapshot(m, schema, dir)
		if !ok || s.Out.Valid {
			t.Fatalf("ok = %v, out = %+v", ok, s.Out)
		}
	})
	t.Run("digest", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var seen []string
		for _, body := range []string{`[]`, `[ ]`} {
			writeFindings(t, dir, body)
			sum := sha256.Sum256([]byte(body))
			want := hex.EncodeToString(sum[:])
			s, ok := ReadSnapshot(m, schema, dir)
			d, dok := ReportDigest(m, dir)
			if !ok || !dok || s.Digest != want || d != want {
				t.Fatalf("%s: snapshot %q %v, ReportDigest %q %v, want %q", body, s.Digest, ok, d, dok, want)
			}
			seen = append(seen, s.Digest)
		}
		if seen[0] == seen[1] {
			t.Fatal("the digest did not change with the content")
		}
	})
}

// Not parallel: it sets the package variable afterRead.
func TestReadSnapshotTorn(t *testing.T) {
	defer func() { afterRead = nil }()
	schema := schemaOf(t, testdataDir)
	for name, change := range map[string]func(path string) error{
		"changed": func(p string) error { return os.WriteFile(p, []byte(`[ ]`), 0o600) },
		"removed": os.Remove,
	} {
		dir := t.TempDir()
		writeFindings(t, dir, `[]`)
		afterRead = func() {
			if err := change(filepath.Join(dir, "findings.json")); err != nil {
				t.Fatal(err)
			}
		}
		if s, ok := ReadSnapshot(snapshotManifest(), schema, dir); ok {
			t.Errorf("%s: ok, snapshot = %+v", name, s)
		}
	}
}
