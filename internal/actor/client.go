// Package actor is the HTTP client for "pergent actor-run": it fetches the
// run bundle and downloads, and reports step status back to the server.
package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Steps and the exit code used when setup fails.
const (
	StepBundle   = "bundle"
	StepCheckout = "checkout"
	StepExit     = "exit"
	ExitSetup    = 70
)

const (
	requestTimeout  = 30 * time.Second
	bundleRetryWait = 2 * time.Second
	bundleMaxWait   = 60 * time.Second
	// downloadTries is the number of tries for one download, the first included.
	downloadTries = 3
)

// noneHeader and noneValue mark a 404 that means "this result does not exist".
const (
	noneHeader = "Pergent-Result"
	noneValue  = "none"
)

// ErrNoResult is returned by Download for a 404 with the header
// "Pergent-Result: none". The caller writes no file and goes on.
var ErrNoResult = errors.New("download: server has no result for this path")

// downloadDelays are the waits before the 2nd and the 3rd try of a download.
var downloadDelays = []time.Duration{1 * time.Second, 2 * time.Second}

// transientError marks a failure that is worth another try.
type transientError struct{ error }

// maxBody is the largest response body the client reads.
var maxBody int64 = 64 << 20

// statusDelays are the waits before each retry of PostStatus.
var statusDelays = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

