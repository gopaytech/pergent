package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCall is one tool call the fake model asks opencode to make.
type fakeCall struct {
	Name string
	Args map[string]any
}

// fakeRequest is what the fake model saw in one chat completion request.
type fakeRequest struct {
	Tools       []string
	System      string
	ToolResults map[string]string // by tool-call ID
	Raw         string            // the whole request body
	Turn        int               // assistant messages with tool calls in it
	// MaxTokens is the request's max_tokens, else max_completion_tokens; 0
	// when it has neither.
	MaxTokens int
}

// fakeModel is a scripted OpenAI-compatible server for the real-opencode
// tests. Turn N (N = assistant messages with tool_calls already in the
// request) answers with turns[N] as tool calls; a turn past the end answers
// with an empty findings block. A request without tools (opencode's title
// agent) always gets plain text. A request for a compaction summary is
// answered with one, before any mode or script. opencode drops the summarized
// messages, so the turns count from 0 again after it: from then on only
// afterSummary makes tool calls.
type fakeModel struct {
	URL string

	t *testing.T
	// only, when set, limits the scripted turns to requests whose system
	// prompt contains it: any other run just answers.
	only string
	// next, when it has an entry for turn N, builds that turn's calls from the
	// request that asks for it (so from the results of the earlier turns).
	next map[int]func(fakeRequest) []fakeCall
	// hold, when it has a channel for turn N, keeps the reply to every request
	// of that turn (tools only, so not the title agent's) back until the
	// channel is closed or the request ends.
	hold map[int]chan struct{}
	// promptTokens is the prompt_tokens the reply of turn N reports; a turn
	// with no entry reports 100.
	promptTokens map[int]int
	// overflows is how many requests with tools, from turn 2 on, get the
	// "overflow" error before replies are normal again. Once the first one is
	// refused the turn no longer matters, as a summary restarts the count.
	overflows int
	// summaryStatus, when set, is the HTTP status every summary request gets:
	// 429 with the "quota" body, any other with the "error500" body.
	summaryStatus int
	// afterSummary, when set, builds the calls for a request with tools that
	// comes after summary number n (from 1). Nil gives the final answer.
	afterSummary func(n int, r fakeRequest) []fakeCall

	mu   sync.Mutex
	reqs []fakeRequest
	// lengthReplies counts the replies the "length" mode cut.
	lengthReplies int
	// summaries counts the summaries given, overflowed the requests refused
	// because of overflows.
	summaries, overflowed int
}

const fakeFinal = "Reviewed.\n\n```json\n{\"summary\":\"ok\",\"confidence\":5,\"confidence_reason\":\"small\",\"findings\":[]}\n```\n"

// The tokens a summary's reply reports, unlike those of any step, so a total
// shows whether the summary is in it.
const (
	fakeSummaryInput  = 7000
	fakeSummaryOutput = 300
)

// summaryMarker is in the text of the fake's summary number n.
func summaryMarker(n int) string { return fmt.Sprintf("SUMMARY-MARKER-%d", n) }

// fakeSummary is summary number n. opencode refuses a summary that has none of
// its template's headings.
func fakeSummary(n int) string {
	return "## Objective\n- Review the change. " + summaryMarker(n) + "\n\n## Requirements\n- (none)\n\n" +
		"## Work State\n### Completed\n- Read the files.\n\n### Active\n- (none)\n\n### Blocked\n- (none)\n\n" +
		"## Next Move\n1. Answer.\n\n## Relevant Files\n- (none)\n"
}

// The error bodies of the "error500", "overflow" and "quota" modes.
const (
	fakeError500Body = `{"error":{"message":"mock internal error","type":"server_error"}}`
	fakeOverflowBody = `{"error":{"message":"This model's maximum context length is 1000 tokens. However, your messages resulted in 5000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`
	fakeQuotaBody    = `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`
)

func writeFakeError(w http.ResponseWriter, status int, body string) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, body)
}

// newFakeModelFor is newFakeModel with turns served only to the run whose
// system prompt contains only. Other runs of the review get no tool calls.
func newFakeModelFor(t *testing.T, only string, turns [][]fakeCall) *fakeModel {
	t.Helper()
	m := newFakeModel(t, turns, "")
	m.only = only
	return m
}

