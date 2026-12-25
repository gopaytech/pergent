package runner

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Status is how a skill run ended.
type Status string

const (
	// StatusCompleted means RunResult.Output holds the model's own final answer.
	StatusCompleted Status = "completed"
	// StatusFailed means there is no review; RunResult.Cause says why.
	StatusFailed Status = "failed"
)

// OutputLimitReason is why a run ends when the model's replies are cut at the
// max output again and again. pergent.sh shows it, so the words are a
// contract: change them only together with pergent.sh.
const OutputLimitReason = "the model's replies were cut at the max output: set Max output on the model entry"

// outputLimitType is opencode 2.3.2's error type when a reply is still cut
// after two output token limit continuations.
const outputLimitType = "output-limit"

// CauseKind identifies why a run failed.
type CauseKind string

const (
	CauseContextOverflow CauseKind = "context_overflow"
	CauseTimeout         CauseKind = "timeout"
	CauseOpencodeError   CauseKind = "opencode_error"
	CauseStepLimit       CauseKind = "step_limit"
	CauseExitError       CauseKind = "exit_error"
	CauseNoAnswer        CauseKind = "no_answer"
	CauseCancelled       CauseKind = "cancelled"
	// CauseWrongSession is a run asked to continue a session (Options.Session)
	// whose output named another one.
	CauseWrongSession CauseKind = "wrong_session"
)

// Cause is a failed run's reason, with the numbers pergent could observe.
// Fields that don't apply to Kind are zero.
type Cause struct {
	Kind CauseKind

	// Steps is the number of model steps the run started.
	Steps int
	// StepLimit is the agent's step limit (0 when pergent doesn't set it).
	StepLimit int
	// LastStepTokens is the context size reported by the last finished step.
	LastStepTokens int
	// ContextLimit is the context limit pergent configured (0 means opencode
	// used the model's own limit, which pergent doesn't know).
	ContextLimit int

	// Error event from opencode (opencode_error and context_overflow).
	ErrorName    string
	ErrorMessage string
	StatusCode   int
	// OtherErrors are further error events, as "Name: message".
	OtherErrors []string
	// ProviderClass sorts the error event (Classify; opencode_error only).
	// ProviderStatus is its HTTP status. The provider's body is never kept
	// here.
	ProviderClass  ProviderClass
	ProviderStatus int
	// Attempts is how many times the run was started (more than 1 when
	// transient provider errors were retried).
	Attempts int

	// Timeout details. Timeout is the run's own deadline; Budget is the
	// review's budget (0 when the run was not part of a review). Elapsed is
	// the review's elapsed time, or the run's when there is no review.
	Timeout        time.Duration
	Budget         time.Duration
	Elapsed        time.Duration
	LastTool       string
	LastToolTarget string

	// StopReason says, as a phrase, why the review was stopped (cancelled),
	// e.g. "the review was cancelled".
	StopReason string

	// Process exit details (exit_error).
	ExitCode    int
	ExitErr     string
	StderrLines []string

	// no_answer details. OutputUnread is set when the parse stopped at a line
	// over the limit, so the rest of the output was never read.
	// Compactions is how many times opencode compacted the context.
	OutputUnread bool
	FinishReason string
	EndedMidStep bool
	Compactions  int
}

