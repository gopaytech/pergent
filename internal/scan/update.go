package scan

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/gopaytech/pergent/internal/jsonschema"
)

// Snapshot is one version of the report and what was beside it.
type Snapshot struct {
	Digest string // SHA-256 of the report file, in hex
	Out    Converted
	State  map[string]string
}

// afterRead runs between the read and the second digest of ReadSnapshot. It is
// nil outside its test.
var afterRead func()

// ReportDigest is the digest of the report file; ok is false when
// ReportMissing is true.
func ReportDigest(m Manifest, outDir string) (digest string, ok bool) {
	_, data, err := readReport(m, outDir)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), true
}

// ReadSnapshot reads the report and the state files. ok is false when the
// report is missing or changed during the read. Out.Valid says if it can be used.
func ReadSnapshot(m Manifest, schema *jsonschema.Schema, outDir string) (s Snapshot, ok bool) {
	// The model may write the report while pergent reads it.
	before, ok := ReportDigest(m, outDir)
	if !ok {
		return Snapshot{}, false
	}
	s = Snapshot{Digest: before, Out: Convert(m, schema, outDir), State: ReadState(m, outDir)}
	if afterRead != nil {
		afterRead()
	}
	if after, ok := ReportDigest(m, outDir); !ok || after != before {
		return Snapshot{}, false
	}
	return s, true
}