// newFakeModel starts the server. mode is "", "error500", "overflow", "quota",
// "length" (every request with tools gets a text reply cut at the max output)
// or "hang" (never answers until the request's context ends).
func newFakeModel(t *testing.T, turns [][]fakeCall, mode string) *fakeModel {
	t.Helper()
	m := &fakeModel{t: t}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handle(w, r, turns, mode)
	}))
	t.Cleanup(srv.Close)
	// Runs first: a "hang" request would otherwise block srv.Close.
	t.Cleanup(srv.CloseClientConnections)
	m.URL = srv.URL
	return m
}

// Requests returns a copy of the recorded requests.
func (m *fakeModel) Requests() []fakeRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]fakeRequest(nil), m.reqs...)
}

// LengthReplies is how many replies the "length" mode has cut so far.
func (m *fakeModel) LengthReplies() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lengthReplies
}

// Summaries is how many summary requests got a summary so far.
func (m *fakeModel) Summaries() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.summaries
}

// refuseAsOverflow reports whether this request with tools is one of the
// overflows, and counts it.
func (m *fakeModel) refuseAsOverflow(turn int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.overflowed >= m.overflows || (turn < 2 && m.overflowed == 0) {
		return false
	}
	m.overflowed++
	return true
}

// Text of opencode's compaction prompts: for a first summary, and for one that
// updates an earlier summary.
const (
	firstSummaryPrompt  = "structured summary that will be given to another agent"
	updateSummaryPrompt = "Update the existing checkpoint"
)

// isSummaryRequest reports whether the last user message is opencode's
// compaction prompt.
func isSummaryRequest(messages []map[string]any) bool {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i]["role"] == "user" {
			text := fakeContentText(messages[i]["content"])
			return strings.Contains(text, firstSummaryPrompt) || strings.Contains(text, updateSummaryPrompt)
		}
	}
	return false
}

