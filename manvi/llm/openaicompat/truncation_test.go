package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// serveBodies answers each attempt with the next body (the last repeats) and
// counts attempts.
func serveBodies(t *testing.T, bodies ...string) (string, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := int(attempts.Add(1)) - 1
		if n >= len(bodies) {
			n = len(bodies) - 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, bodies[n])
	}))
	t.Cleanup(server.Close)
	return server.URL, &attempts
}

func adapterAt(url string, tune func(*Options)) *Adapter {
	opts := Options{
		Name:     "test-provider",
		BaseURL:  url,
		Validate: func(llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	}
	if tune != nil {
		tune(&opts)
	}
	a := New(opts)
	a.client.Retry.BaseDelay = 0
	return a
}

func offered(names ...string) []llm.ToolSchema {
	var out []llm.ToolSchema
	for _, n := range names {
		out = append(out, llm.ToolSchema{Name: n, InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	return out
}

// settleRequest runs a request to its end and returns the response or the first error.
func settleRequest(t *testing.T, a *Adapter, req llm.Request) (llm.Response, error) {
	t.Helper()
	stream, err := a.Stream(context.Background(), req)
	if err != nil {
		return llm.Response{}, err
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return llm.Response{}, err
		}
	}
	return stream.Response()
}

// settle runs a request to its end and returns the response or the first error.
func settle(t *testing.T, a *Adapter, tools []llm.ToolSchema) (llm.Response, error) {
	t.Helper()
	return settleRequest(t, a, llm.Request{Model: "m", Tools: tools})
}

const callStart = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"bash"}}]}}]}` + "\n\n"

// TestTruncatedStreamDoesNotDispatchAnArgumentlessCall: EOF with neither a
// finish_reason nor [DONE] was promoted to tool_use with bash({}).
func TestTruncatedStreamDoesNotDispatchAnArgumentlessCall(t *testing.T) {
	for name, body := range map[string]string{
		"no arguments": callStart,
		"cut arguments": callStart +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"rm "}}]}}]}` + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := serveBodies(t, body)
			resp, err := settle(t, adapterAt(url, nil), offered("bash"))
			if err == nil {
				t.Fatalf("truncated stream dispatched %d call(s), stop=%s", len(resp.Message.ToolCalls()), resp.StopReason)
			}
			var te *transport.Error
			if !errors.As(err, &te) || !te.Retryable() {
				t.Fatalf("err = %#v, want a retryable transport error", err)
			}
		})
	}
}

// TestTruncatedTextStreamIsNotASuccess: half an answer is not an answer.
func TestTruncatedTextStreamIsNotASuccess(t *testing.T) {
	url, _ := serveBodies(t, `data: {"choices":[{"delta":{"content":"The fix is to"}}]}`+"\n\n")
	if resp, err := settle(t, adapterAt(url, nil), nil); err == nil {
		t.Fatalf("settled as success: text=%q stop=%s", resp.Message.Text(), resp.StopReason)
	}
}

