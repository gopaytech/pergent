package main

import (
	"context"
	"log"
	"net/http"

	"github.com/gopaytech/pergent/internal/jsonschema"
	"github.com/gopaytech/pergent/internal/redact"
	"github.com/gopaytech/pergent/internal/result"
	"github.com/gopaytech/pergent/internal/scan"
)

// scanUpdater posts the findings of a scan that still runs, and keeps the
// last valid version of the report for the final envelope. tick and stop are
// for the scan's own goroutine. One check at a time runs beside it.
type scanUpdater struct {
	ctx    context.Context
	cancel context.CancelFunc
	logger *log.Logger
	target result.Target
	// base is what every update says about the scan. A check adds the
	// version it sends and the usage.
	base   scan.EndInput
	schema *jsonschema.Schema
	outDir string

	// checking is closed when the last check ended, nil before the first.
	checking chan struct{}

	// Only the check under way uses the fields below, and stop after it.

	// read is the digest of the last version read, and done the digest of the
	// last one that needs no more posts.
	read, done string
	// kept is the last valid version.
	kept *scan.Snapshot
	// off is set when the server takes no more updates.
	off bool
	// warned has the codes that were logged, 0 for no answer.
	warned map[int]bool
	// invalidLogged is set once a file that is not valid was logged.
	invalidLogged bool
}

// newScanUpdater returns the updater of one scan. ctx is the scan's own: a
// signal stops the updates.
func newScanUpdater(ctx context.Context, logger *log.Logger, target result.Target, base scan.EndInput,
	schema *jsonschema.Schema, outDir string) *scanUpdater {
	base.Stop = scan.StopRunning
	u := &scanUpdater{logger: logger, target: target, base: base, schema: schema, outDir: outDir, warned: map[int]bool{}}
	u.ctx, u.cancel = context.WithCancel(ctx)
	return u
}

// tick starts a check in the background, unless one is under way.
func (u *scanUpdater) tick(usage scan.Usage) {
	if u == nil || u.ctx.Err() != nil {
		return
	}
	if u.checking != nil {
		select {
		case <-u.checking:
		default:
			return // checks never overlap
		}
	}
	ended := make(chan struct{})
	u.checking = ended
	go func() {
		defer close(ended)
		u.check(usage)
	}()
}

// stop cancels a post under way, waits for the check to end and returns the
// last valid version, nil when there was none. No check starts after it. It
// may be called more than once.
func (u *scanUpdater) stop() *scan.Snapshot {
	if u == nil {
		return nil
	}
	u.cancel()
	if u.checking != nil {
		<-u.checking
	}
	return u.kept
}

// check reads the report when it changed, and posts it when it is valid and
// not done. The next tick looks again at a report that is missing or that
// changed during the read.
func (u *scanUpdater) check(usage scan.Usage) {
	digest, ok := scan.ReportDigest(u.base.Manifest, u.outDir)
	if !ok {
		return
	}
	if digest != u.read {
		s, ok := scan.ReadSnapshot(u.base.Manifest, u.schema, u.outDir)
		if !ok {
			return
		}
		u.read = s.Digest
		if s.Out.Valid {
			u.kept = &s
		} else if !u.invalidLogged {
			u.invalidLogged = true
			u.logger.Printf("scan: %s is not valid yet, so no update was sent", scan.ReportFile(u.base.Manifest))
		}
	}
	valid := u.kept != nil && u.kept.Digest == u.read
	if !valid || u.read == u.done || u.off {
		return
	}
	// An ended scan sends nothing, so do not build the envelope. stop waits here.
	if u.ctx.Err() != nil {
		return
	}
	u.post(usage)
}

// post sends the kept version once and acts on the answer. It never retries:
// the next tick does.
func (u *scanUpdater) post(usage scan.Usage) {
	in := u.base
	in.Out, in.State, in.Usage = u.kept.Out, u.kept.State, usage
	body, env := scan.Build(in)
	if env.Status != "partial" {
		// Build could not use this version, and will not the next time.
		u.done = u.read
		return
	}
	code, err := result.Post(u.ctx, body, u.target)
	switch {
	case err == nil:
		u.done = u.read
		u.logger.Printf("scan: sent an update with %d findings", len(env.SARIF.Runs[0].Results))
	case code == 0 && u.ctx.Err() != nil:
		// The end of the scan cancelled the post. That is not a failure.
	case code == http.StatusUnauthorized, code == http.StatusNotFound,
		code == http.StatusMethodNotAllowed, code == http.StatusConflict:
		u.off = true
		u.logger.Printf("scan: no more updates: the server replied %d", code)
	case code == http.StatusRequestEntityTooLarge, code == http.StatusUnprocessableEntity:
		u.done = u.read
		u.warn(code, "an update was refused", err)
	default:
		u.warn(code, "an update was not sent", err)
	}
}

// warn logs a failed post, once per code in a scan. code is 0 for no answer.
func (u *scanUpdater) warn(code int, what string, err error) {
	if u.warned[code] {
		return
	}
	u.warned[code] = true
	u.logger.Printf("warning: %s: %s", what, redact.String(err.Error()))
}
