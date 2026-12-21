package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/gopaytech/pergent/internal/redact"
)

// progressWriter parses NDJSON from opencode stdout and writes formatted
// progress lines to stderr, while also buffering raw bytes for later parsing.
type progressWriter struct {
	buf  *bytes.Buffer
	step int
	w    io.Writer
	// onStep, if set, is called with the step number at each step_start.
	onStep func(step int)
	// onError, if set, is called with each error event.
	onError func(e EventError)
	// onSession, if set, is called with each event's session ID.
	onSession func(id string)
	// onUsage, if set, is called after each step_finish that reports tokens,
	// with the running total of the attempt.
	onUsage func(total Usage)
	usage   Usage
	// prefix is written before every progress line; empty for none.
	prefix string
	// partial holds a line split across writes.
	partial []byte
}

func (pw *progressWriter) Write(p []byte) (n int, err error) {
	pw.buf.Write(p)

	data := append(pw.partial, p...)
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		pw.partial = data
		return len(p), nil
	}
	pw.partial = append([]byte(nil), data[end+1:]...)

	// Lines are split here, not scanned: a line over the parser's limit must
	// not hide the steps after it, or the step limit stops being enforced.
	for _, line := range bytes.Split(data[:end+1], []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var event openCodeEvent
		if err := json.Unmarshal(line, &event); err != nil {
			continue
		}
		pw.formatEvent(event)
	}

	return len(p), nil
}

func (pw *progressWriter) formatEvent(event openCodeEvent) {
	if pw.onSession != nil {
		pw.onSession(event.SessionID)
	}
	switch event.Type {
	case "step_start":
		pw.step++
		pw.printf("  Step %d: starting...\n", pw.step)
		if pw.onStep != nil {
			pw.onStep(pw.step)
		}
	case "step_finish":
		if event.Part != nil && event.Part.Tokens != nil && pw.onUsage != nil {
			t := event.Part.Tokens
			pw.usage = pw.usage.Add(Usage{Input: t.Input, Output: t.Output, Reasoning: t.Reasoning, CacheRead: t.Cache.Read, CacheWrite: t.Cache.Write})
			pw.onUsage(pw.usage)
		}
		if event.Part != nil && event.Part.Tokens != nil {
			pw.printf("  Step %d: done (%d tokens)\n", pw.step, event.Part.Tokens.Output)
		} else {
			pw.printf("  Step %d: done\n", pw.step)
		}
	case "tool_use":
		if event.Part != nil {
			tool := event.Part.Tool
			status := ""
			if event.Part.State != nil {
				status = event.Part.State.Status
			}
			if status == "error" && event.Part.State != nil {
				pw.printf("  Step %d: tool %s (error: %s)\n", pw.step, tool, truncate(redact.String(event.Part.State.Error), 80))
			} else {
				pw.printf("  Step %d: tool %s\n", pw.step, tool)
			}
		}
	case "text":
		if event.Part != nil && event.Part.Type == "text" {
			if event.Part.Synthetic {
				pw.printf("  Step %d: opencode added its own message (%s)\n", pw.step, truncate(redact.String(event.Part.Text), 80))
			} else {
				pw.printf("  Step %d: generating text...\n", pw.step)
			}
		}
	case "error":
		e := readError(event.Error)
		msg := e.Name
		if msg == "" {
			msg = "error"
		}
		if e.Message != "" {
			// Redact before cutting, so a key across the cut can't print in part.
			msg = truncate(redact.String(e.Message), 120)
		}
		pw.printf("  Error: %s\n", redact.String(msg))
		if pw.onError != nil {
			pw.onError(e)
		}
	}
}

// printf writes one progress line, behind the prefix when there is one.
func (pw *progressWriter) printf(format string, args ...any) {
	fmt.Fprintf(pw.w, pw.prefix+format, args...)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