func fakeContentText(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, p := range v {
			if pm, ok := p.(map[string]any); ok {
				if s, ok := pm["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func (m *fakeModel) handle(w http.ResponseWriter, r *http.Request, turns [][]fakeCall, mode string) {
	if r.Method == http.MethodGet {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"fake-model","object":"model"}]}`)
		return
	}
	raw, err := io.ReadAll(r.Body)
	// A request opencode kills mid-flight (a timeout, a stop) arrives cut off:
	// that is not a fault of the fake.
	cutOff := errors.Is(err, context.Canceled) || errors.Is(err, io.ErrUnexpectedEOF) || r.Context().Err() != nil
	if err != nil && !cutOff {
		m.t.Errorf("fake model: reading a request body: %v", err)
	}
	if err != nil && cutOff {
		return
	}
	var req struct {
		Stream   bool             `json:"stream"`
		Tools    []map[string]any `json:"tools"`
		Messages []map[string]any `json:"messages"`

		MaxTokens           int `json:"max_tokens"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		if len(bytes.TrimSpace(raw)) == 0 && r.Context().Err() != nil {
			return
		}
		m.t.Errorf("fake model: request body is not JSON: %v", err)
	}

	rec := fakeRequest{ToolResults: map[string]string{}, Raw: string(raw)}
	var sys []string
	turn := 0
	for _, msg := range req.Messages {
		switch msg["role"] {
		case "system":
			sys = append(sys, fakeContentText(msg["content"]))
		case "tool":
			id, _ := msg["tool_call_id"].(string)
			rec.ToolResults[id] = fakeContentText(msg["content"])
		case "assistant":
			if tc, ok := msg["tool_calls"].([]any); ok && len(tc) > 0 {
				turn++
			}
		}
	}
	rec.System = strings.Join(sys, "\n")
	rec.Turn = turn
	rec.MaxTokens = req.MaxTokens
	if rec.MaxTokens == 0 {
		rec.MaxTokens = req.MaxCompletionTokens
	}
	for _, tl := range req.Tools {
		if fn, ok := tl["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				rec.Tools = append(rec.Tools, name)
			}
		}
	}
	m.mu.Lock()
	m.reqs = append(m.reqs, rec)
	m.mu.Unlock()

	summary := isSummaryRequest(req.Messages)
	if summary && m.summaryStatus != 0 {
		body := fakeError500Body
		if m.summaryStatus == http.StatusTooManyRequests {
			body = fakeQuotaBody
		}
		writeFakeError(w, m.summaryStatus, body)
		return
	}
	m.mu.Lock()
	if summary {
		m.summaries++
	}
	summaries := m.summaries
	m.mu.Unlock()

	if !summary {
		switch mode {
		case "error500":
			writeFakeError(w, 500, fakeError500Body)
			return
		case "overflow":
			writeFakeError(w, 400, fakeOverflowBody)
			return
		case "quota":
			writeFakeError(w, 429, fakeQuotaBody)
			return
		case "hang":
			<-r.Context().Done()
			return
		}
		if len(req.Tools) > 0 && m.refuseAsOverflow(turn) {
			writeFakeError(w, 400, fakeOverflowBody)
			return
		}
	}

	if ch := m.hold[turn]; ch != nil && len(req.Tools) > 0 && !summary {
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}
	}

	var calls []fakeCall
	scripted := len(req.Tools) > 0 && !summary && (m.only == "" || strings.Contains(rec.System, m.only))
	switch {
	case !scripted:
	case summaries > 0:
		if m.afterSummary != nil {
			calls = m.afterSummary(summaries, rec)
		}
	case m.next[turn] != nil:
		calls = m.next[turn](rec)
	case turn < len(turns):
		calls = turns[turn]
	}
	text, prompt, completion := fakeFinal, 100, 20
	if summary {
		text, prompt, completion = fakeSummary(summaries), fakeSummaryInput, fakeSummaryOutput
	} else if n, ok := m.promptTokens[turn]; ok && len(req.Tools) > 0 {
		prompt = n
	}
	// A provider's call IDs are unique in a session, so the ones after a
	// summary must not repeat those before it.
	callID := func(i int) string {
		if summaries > 0 {
			return fmt.Sprintf("call_s%d_%d_%d", summaries, turn, i)
		}
		return fmt.Sprintf("call_%d_%d", turn, i)
	}
	base := map[string]any{"id": "c1", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": "fake-model"}
	usage := map[string]any{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion}
	chunk := func(delta map[string]any, finish any, withUsage bool) map[string]any {
		c := map[string]any{}
		for k, v := range base {
			c[k] = v
		}
		c["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
		if withUsage {
			c["usage"] = usage
		}
		return c
	}
	toolCalls := func() []any {
		var out []any
		for i, c := range calls {
			a := c.Args
			if a == nil {
				a = map[string]any{}
			}
			args, _ := json.Marshal(a)
			out = append(out, map[string]any{"id": callID(i), "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": string(args)}})
		}
		return out
	}

	// "length": a request with tools gets a short text reply that ends cut at
	// the max output. The title agent (no tools) answers as usual.
	if mode == "length" && len(req.Tools) > 0 && !summary {
		m.mu.Lock()
		m.lengthReplies++
		m.mu.Unlock()
		if !req.Stream {
			body := map[string]any{"id": "c1", "object": "chat.completion", "created": time.Now().Unix(), "model": "fake-model",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "partial"}, "finish_reason": "length"}}, "usage": usage}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("cache-control", "no-cache")
		for _, c := range []map[string]any{
			chunk(map[string]any{"role": "assistant", "content": "partial"}, nil, false),
			chunk(map[string]any{}, "length", true),
		} {
			b, _ := json.Marshal(c)
			fmt.Fprintf(w, "data: %s\n\n", b)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		io.WriteString(w, "data: [DONE]\n\n")
		return
	}

	if !req.Stream {
		msg := map[string]any{"role": "assistant", "content": text}
		finish := "stop"
		if len(calls) > 0 {
			msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": toolCalls()}
			finish = "tool_calls"
		}
		body := map[string]any{"id": "c1", "object": "chat.completion", "created": time.Now().Unix(), "model": "fake-model",
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
		return
	}

	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	send := func(obj any) {
		b, _ := json.Marshal(obj)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if len(calls) > 0 {
		for i, tc := range toolCalls() {
			one := tc.(map[string]any)
			one["index"] = i
			send(chunk(map[string]any{"role": "assistant", "tool_calls": []any{one}}, nil, false))
		}
		send(chunk(map[string]any{}, "tool_calls", true))
	} else {
		send(chunk(map[string]any{"role": "assistant", "content": text}, nil, false))
		send(chunk(map[string]any{}, "stop", true))
	}
	io.WriteString(w, "data: [DONE]\n\n")
}

// requestsContain reports whether s is anywhere in the body of any request,
// whatever the role or part that carries it.
func requestsContain(reqs []fakeRequest, s string) bool {
	for _, r := range reqs {
		if strings.Contains(r.Raw, s) {
			return true
		}
	}
	return false
}