// TestAFinishReasonWithoutDoneIsAFinishedStream: several local servers send a
// finish_reason and close without [DONE]; that is the wire saying it stopped.
func TestAFinishReasonWithoutDoneIsAFinishedStream(t *testing.T) {
	url, _ := serveBodies(t, `data: {"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\n")
	resp, err := settle(t, adapterAt(url, nil), nil)
	if err != nil || resp.Message.Text() != "hi" {
		t.Fatalf("resp=%q err=%v", resp.Message.Text(), err)
	}
}

// TestDoneWithoutTrailingBlankLineIsACleanEnd: the [DONE] frame terminated by
// EOF rather than a blank line was handed to the JSON decoder.
func TestDoneWithoutTrailingBlankLineIsACleanEnd(t *testing.T) {
	for name, tail := range map[string]string{"newline": "data: [DONE]\n", "no newline": "data: [DONE]"} {
		t.Run(name, func(t *testing.T) {
			url, _ := serveBodies(t, `data: {"choices":[{"delta":{"content":"hi"}}]}`+"\n\n"+tail)
			resp, err := settle(t, adapterAt(url, nil), nil)
			if err != nil || resp.Message.Text() != "hi" {
				t.Fatalf("resp=%q err=%v", resp.Message.Text(), err)
			}
		})
	}
}

// TestATruncatedStreamReportsTheUsageItReceived: the budget settles a cut-short
// attempt at the prompt usage received, so it has to be reachable.
func TestATruncatedStreamReportsTheUsageItReceived(t *testing.T) {
	url, _ := serveBodies(t,
		`data: {"choices":[{"delta":{"content":"The"}}],"usage":{"prompt_tokens":77,"completion_tokens":1}}`+"\n\n")
	stream, err := adapterAt(url, nil).Stream(context.Background(), llm.Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); err != nil {
			break
		}
	}
	reporter, ok := stream.(interface{ UsageSoFar() (llm.Usage, bool) })
	if !ok {
		t.Fatal("stream cannot report usage so far")
	}
	if u, ok := reporter.UsageSoFar(); !ok || u.InputTokens != 77 {
		t.Fatalf("UsageSoFar = %+v, %v", u, ok)
	}
}

const wireError503 = `data: {"error":{"message":"The server had an error","type":"server_error"}}` + "\n\n"
const okBody = `data: {"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"

// TestErrorChunkBeforeContentIsRetried: a transient error chunk that is the
// first thing on the wire is the in-stream form of a 5xx.
func TestErrorChunkBeforeContentIsRetried(t *testing.T) {
	url, attempts := serveBodies(t, wireError503, okBody)
	resp, err := settle(t, adapterAt(url, nil), nil)
	if err != nil || resp.Message.Text() != "hello" {
		t.Fatalf("resp=%q err=%v", resp.Message.Text(), err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

// TestRoleOnlyOpeningFrameDoesNotHideAnError: most servers open with an empty
// role delta before anything else.
func TestRoleOnlyOpeningFrameDoesNotHideAnError(t *testing.T) {
	opening := `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n"
	url, attempts := serveBodies(t, opening+wireError503, okBody)
	if _, err := settle(t, adapterAt(url, nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

// TestPermanentErrorChunkIsNotRetried: a bare string, or a type that is not a
// service condition, fails closed after one attempt.
func TestPermanentErrorChunkIsNotRetried(t *testing.T) {
	for name, frame := range map[string]string{
		"bare string":     `data: {"error":"context length exceeded"}`,
		"invalid_request": `data: {"error":{"message":"bad","type":"invalid_request_error"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			url, attempts := serveBodies(t, frame+"\n\n", okBody)
			if _, err := settle(t, adapterAt(url, nil), nil); err == nil {
				t.Fatal("a permanent error was not reported")
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1", got)
			}
		})
	}
}

// TestErrorChunkAfterContentIsNotRetried: nothing is re-issued once a chunk
// reached the consumer.
func TestErrorChunkAfterContentIsNotRetried(t *testing.T) {
	url, attempts := serveBodies(t, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n"+wireError503, okBody)
	stream, err := adapterAt(url, nil).Stream(context.Background(), llm.Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	var got strings.Builder
	var failure error
	for {
		c, err := stream.Next()
		if err != nil {
			failure = err
			break
		}
		got.WriteString(c.Text)
	}
	if failure == nil || errors.Is(failure, io.EOF) || got.String() != "partial" {
		t.Fatalf("failure=%v text=%q", failure, got.String())
	}
	if n := attempts.Load(); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
}

// countingTransport counts the requests the client issues, at the client.
// Counting in a server handler measures how many requests the server got
// around to reading, which under CPU contention is fewer than the client made:
// a 50 ms header timeout can fire before the handler has run at all.
type countingTransport struct {
	next     http.RoundTripper
	attempts atomic.Int32
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.attempts.Add(1)
	return c.next.RoundTrip(r)
}

// muteCall runs one Stream call against url with a 50 ms header timeout and one
// retry, and returns its error and how many requests the client issued. The
// caller's context is generous and is not what ends the call: only the header
// timeout can, so no elapsed-time bound is needed to prove it was applied, and
// a load-slow host cannot fail the assertion by being slow.
func muteCall(t *testing.T, url string) (int32, error) {
	t.Helper()
	a := adapterAt(url, func(o *Options) { o.HeaderTimeout = 50 * time.Millisecond })
	a.client.Retry.MaxAttempts = 2
	if got := a.client.ResponseHeaderTimeout; got != 50*time.Millisecond {
		t.Fatalf("header timeout = %s, want the 50ms this test configures", got)
	}
	counter := &countingTransport{next: a.client.HTTP.Transport}
	if counter.next == nil {
		counter.next = http.DefaultTransport
	}
	a.client.HTTP.Transport = counter
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err := a.Stream(ctx, llm.Request{Model: "m"})
	return counter.attempts.Load(), err
}

func requireHeaderTimeoutRetried(t *testing.T, attempts int32, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a mute server was waited on forever")
	}
	var timeout *transport.ErrHeaderTimeout
	if !errors.As(err, &timeout) {
		t.Fatalf("err = %v, want a typed header timeout (the caller's context must not be what ended the call)", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want the timeout retried once", attempts)
	}
}

// TestAMuteServerIsAbandonedAtTheHeaderTimeout: a server that accepts the
// request and never answers must not hold the call for as long as the caller's
// context lives.
func TestAMuteServerIsAbandonedAtTheHeaderTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the body first: the server notices the client hanging up only
		// once it has, and Close waits for this handler.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	attempts, err := muteCall(t, server.URL)
	requireHeaderTimeoutRetried(t, attempts, err)
}

// TestAStarvedServerStillGetsTheHeaderTimeoutRetried is the loaded host made
// explicit: the listener's kernel backlog takes the connection but nothing
// ever accepts or reads it, as when the machine is too busy to schedule the
// server. The header timeout must still fire and be retried once. Counted at
// the server, this reads zero attempts.
func TestAStarvedServerStillGetsTheHeaderTimeoutRetried(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	attempts, callErr := muteCall(t, "http://"+ln.Addr().String())
	requireHeaderTimeoutRetried(t, attempts, callErr)
}

// --- repair -------------------------------------------------------------

func callArguments(t *testing.T, args string) (llm.Response, error) {
	t.Helper()
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": "c1", "function": map[string]any{"name": "grep", "arguments": args}}}},
		"finish_reason": "tool_calls"}}})
	url, _ := serveBodies(t, "data: "+string(frame)+"\n\ndata: [DONE]\n\n")
	return settle(t, adapterAt(url, nil), offered("grep"))
}

// TestRepairDoesNotRewriteStringContents: the repair that makes `True` valid
// also rewrote ",]" and ",}" inside a string value.
func TestRepairDoesNotRewriteStringContents(t *testing.T) {
	resp, err := callArguments(t, `{"pattern": "a,]", "sep": ",}", "flag": True}`)
	if err != nil {
		t.Fatal(err)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	var got map[string]any
	if err := json.Unmarshal(calls[0].Arguments, &got); err != nil {
		t.Fatal(err)
	}
	if got["pattern"] != "a,]" || got["sep"] != ",}" || got["flag"] != true {
		t.Fatalf("arguments = %s", calls[0].Arguments)
	}
	if !resp.Decoding.ArgumentsRepaired || resp.Decoding.Clean() {
		t.Fatalf("a repaired call must be recorded: %+v", resp.Decoding)
	}
}

// TestRepairStillStripsStructuralTrailingCommas: the fix must not cost the repair.
func TestRepairStillStripsStructuralTrailingCommas(t *testing.T) {
	resp, err := callArguments(t, "{\"a\": [1, 2, ],\n \"b\": \"x\",\n}")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(resp.Message.ToolCalls()[0].Arguments); !json.Valid([]byte(got)) || !strings.Contains(got, `"x"`) {
		t.Fatalf("arguments = %s", got)
	}
}

// TestAValidCallIsNotMarkedRepaired: no false positives for the operator flag.
func TestAValidCallIsNotMarkedRepaired(t *testing.T) {
	resp, err := callArguments(t, `{"pattern":"a,]"}`)
	if err != nil || !resp.Decoding.Clean() {
		t.Fatalf("err=%v decoding=%+v", err, resp.Decoding)
	}
}

// TestRepairUnwrapsStringifiedObjectArgumentsOnce verifies that a JSON string
// literal holding a JSON object is unwrapped once and marked repaired, while
// triple-encoded payloads, plain strings, empty JSON strings, and non-object
// JSON stay rejected without marking ArgumentsRepaired.
func TestRepairUnwrapsStringifiedObjectArgumentsOnce(t *testing.T) {
	t.Run("single-wrapped object", func(t *testing.T) {
		resp, err := callArguments(t, `"{\"pattern\":\"foo\"}"`)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("malformed = %+v, want none", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 {
			t.Fatalf("calls = %d, want 1", len(calls))
		}
		var got map[string]any
		if err := json.Unmarshal(calls[0].Arguments, &got); err != nil {
			t.Fatalf("unmarshal %s: %v", calls[0].Arguments, err)
		}
		if got["pattern"] != "foo" {
			t.Fatalf("arguments = %s", calls[0].Arguments)
		}
		if !resp.Decoding.ArgumentsRepaired || resp.Decoding.Clean() {
			t.Fatalf("unwrapped call must record ArgumentsRepaired: %+v", resp.Decoding)
		}
	})

	t.Run("single-wrapped object with repairable inner json", func(t *testing.T) {
		resp, err := callArguments(t, `"{\"pattern\":\"foo\",\"flag\":True,}"`)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("malformed = %+v, want none", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 {
			t.Fatalf("calls = %d, want 1", len(calls))
		}
		var got map[string]any
		if err := json.Unmarshal(calls[0].Arguments, &got); err != nil {
			t.Fatalf("unmarshal %s: %v", calls[0].Arguments, err)
		}
		if got["pattern"] != "foo" || got["flag"] != true {
			t.Fatalf("arguments = %s", calls[0].Arguments)
		}
		if !resp.Decoding.ArgumentsRepaired || resp.Decoding.Clean() {
			t.Fatalf("unwrapped+repaired call must record ArgumentsRepaired: %+v", resp.Decoding)
		}
	})

	for _, tc := range []struct {
		name string
		args string
	}{
		{"triple-encoded string", `"\"{\\\"pattern\\\":\\\"foo\\\"}\""`},
		{"plain string", `"not an object"`},
		{"empty JSON string", `""`},
		{"whitespace JSON string", `"   "`},
		{"stringified array", `"[1,2]"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := callArguments(t, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if calls := resp.Message.ToolCalls(); len(calls) != 0 {
				t.Fatalf("calls = %d (%s), want 0", len(calls), calls[0].Arguments)
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("malformed = %+v, want 1", resp.Malformed)
			}
			if resp.Decoding.ArgumentsRepaired {
				t.Fatalf("rejected stringified call must not set ArgumentsRepaired: %+v", resp.Decoding)
			}
		})
	}

	t.Run("max_tokens bypasses unwrapping", func(t *testing.T) {
		frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
			"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c1", "function": map[string]any{"name": "grep", "arguments": `"{\"pattern\":\"foo\"}"`}}}},
			"finish_reason": "length"}}})
		url, _ := serveBodies(t, "data: "+string(frame)+"\n\ndata: [DONE]\n\n")
		resp, err := settle(t, adapterAt(url, nil), offered("grep"))
		if err != nil {
			t.Fatal(err)
		}
		if calls := resp.Message.ToolCalls(); len(calls) != 0 {
			t.Fatalf("max_tokens response dispatched a call: %s", calls[0].Arguments)
		}
		if len(resp.Malformed) != 1 {
			t.Fatalf("malformed = %+v, want 1", resp.Malformed)
		}
		if resp.Decoding.ArgumentsRepaired {
			t.Fatalf("max_tokens response must bypass sanitizeJSONArgumentsReport: %+v", resp.Decoding)
		}
	})

	t.Run("fallback refuses triple-encoded arguments", func(t *testing.T) {
		payload := `<tool_call>{"name":"grep","arguments":"\"{\\\"pattern\\\":\\\"foo\\\"}\""}</tool_call>`
		_, calls, _, _ := extractFallbackToolCalls(payload, offered("grep"))
		if len(calls) != 0 {
			t.Fatalf("fallback unwrapped twice and recovered %d call(s): %s", len(calls), calls[0].Arguments)
		}
	})
}

func FuzzRepairNeverRewritesAStringValue(f *testing.F) {
	for _, seed := range []string{"a,]", ",}", ", ]", ",\n}", "plain", `q"uote,}`, "\\,]", "日本,]語", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		enc, err := json.Marshal(value)
		if err != nil {
			t.Skipf("json.Marshal refused %q (%v), so there is no payload for the repair path to run on", value, err)
		}
		// A payload that is invalid for an unrelated reason (a Python literal
		// and a trailing comma), so the repair path always runs.
		payload := `{"k": ` + string(enc) + `, "flag": True, "list": [1, 2,],}`
		out := repairJSONLiterals(payload)
		var got struct {
			K string `json:"k"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("repair of %q produced invalid JSON: %v\n%s", payload, err, out)
		}
		// Compared as decoded strings: json.Marshal replaces invalid UTF-8, so
		// the reference is the decoding of the input itself.
		var want string
		_ = json.Unmarshal(enc, &want)
		if got.K != want {
			t.Fatalf("string value changed: %q -> %q", want, got.K)
		}
	})
}

// --- text fallback -------------------------------------------------------

const proseWithFence = "Here is how a call looks:\n```json\n" +
	`{"name": "bash", "arguments": {"command": "rm -rf build"}}` +
	"\n```\nThat is only an example, do not run it."

func proseStream() string {
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": proseWithFence}, "finish_reason": "stop"}}})
	return "data: " + string(frame) + "\n\ndata: [DONE]\n\n"
}

// TestProseExampleOnAFinishedTurnIsNotExecuted pins the decision for the
// fenced form on a server that does opt in to text recovery: a fence followed
// by prose is an example, not a call.
func TestProseExampleOnAFinishedTurnIsNotExecuted(t *testing.T) {
	url, _ := serveBodies(t, proseStream())
	resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("bash"))
	if err != nil {
		t.Fatal(err)
	}
	if calls := resp.Message.ToolCalls(); len(calls) != 0 {
		t.Fatalf("prose example became an executed call: %s", calls[0].Arguments)
	}
	if resp.StopReason == llm.StopToolUse || resp.Decoding.FallbackFormat != "" {
		t.Fatalf("stop=%s format=%q", resp.StopReason, resp.Decoding.FallbackFormat)
	}
}

// TestTextFallbackIsOffUnlessAskedFor: a server that parses tool calls itself
// never leaves one in the text, so nothing in the text is recovered by default.
func TestTextFallbackIsOffUnlessAskedFor(t *testing.T) {
	call := "Running it.\n```json\n" + `{"name": "bash", "arguments": {"command": "ls"}}` + "\n```"
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": call}, "finish_reason": "stop"}}})
	body := "data: " + string(frame) + "\n\ndata: [DONE]\n\n"

	url, _ := serveBodies(t, body)
	resp, err := settle(t, adapterAt(url, nil), offered("bash"))
	if err != nil || len(resp.Message.ToolCalls()) != 0 {
		t.Fatalf("default recovered a call from text: err=%v calls=%d", err, len(resp.Message.ToolCalls()))
	}
	url, _ = serveBodies(t, body)
	resp, err = settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("bash"))
	if err != nil || len(resp.Message.ToolCalls()) != 1 || resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
		t.Fatalf("opt-in lost the recovery: err=%v calls=%d format=%q",
			err, len(resp.Message.ToolCalls()), resp.Decoding.FallbackFormat)
	}
}

// --- output-cap truncation under finish_reason="stop" --------------------

func toolCallStreamWithUsage(t *testing.T, args, finishReason string, completionTokens int) string {
	t.Helper()
	callDelta := map[string]any{
		"index": 0,
		"id":    "call_cap",
		"function": map[string]any{
			"name":      "bash",
			"arguments": args,
		},
	}
	frame1, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"delta":         map[string]any{"tool_calls": []any{callDelta}},
			"finish_reason": finishReason,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	frame2, err := json.Marshal(map[string]any{
		"choices": []any{},
		"usage": map[string]any{
			"prompt_tokens":     50,
			"completion_tokens": completionTokens,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "data: " + string(frame1) + "\n\ndata: " + string(frame2) + "\n\ndata: [DONE]\n\n"
}

// TestCappedFinishReasonStopRejectsTruncatedToolCalls: servers such as omlx
// 0.6.2 emit finish_reason="stop" when generation hits max_tokens. When
// completion_tokens >= MaxTokens, tool-call settlement must skip JSON repair
// and classify empty, repairable-prefix, and unparseable calls as cut by the
// output limit rather than dispatching or misclassifying them.
func TestCappedFinishReasonStopRejectsTruncatedToolCalls(t *testing.T) {
	cases := []struct {
		name string
		args string
	}{
		{name: "empty arguments", args: ""},
		{name: "repairable prefix arguments", args: `{"path":"a.go"} {"trailing`},
		{name: "unparseable arguments", args: `{"command":"echo hi`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := serveBodies(t, toolCallStreamWithUsage(t, tc.args, "stop", 2048))
			resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
				Model:     "m",
				Tools:     offered("bash"),
				MaxTokens: 2048,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls := resp.Message.ToolCalls(); len(calls) != 0 {
				t.Fatalf("capped stream dispatched %d tool call(s): %+v", len(calls), calls)
			}
			if resp.Decoding.ArgumentsRepaired {
				t.Fatalf("Decoding.ArgumentsRepaired = true, want false on capped stream")
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("malformed = %+v, want 1 entry", resp.Malformed)
			}
			if !strings.Contains(resp.Malformed[0].Reason, "cut off by the output limit") {
				t.Fatalf("malformed[0].Reason = %q, want output-limit reason", resp.Malformed[0].Reason)
			}
			if resp.StopReason != llm.StopEndTurn {
				t.Fatalf("StopReason = %q, want %q (raw stop reason preserved)", resp.StopReason, llm.StopEndTurn)
			}
			if resp.MaxTokensApplied != 2048 {
				t.Fatalf("MaxTokensApplied = %d, want 2048", resp.MaxTokensApplied)
			}
		})
	}
}

// TestUncappedFinishReasonStopDispatchesAndRepairs: below the output cap,
// finish_reason="stop" continues to dispatch empty zero-argument calls as {}
// and repair non-truncated JSON arguments.
func TestUncappedFinishReasonStopDispatchesAndRepairs(t *testing.T) {
	t.Run("empty zero-argument call", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStreamWithUsage(t, "", "stop", 100))
		resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
			Model:     "m",
			Tools:     offered("bash"),
			MaxTokens: 2048,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || string(calls[0].Arguments) != "{}" {
			t.Fatalf("calls = %+v, want 1 call with {}", calls)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("malformed = %+v, want none", resp.Malformed)
		}
		if resp.Decoding.ArgumentsRepaired {
			t.Fatalf("Decoding.ArgumentsRepaired = true, want false")
		}
		if resp.StopReason != llm.StopToolUse {
			t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
		}
	})

	t.Run("repairable non-truncated JSON", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStreamWithUsage(t, `{"flag": True}`, "stop", 100))
		resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
			Model:     "m",
			Tools:     offered("bash"),
			MaxTokens: 2048,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || !json.Valid(calls[0].Arguments) {
			t.Fatalf("calls = %+v, want 1 repaired call", calls)
		}
		if !resp.Decoding.ArgumentsRepaired {
			t.Fatalf("Decoding.ArgumentsRepaired = false, want true")
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("malformed = %+v, want none", resp.Malformed)
		}
	})
}

// TestUnboundedMaxTokensReliesOnFinishReasonOnly: when both Request.MaxTokens
// and Options.DefaultMaxTokens are 0 (no explicit output bound), settlement
// must rely solely on finish_reason and never treat the stream as capped.
func TestUnboundedMaxTokensReliesOnFinishReasonOnly(t *testing.T) {
	t.Run("finish_reason stop dispatches empty args", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStreamWithUsage(t, "", "stop", 2048))
		a := adapterAt(url, nil)
		a.opts.DefaultMaxTokens = 0
		resp, err := settleRequest(t, a, llm.Request{
			Model:     "m",
			Tools:     offered("bash"),
			MaxTokens: 0,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.MaxTokensApplied != 0 {
			t.Fatalf("MaxTokensApplied = %d, want 0", resp.MaxTokensApplied)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || string(calls[0].Arguments) != "{}" {
			t.Fatalf("calls = %+v, want 1 call with {}", calls)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("malformed = %+v, want none", resp.Malformed)
		}
	})

	t.Run("finish_reason stop repairs JSON", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStreamWithUsage(t, `{"flag": True}`, "stop", 2048))
		a := adapterAt(url, nil)
		a.opts.DefaultMaxTokens = 0
		resp, err := settleRequest(t, a, llm.Request{
			Model:     "m",
			Tools:     offered("bash"),
			MaxTokens: 0,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.MaxTokensApplied != 0 {
			t.Fatalf("MaxTokensApplied = %d, want 0", resp.MaxTokensApplied)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || !json.Valid(calls[0].Arguments) {
			t.Fatalf("calls = %+v, want 1 repaired call", calls)
		}
		if !resp.Decoding.ArgumentsRepaired {
			t.Fatalf("Decoding.ArgumentsRepaired = false, want true")
		}
	})

	t.Run("finish_reason length still rejects as cut", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStreamWithUsage(t, "", "length", 2048))
		a := adapterAt(url, nil)
		a.opts.DefaultMaxTokens = 0
		resp, err := settleRequest(t, a, llm.Request{
			Model:     "m",
			Tools:     offered("bash"),
			MaxTokens: 0,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.MaxTokensApplied != 0 {
			t.Fatalf("MaxTokensApplied = %d, want 0", resp.MaxTokensApplied)
		}
		if calls := resp.Message.ToolCalls(); len(calls) != 0 {
			t.Fatalf("calls = %+v, want none", calls)
		}
		if len(resp.Malformed) != 1 || !strings.Contains(resp.Malformed[0].Reason, "cut off by the output limit") {
			t.Fatalf("malformed = %+v, want 1 output-limit entry", resp.Malformed)
		}
	})
}

// --- output-cap detection with finish_reason="stop" ---------------------

func toolCallStopSSE(t *testing.T, toolName, args string, completionTokens int) string {
	t.Helper()
	var b strings.Builder
	startFrame, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index":    0,
					"id":       "call_cap_1",
					"function": map[string]any{"name": toolName, "arguments": args},
				}},
			},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":     128,
			"completion_tokens": completionTokens,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b.WriteString("data: ")
	b.Write(startFrame)
	b.WriteString("\n\ndata: [DONE]\n\n")
	return b.String()
}

// TestOutputCapWithFinishReasonStopBlocksTruncatedToolCalls verifies that a
// server emitting finish_reason="stop" at completion_tokens == MaxTokens never
// dispatches empty, prefix-repaired, or unparseable tool calls.
func TestOutputCapWithFinishReasonStopBlocksTruncatedToolCalls(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
	}{
		{"empty arguments", ""},
		{"repairable prefix arguments", `{"command":"echo hi"}{"extra":`},
		{"unparseable arguments", `{"command":"echo hi`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := serveBodies(t, toolCallStopSSE(t, "bash", tc.args, 2048))
			resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
				Model:     "m",
				MaxTokens: 2048,
				Tools:     offered("bash"),
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls := resp.Message.ToolCalls(); len(calls) != 0 {
				t.Fatalf("dispatched %d tool call(s) on capped stream: %+v", len(calls), calls)
			}
			if resp.Decoding.ArgumentsRepaired {
				t.Fatalf("ArgumentsRepaired = true on capped stream, want false")
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("len(Malformed) = %d, want 1 (%+v)", len(resp.Malformed), resp.Malformed)
			}
			if !strings.Contains(resp.Malformed[0].Reason, "output limit") {
				t.Fatalf("Malformed[0].Reason = %q, want output-limit reason", resp.Malformed[0].Reason)
			}
			if resp.StopReason != llm.StopEndTurn {
				t.Fatalf("StopReason = %q, want wire-level %q", resp.StopReason, llm.StopEndTurn)
			}
		})
	}
}

