package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gopaytech/pergent/internal/redact"
)

// Compaction is what opencode's saved session says about compactions. The
// output of `opencode run --format json` does not show them.
type Compaction struct {
	Count  int   // completed ones
	Unread bool  // the session could not be read, so Count may be too low
	Usage  Usage // tokens of the summary requests, failed ones included
	// Failure is the error of the session's last compaction when that one
	// failed, nil otherwise. It only names a cause (RootCause): see EventError.
	Failure *EventError
}

// Add returns c followed by o: the sums, Unread when either is, and o's
// Failure.
func (c Compaction) Add(o Compaction) Compaction {
	return Compaction{Count: c.Count + o.Count, Unread: c.Unread || o.Unread, Usage: c.Usage.Add(o.Usage), Failure: o.Failure}
}

// RootCause returns the cause of a run whose session gave c. When a summary
// fails while opencode recovers from an overflow, opencode reports the overflow
// only, so the summary's own error takes its place. Any other cause, and nil
// for a completed run, is returned as it is. Run has done this already when
// Options.Compaction is set.
func (c Compaction) RootCause(cause *Cause) *Cause {
	if cause == nil || cause.Kind != CauseContextOverflow || c.Failure == nil || c.Failure.Name == unreadableError {
		return cause
	}
	root := *cause
	root.setError(*c.Failure)
	root.OtherErrors = slices.DeleteFunc(slices.Clone(cause.OtherErrors), func(o string) bool { return o == c.Failure.describe() })
	return &root
}

// maxExportOutput caps the session export pergent reads, and exportTimeout is
// when it stops opencode. Tests lower them.
var (
	maxExportOutput = 64 << 20
	exportTimeout   = 15 * time.Second
)

// sessionIDPattern is the form of opencode's session ids. An id comes from opencode's
// output, and one that starts with "-" would be read as a flag.
var sessionIDPattern = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)

// compactionError reports whether opencode itself gave up on a compaction
// (compaction.failed, say). A provider's refusal of the summary keeps the
// provider's type.
func (e EventError) compactionError() bool {
	return strings.HasPrefix(e.Name, "compaction.")
}

// contextFull reports whether the error is a context_overflow failure.
func (e EventError) contextFull() bool {
	return e.ContextOverflow() || e.compactionError()
}

// ReadCompactions runs `opencode session export` on dataDir (a run's
// XDG_DATA_HOME) and returns what the session says about compactions. It stops
// opencode after 15 seconds, and then waits at most waitDelay for its output to
// close. The export holds the whole conversation, so nothing of it goes into an
// error.
func ReadCompactions(ctx context.Context, dataDir, sessionID string) (Compaction, error) {
	if !sessionIDPattern.MatchString(sessionID) {
		return Compaction{}, errors.New("not an opencode session id")
	}
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	out, err := readSaved(ctx, dataDir, maxExportOutput, "session", "export", "--standalone", sessionID)
	if err != nil {
		return Compaction{}, err
	}
	return ParseCompactions(bytes.NewReader(out))
}

// ParseCompactions reads a session export, {"info": {...}, "messages": [...]}.
// Of each message it keeps only what Compaction holds.
func ParseCompactions(r io.Reader) (Compaction, error) {
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return Compaction{}, errors.New("opencode's session export is not a JSON object")
	}
	var c Compaction
	found := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return Compaction{}, exportError(err)
		}
		if key != "messages" {
			var skipped json.RawMessage
			if err := dec.Decode(&skipped); err != nil {
				return Compaction{}, exportError(err)
			}
			continue
		}
		found = true
		if t, err := dec.Token(); err != nil || t != json.Delim('[') {
			return Compaction{}, errors.New("opencode's session export has no list of messages")
		}
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return Compaction{}, exportError(err)
			}
			if err := c.addMessage(raw); err != nil {
				return Compaction{}, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return Compaction{}, exportError(err)
		}
	}
	if _, err := dec.Token(); err != nil {
		return Compaction{}, exportError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Compaction{}, errors.New("opencode's session export has more after the JSON object")
	}
	if !found {
		return Compaction{}, errors.New("opencode's session export has no messages")
	}
	return c, nil
}

// exportError is a decoding error without its text, which can quote the export.
func exportError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("opencode's session export is cut off")
	}
	return errors.New("opencode's session export is not valid JSON")
}

// addMessage adds one message of an export when it is a compaction.
func (c *Compaction) addMessage(raw json.RawMessage) error {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &kind); err != nil {
		return exportError(err)
	}
	if kind.Type != "compaction" {
		return nil
	}
	var m struct {
		Status string `json:"status"`
		// Tokens is missing when the provider refused the summary.
		Tokens statsTokens     `json:"tokens"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return exportError(err)
	}
	u, err := m.Tokens.usage()
	if err != nil {
		return fmt.Errorf("opencode's session export: %w", err)
	}
	c.Usage = c.Usage.Add(u)
	c.Failure = nil
	switch m.Status {
	case "completed":
		c.Count++
	case "failed":
		e := readError(m.Error)
		c.Failure = &e
	}
	return nil
}

// cancelled reports whether ctx was cancelled. A deadline that passed is not a
// cancel.
func cancelled(ctx context.Context) bool {
	err := ctx.Err()
	return err != nil && !errors.Is(err, context.DeadlineExceeded)
}

// readAttempt returns the compactions of an attempt that has ended. caller is
// the context Run got: a run that reached its deadline is still read, but a
// cancel of caller or opts.Stop (a signal) skips the read, or stops one that
// has started, because the result must go out soon. An attempt that named no
// session ran nothing.
func readAttempt(caller context.Context, opts Options, dataDir, sessionID string) Compaction {
	if sessionID == "" {
		return Compaction{}
	}
	ctx, stop := context.WithCancel(context.WithoutCancel(caller))
	defer stop()
	for _, c := range []context.Context{caller, opts.Stop} {
		if c == nil {
			continue
		}
		if cancelled(c) {
			return Compaction{Unread: true}
		}
		defer context.AfterFunc(c, func() {
			if cancelled(c) {
				stop()
			}
		})()
	}
	c, err := ReadCompactions(ctx, dataDir, sessionID)
	if err != nil {
		fmt.Fprintf(os.Stderr, opts.logPrefix()+"  Warning: could not check if the context was compacted: %s\n", redact.String(err.Error()))
		return Compaction{Unread: true}
	}
	return c
}