// Message describes the cause in one or two sentences, suitable for the
// review comment and the CI log. It does not include StderrLines.
func (c Cause) Message() string {
	var msg string
	switch c.Kind {
	case CauseContextOverflow:
		if (EventError{Name: c.ErrorName}).compactionError() {
			return "The model's context was full, and opencode could not summarize it."
		}
		// The request that overflows fails before its step starts, so Steps
		// counts the steps that came before it.
		if c.LastStepTokens > 0 {
			msg = fmt.Sprintf("The model's context window overflowed after %s: the last completed step used %s tokens (limit: %s).",
				plural(c.Steps, "step"), FormatInt(c.LastStepTokens), c.contextLimitText())
		} else {
			msg = fmt.Sprintf("The model's context window overflowed on the first request: the skill prompt, diff and instructions alone exceed it (limit: %s).", c.contextLimitText())
		}
		if c.ErrorMessage != "" {
			msg += fmt.Sprintf(" %s: %s", c.ErrorName, ensurePeriod(c.ErrorMessage))
		}

	case CauseTimeout:
		var when string
		switch {
		case c.Steps == 0:
			when = "before the model's first step"
		case c.EndedMidStep:
			when = fmt.Sprintf("during step %d", c.Steps)
		default:
			when = fmt.Sprintf("waiting for the model after step %d", c.Steps)
		}
		limit := fmt.Sprintf("limit %s", roundDuration(c.Timeout))
		if c.Budget > 0 {
			limit = fmt.Sprintf("review budget %s", roundDuration(c.Budget))
		}
		msg = fmt.Sprintf("Timed out after %s (%s) %s", roundDuration(c.Elapsed), limit, when)
		if c.LastTool != "" {
			msg += fmt.Sprintf("; the last tool call was `%s`", c.LastTool)
			if c.LastToolTarget != "" {
				msg += fmt.Sprintf(" on `%s`", c.LastToolTarget)
			}
		}
		msg += "."

	case CauseOpencodeError:
		if c.OutputLimited() {
			return OutputLimitReason + "."
		}
		name := c.ErrorName
		if name == "" {
			name = "error"
		}
		if c.StatusCode != 0 {
			name += fmt.Sprintf(" (HTTP %d)", c.StatusCode)
		}
		if c.ErrorMessage == "" {
			msg = fmt.Sprintf("opencode reported %s.", name)
		} else {
			msg = fmt.Sprintf("opencode reported %s: %s", name, ensurePeriod(c.ErrorMessage))
		}
		for _, other := range c.OtherErrors {
			msg += fmt.Sprintf(" Then: %s", ensurePeriod(other))
		}
		if c.Attempts > 1 {
			msg += fmt.Sprintf(" Gave up after %d attempts.", c.Attempts)
		}

	case CauseStepLimit:
		msg = fmt.Sprintf("Reached the %d-step limit before the model finished the review (raise --max-turns to allow more steps).", c.StepLimit)

	case CauseCancelled:
		msg = fmt.Sprintf("Not finished: %s; opencode was stopped %s.", c.StopReason, c.atStep())

	case CauseExitError:
		if c.ExitCode > 0 {
			msg = fmt.Sprintf("opencode exited with code %d %s without producing a review.", c.ExitCode, c.atStep())
		} else {
			msg = fmt.Sprintf("opencode failed %s without producing a review: %s.", c.atStep(), c.ExitErr)
		}

	case CauseWrongSession:
		msg = fmt.Sprintf("opencode did not continue the session it was asked to continue, so it was stopped %s.", c.atStep())

	case CauseNoAnswer:
		switch {
		case c.OutputUnread:
			msg = fmt.Sprintf("opencode's output has a line over %d MB, which pergent does not read. It stopped reading after %s, so the rest of the run, including any review, was not seen.",
				maxOutputLine>>20, plural(c.Steps, "step"))
		case c.Compactions > 0:
			msg = fmt.Sprintf("opencode compacted the context %s, and the run ended before the model produced a review.",
				plural(c.Compactions, "time"))
		case c.FinishReason == "length":
			msg = fmt.Sprintf("The model's answer was cut off at its output token limit %s (finish reason: length).", c.atStep())
		case c.EndedMidStep:
			msg = fmt.Sprintf("opencode exited normally but its output ended in the middle of step %d, before the model produced a review.", c.Steps)
		case c.FinishReason != "":
			msg = fmt.Sprintf("opencode exited normally after %s, but the model did not produce a final answer (last step finished with reason %q).", plural(c.Steps, "step"), c.FinishReason)
		default:
			msg = fmt.Sprintf("opencode exited normally after %s, but the model did not produce a final answer.", plural(c.Steps, "step"))
		}
	default:
		msg = "The review failed for an unknown reason."
	}
	return msg
}

