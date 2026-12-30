package result

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Retry timing for HTTP delivery. Package vars so tests can shrink them.
var (
	// firstRetryDelay is the wait before the first retry in normal mode. Each
	// later wait doubles, up to maxRetryDelay.
	firstRetryDelay = 2 * time.Second
	// maxRetryDelay is the longest wait between two tries in normal mode.
	maxRetryDelay = 30 * time.Second
	// retryWindow is how long normal mode keeps trying: no new try starts
	// once it has passed since the first try. It covers a restart of the
	// receiver.
	retryWindow = 5 * time.Minute
	// shortRetryDelay is the single retry wait in short mode (after SIGTERM).
	shortRetryDelay = time.Second
	// ShortDeadline bounds the whole HTTP delivery in short mode, and is how
	// long the agent lets any delivery run once a signal arrives.
	ShortDeadline = 20 * time.Second
	// requestTimeout bounds one HTTP request so a hung server cannot block.
	requestTimeout = 30 * time.Second
)

// retryDelay is the wait before retry n (from 0) in normal mode:
// firstRetryDelay doubled n times, at most maxRetryDelay.
func retryDelay(n int) time.Duration {
	d := firstRetryDelay
	for i := 0; i < n && d < maxRetryDelay; i++ {
		d *= 2
	}
	return min(d, maxRetryDelay)
}

// client never follows redirects: a followed 301/302/303 turns the POST into a
// bodiless GET, and a 2xx on that GET would look like a delivery.
var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Target says where to send the encoded result. Path is a file, or "-" for
// stdout. URL is empty when HTTP delivery is unused.
type Target struct {
	Path  string
	URL   string
	Token string
}

// Deliver sends data to every configured target and returns a combined error
// naming each target that failed. A failing target does not stop the others.
// HTTP retries a transient failure for up to retryWindow (5 minutes). With
// short set (after SIGTERM) HTTP uses one retry and a 20s overall limit.
func Deliver(ctx context.Context, data []byte, t Target, stdout io.Writer, short bool) error {
	var errs []error
	if t.Path == "-" {
		if _, err := stdout.Write(data); err != nil {
			errs = append(errs, fmt.Errorf("stdout: %w", err))
		}
	} else if t.Path != "" {
		if err := writeFile(t.Path, data); err != nil {
			errs = append(errs, fmt.Errorf("file: %w", err))
		}
	}
	if t.URL != "" {
		if err := postResult(ctx, data, t, short); err != nil {
			errs = append(errs, fmt.Errorf("http: %w", err))
		}
	}
	return errors.Join(errs...)
}

// writeFile writes to <path>.tmp and renames it over path, so a reader never
// sees a partial file.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func postResult(ctx context.Context, data []byte, t Target, short bool) error {
	if short {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ShortDeadline)
		defer cancel()
	}

	start := time.Now()
	var last error
	for attempt := 0; ; attempt++ {
		retry, err := postOnce(ctx, data, t)
		if err == nil {
			return nil
		}
		last = err
		if !retry {
			return last
		}
		var wait time.Duration
		if short {
			if attempt >= 1 {
				return last
			}
			wait = shortRetryDelay
		} else {
			elapsed := time.Since(start)
			if elapsed >= retryWindow {
				return fmt.Errorf("%w (gave up after %s)", last, retryWindow)
			}
			wait = min(retryDelay(attempt), retryWindow-elapsed)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (gave up retrying: %s)", last, ctx.Err())
		case <-timer.C:
		}
	}
}

// errInvalidURL is Post's error for a URL no request can be made for.
var errInvalidURL = errors.New("invalid result URL")

// postOnce makes one request. retry reports whether a failure is transient.
func postOnce(ctx context.Context, data []byte, t Target) (retry bool, err error) {
	code, err := Post(ctx, data, t)
	switch {
	case err == nil:
		return false, nil
	case code == http.StatusConflict:
		// The endpoint already has this result; that is delivered.
		return false, nil
	case errors.Is(err, errInvalidURL):
		return false, err
	default:
		return code == 0 || code == http.StatusTooManyRequests || code >= 500, err
	}
}

// Post makes one request: no retry, no redirect, at most requestTimeout. code
// is 0 when there was no answer. Any answer but a 2xx is an error. The error
// never holds the URL or the token.
func Post(ctx context.Context, data []byte, t Target) (code int, err error) {
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, http.MethodPost, t.URL, bytes.NewReader(data))
	if err != nil {
		return 0, errInvalidURL
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t.Token)

	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("request failed: %s", scrub(err, t.Token))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	if code = resp.StatusCode; code < 200 || code >= 300 {
		return code, fmt.Errorf("server replied %d", code)
	}
	return code, nil
}

// scrub returns the error text without the request URL and without the token.
func scrub(err error, token string) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	msg := err.Error()
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return msg
}