// Bundle is what the server hands the actor at start.
type Bundle struct {
	Version   int               `json:"version"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Files     []File            `json:"files"`
	Downloads []Download        `json:"downloads"`
	Checkout  *Checkout         `json:"checkout"`
}

// File is written to disk by the actor. Data is base64 on the wire.
type File struct {
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
	Data []byte `json:"data"`
}

// Download is a server path to fetch and store at Path.
type Download struct {
	URL  string `json:"url"`
	Path string `json:"path"`
	// Optional means a failed download is logged and skipped, not fatal.
	Optional bool `json:"optional"`
}

// Checkout is the script that prepares the work tree.
type Checkout struct {
	Script string            `json:"script"`
	Env    map[string]string `json:"env"`
	Dir    string            `json:"dir"`
}

// Status is one step report posted to the server.
type Status struct {
	Step     string `json:"step"`
	ExitCode int    `json:"exit_code"`
	LogTail  string `json:"log_tail"`
}

// Client talks to the server for one named actor. A nil HTTP is a client that
// never follows redirects. A nil Sleep is time.Sleep. Every wait goes through
// Sleep so callers can inject a recorder.
type Client struct {
	BaseURL, Name, Token string
	HTTP                 *http.Client
	Sleep                func(time.Duration)
}

// noRedirect never follows redirects: a followed redirect would send the token
// to another host.
var noRedirect = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return noRedirect
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (c *Client) endpoint(suffix string) string {
	return strings.TrimRight(c.BaseURL, "/") + "/actors/" + url.PathEscape(c.Name) + suffix
}

// do makes one request and returns the status, the response headers and the
// body. The error never holds the token or the request URL. A network error
// or a failed body read is a transientError.
func (c *Client) do(ctx context.Context, method, target string, body []byte) (int, http.Header, []byte, error) {
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(rctx, method, target, rd)
	if err != nil {
		return 0, nil, nil, errors.New("invalid request URL")
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, nil, transientError{fmt.Errorf("request failed: %s", scrub(err, c.Token))}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, nil, transientError{fmt.Errorf("read response: %s", scrub(err, c.Token))}
	}
	if int64(len(data)) > maxBody {
		return 0, nil, nil, errors.New("response over 64 MiB")
	}
	return resp.StatusCode, resp.Header, data, nil
}

// retryable reports whether a failed request is worth another try: a network
// error, a failed body read, 429 or 5xx.
func retryable(code int, err error) bool {
	if err != nil {
		return errors.As(err, new(transientError))
	}
	return code == http.StatusTooManyRequests || code >= 500
}

// Bundle fetches the run bundle. A 409 means the bundle is not ready, so it is
// retried every 2 s until 60 s of waiting have passed. A network error, 429 or
// 5xx is tried 3 times in all, with the waits of a download, counted apart from
// the 409 wait. Any other non-200 fails at once.
func (c *Client) Bundle(ctx context.Context) (Bundle, error) {
	var waited time.Duration
	failures := 0
	for {
		code, _, data, err := c.do(ctx, http.MethodGet, c.endpoint("/bundle"), nil)
		if retryable(code, err) {
			if err == nil {
				err = fmt.Errorf("bundle: server replied %d", code)
			}
			if failures >= downloadTries-1 || ctx.Err() != nil {
				return Bundle{}, err
			}
			c.sleep(downloadDelays[failures])
			failures++
			continue
		}
		if err != nil {
			return Bundle{}, err
		}
		switch {
		case code == http.StatusOK:
			var b Bundle
			if err := json.Unmarshal(data, &b); err != nil {
				return Bundle{}, errors.New("bundle: invalid JSON")
			}
			if b.Version != 1 {
				return Bundle{}, fmt.Errorf("bundle: unsupported version %d", b.Version)
			}
			return b, nil
		case code == http.StatusConflict:
			if waited >= bundleMaxWait {
				return Bundle{}, fmt.Errorf("bundle: not ready after %s", bundleMaxWait)
			}
			if err := ctx.Err(); err != nil {
				return Bundle{}, err
			}
			c.sleep(bundleRetryWait)
			waited += bundleRetryWait
		default:
			return Bundle{}, fmt.Errorf("bundle: server replied %d", code)
		}
	}
}

// downloadURL resolves d.URL against BaseURL. It accepts a path starting with
// a single "/" or an absolute http(s) URL with the same scheme and host (with
// port) as BaseURL. Anything else is refused so the token never leaves the
// server origin.
func (c *Client) downloadURL(raw string) (string, error) {
	base, err := url.Parse(c.BaseURL)
	if err != nil || base.Host == "" {
		return "", errors.New("download: invalid base URL")
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return strings.TrimRight(c.BaseURL, "/") + raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") ||
		!strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return "", errors.New("download: URL is not on the server origin")
	}
	return u.String(), nil
}

// Download fetches one bundle download from the server origin. It tries up to
// 3 times in all on a network error, 429 or 5xx, and waits through Sleep. A 404
// with the header "Pergent-Result: none" returns ErrNoResult. Any other
// failure returns an error that holds no token and no URL.
func (c *Client) Download(ctx context.Context, d Download) ([]byte, error) {
	target, err := c.downloadURL(d.URL)
	if err != nil {
		return nil, err
	}
	var last error
	for attempt := 0; attempt < downloadTries; attempt++ {
		if attempt > 0 {
			if ctx.Err() != nil {
				return nil, last
			}
			c.sleep(downloadDelays[attempt-1])
		}
		code, hdr, data, err := c.do(ctx, http.MethodGet, target, nil)
		if err != nil {
			last = err
			if errors.As(err, new(transientError)) {
				continue
			}
			return nil, err
		}
		switch {
		case code == http.StatusOK:
			// An empty file is a lost result, never a pass.
			if len(data) == 0 {
				return nil, errors.New("download: the server sent an empty file")
			}
			return data, nil
		case code == http.StatusNotFound && hdr.Get(noneHeader) == noneValue:
			return nil, ErrNoResult
		case code == http.StatusTooManyRequests || code >= 500:
			last = fmt.Errorf("download: server replied %d", code)
		default:
			return nil, fmt.Errorf("download: server replied %d", code)
		}
	}
	return nil, last
}

// PostStatus reports a step and returns how many seconds the server asks the
// actor to wait before it exits. It retries 429, 5xx and network errors after
// 2 s, 4 s and 8 s.
func (c *Client) PostStatus(ctx context.Context, s Status) (waitSeconds int, err error) {
	body, err := json.Marshal(s)
	if err != nil {
		return 0, err
	}
	var last error
	for attempt := 0; ; attempt++ {
		retry, wait, err := c.postOnce(ctx, body)
		if err == nil {
			return wait, nil
		}
		last = err
		if !retry || attempt >= len(statusDelays) || ctx.Err() != nil {
			return 0, last
		}
		c.sleep(statusDelays[attempt])
	}
}

func (c *Client) postOnce(ctx context.Context, body []byte) (retry bool, wait int, err error) {
	code, _, data, err := c.do(ctx, http.MethodPost, c.endpoint("/status"), body)
	if err != nil {
		return true, 0, err
	}
	switch {
	case code >= 200 && code < 300:
		var r struct {
			WaitSeconds int `json:"wait_seconds"`
		}
		if len(bytes.TrimSpace(data)) > 0 {
			if err := json.Unmarshal(data, &r); err != nil {
				return false, 0, errors.New("status: invalid JSON reply")
			}
		}
		return false, r.WaitSeconds, nil
	case code == http.StatusTooManyRequests || code >= 500:
		return true, 0, fmt.Errorf("status: server replied %d", code)
	default:
		return false, 0, fmt.Errorf("status: server replied %d", code)
	}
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