// OutputLimited reports whether opencode ended the run because the model's
// replies were cut at the max output.
func (c Cause) OutputLimited() bool {
	return c.Kind == CauseOpencodeError && c.ErrorName == outputLimitType
}

func (c Cause) atStep() string {
	if c.Steps == 0 {
		return "before the first model step finished"
	}
	return "at step " + fmt.Sprint(c.Steps)
}

func (c Cause) contextLimitText() string {
	if c.ContextLimit > 0 {
		return FormatInt(c.ContextLimit) + " tokens, set by --context-limit"
	}
	return "the model's context window as known to opencode"
}

// transientPattern matches error messages of transient provider failures:
// rate limits, overload, and connection failures. It is only consulted when
// the error carries no HTTP status. opencode's own "Unexpected server error"
// is deliberately not matched: it is not a provider failure.
var transientPattern = regexp.MustCompile(`(?i)rate.?limit|too many requests|overloaded|service unavailable|bad gateway|gateway timeout|temporarily unavailable|fetch failed|network error|socket hang up|connection (reset|refused|closed|lost)|econnreset|econnrefused|etimedout|enotfound|eai_again|upstream connect|unable to connect`)

// ProviderError reports whether the error came from the model provider
// (a type such as provider.internal), as opposed to opencode itself.
func (e EventError) ProviderError() bool {
	return strings.HasPrefix(e.Name, "provider.")
}

// Transient reports whether an opencode error event is a transient failure
// (HTTP 429, 5xx, connection errors) that a new attempt may get past.
func (e EventError) Transient() bool {
	// A cut reply costs the same tokens again, so it is never tried again.
	if e.Name == outputLimitType {
		return false
	}
	switch e.Name {
	case "provider.rate-limit", "provider.transport", "provider.internal", "provider.timeout":
		return true
	}
	if e.StatusCode == 429 || e.StatusCode >= 500 {
		return true
	}
	// Only an error that is not the provider's, and has no status, is judged
	// by its message (fetch failed, connection reset).
	if e.StatusCode == 0 && !e.ProviderError() {
		return transientPattern.MatchString(e.Message)
	}
	return false
}

// errorLabel is the error's type for display; an error with no type shows as
// "error".
func (e EventError) errorLabel() string {
	if e.Name == "" {
		return "error"
	}
	return e.Name
}

// errorText is the error's message, or "" when it has none.
func (e EventError) errorText() string {
	if strings.TrimSpace(e.Message) == "" {
		return ""
	}
	return e.Message
}

// describe is the error's type and message, or its type alone when it has
// no message.
func (e EventError) describe() string {
	if m := e.errorText(); m != "" {
		return e.errorLabel() + ": " + m
	}
	return e.errorLabel()
}

// attempt is one opencode process run.
type attempt struct {
	transcript Transcript
	timedOut   bool
	// cancelled, when set, says why the caller's context ended (not a
	// deadline) while the process ran, as a phrase.
	cancelled string
	// exitCode is the process exit code; -1 when killed by a signal.
	exitCode int
	// runErr is the error from starting or waiting on the process, nil on a
	// clean exit.
	runErr      error
	stderrLines []string
	// wrongSession is set when the output named another session than
	// Options.Session.
	wrongSession bool
	// ended is when the process ended, before the session was read.
	ended time.Time
	// compaction is what the session says about compactions, when
	// Options.Compaction asks for it.
	compaction Compaction
}

// rootError is the error that best explains why the attempt failed, or nil.
// When a summary fails while opencode recovers from an overflow, opencode
// reports the overflow only, so the summary's own error comes from the session.
func (a attempt) rootError() *EventError {
	e := a.transcript.RootError()
	if f := a.compaction.Failure; e != nil && e.contextFull() && f != nil && f.Name != unreadableError {
		return f
	}
	return e
}