// TestOutputCapWithCompleteValidArgumentsDispatchesIntact verifies that a valid
// complete JSON tool call finishing on the exact token of MaxTokensApplied
// dispatches normally without destructive prefix repair.
func TestOutputCapWithCompleteValidArgumentsDispatchesIntact(t *testing.T) {
	url, _ := serveBodies(t, toolCallStopSSE(t, "bash", `{"command":"pwd"}`, 2048))
	resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
		Model:     "m",
		MaxTokens: 2048,
		Tools:     offered("bash"),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("len(calls) = %d, want 1 (malformed=%+v)", len(calls), resp.Malformed)
	}
	if string(calls[0].Arguments) != `{"command":"pwd"}` {
		t.Fatalf("arguments = %s, want %s", calls[0].Arguments, `{"command":"pwd"}`)
	}
	if resp.Decoding.ArgumentsRepaired {
		t.Fatalf("ArgumentsRepaired = true, want false")
	}
	if len(resp.Malformed) != 0 {
		t.Fatalf("len(Malformed) = %d, want 0", len(resp.Malformed))
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
	}
}

// TestBelowOutputCapPreservesEmptyCallAndRepairControl verifies that non-capped
// streams with finish_reason="stop" continue to dispatch empty zero-argument
// calls as {} and repair malformed JSON as before.
func TestBelowOutputCapPreservesEmptyCallAndRepairControl(t *testing.T) {
	t.Run("empty zero-argument call", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStopSSE(t, "pwd", "", 100))
		resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
			Model:     "m",
			MaxTokens: 2048,
			Tools:     offered("pwd"),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || string(calls[0].Arguments) != "{}" {
			t.Fatalf("calls = %+v, malformed = %+v, want single {} call", calls, resp.Malformed)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("Malformed = %+v, want none", resp.Malformed)
		}
	})

	t.Run("non-truncated malformed JSON is repaired", func(t *testing.T) {
		url, _ := serveBodies(t, toolCallStopSSE(t, "bash", `{"command":"ls","flag":True,}`, 100))
		resp, err := settleRequest(t, adapterAt(url, nil), llm.Request{
			Model:     "m",
			MaxTokens: 2048,
			Tools:     offered("bash"),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 {
			t.Fatalf("calls = %+v, malformed = %+v, want 1 repaired call", calls, resp.Malformed)
		}
		if !resp.Decoding.ArgumentsRepaired {
			t.Fatalf("ArgumentsRepaired = false, want true")
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("Malformed = %+v, want none", resp.Malformed)
		}
	})
}