// classify turns one attempt into a result. elapsed is the time since the
// review began (opts.ReviewStart), or since the run began outside a review.
func classify(a attempt, opts Options, elapsed time.Duration) (Status, *Cause) {
	t := a.transcript
	base := Cause{
		Steps:          t.Steps,
		StepLimit:      opts.StepLimit,
		LastStepTokens: t.LastStepTokens,
		ContextLimit:   opts.ContextLimit,
	}

	// opencode started another session than the one to continue: what it
	// did there is not the run that was asked for, answer or not.
	if a.wrongSession {
		c := base
		c.Kind = CauseWrongSession
		return StatusFailed, &c
	}

	// The review was stopped, so opencode was killed: that is the cause, not
	// the kill's "signal: killed" nor an abort opencode may report. An answer
	// that arrived with a clean exit is still a finished review.
	if a.cancelled != "" && (t.Answer == "" || a.runErr != nil) {
		c := base
		c.Kind = CauseCancelled
		c.StopReason = a.cancelled
		return StatusFailed, &c
	}

	// opencode reports provider and session failures as error events and then
	// exits 1. They take precedence: the process exit adds nothing.
	if e := a.rootError(); e != nil {
		c := base
		c.ErrorName = e.errorLabel()
		c.ErrorMessage = e.errorText()
		c.StatusCode = e.StatusCode
		c.Kind = CauseOpencodeError
		if e.contextFull() {
			c.Kind = CauseContextOverflow
		} else {
			// A stop on a fallback-class error (runAttempt) does not end the
			// caller's context, so it lands here, never as cancelled.
			c.ProviderClass = Classify(*e)
			c.ProviderStatus = e.StatusCode
		}
		for _, other := range t.Errors {
			if other != *e && other != *t.RootError() {
				c.OtherErrors = append(c.OtherErrors, other.describe())
			}
		}
		return StatusFailed, &c
	}

	// On the last allowed step opencode tells the model to stop and summarise
	// what it did so far, so an answer from that step is not a finished review.
	if opts.StepLimit > 0 && t.Steps >= opts.StepLimit {
		c := base
		c.Kind = CauseStepLimit
		return StatusFailed, &c
	}

	// The parse stopped at a line over the limit while the output went on, so
	// what was read says nothing about how the run ended.
	if t.ReadErr != "" {
		c := base
		c.Kind = CauseNoAnswer
		c.OutputUnread = true
		return StatusFailed, &c
	}

	// A final answer ends opencode's loop, so it is complete even if the
	// deadline hit while opencode was shutting down.
	if t.Answer != "" && (a.runErr == nil || a.timedOut) {
		return StatusCompleted, nil
	}

	if a.timedOut {
		c := base
		c.Kind = CauseTimeout
		c.Timeout = opts.Timeout
		c.Budget = opts.Budget
		c.Elapsed = elapsed
		c.LastTool = t.LastTool
		c.LastToolTarget = t.LastToolTarget
		c.EndedMidStep = t.InStep
		return StatusFailed, &c
	}

	if a.runErr != nil {
		c := base
		c.Kind = CauseExitError
		c.ExitCode = a.exitCode
		c.ExitErr = a.runErr.Error()
		c.StderrLines = a.stderrLines
		return StatusFailed, &c
	}

	c := base
	c.Kind = CauseNoAnswer
	c.FinishReason = t.LastFinishReason
	c.EndedMidStep = t.InStep
	c.Compactions = a.compaction.Count
	return StatusFailed, &c
}

func ensurePeriod(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(no message)"
	}
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// FormatInt renders 96210 as "96,210".
func FormatInt(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + FormatInt(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func roundDuration(d time.Duration) time.Duration {
	return d.Round(time.Second)
}
