// Package adaptertest drives provider adapters against a scripted HTTP server.
//
// It exists so all three adapters face the same hostile stream conditions. A
// decoder that is only tested on the happy path is tested on the one case that
// never causes an incident: the failures that matter are a frame split across
// packet boundaries, a tool call whose arguments stop halfway, an event type
// nobody has seen before, and a server that hangs up mid-message. Each of those
// has a correct behaviour, and for most of them the correct behaviour is a
// reported error rather than a shorter answer.
package adaptertest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Server is a scripted SSE endpoint.
//
// The recorded requests are guarded by a mutex: the handler runs on the
// httptest server's own goroutines while the test reads from its goroutine, so
// unguarded slices would be a data race under any test that issues concurrent
// requests.
type Server struct {
	*httptest.Server

	mu sync.Mutex
	// requests holds each decoded request body, so a test can assert on what
	// was actually sent rather than on what the builder was asked to send.
	requests []string
	// headers holds the headers of each request.
	headers []http.Header
}

// maxRecordedRequest bounds what a scripted server will hold for one request.
// These adapters send prompts, not uploads, so a body past this is a defect in
// the caller — and reading it whole would spend the test process's memory
// answering to the thing under test instead of failing it.
const maxRecordedRequest = 1 << 20

// record captures one request, bounded, under the lock.
//
// It is called from the handler goroutine, which is why the append is guarded:
// the handler runs on the httptest server's goroutines while the test reads
// through Requests and Headers from its own.
//
// The bound is checked rather than applied silently. A truncating read would
// hand the test a shorter request than the adapter built, and the assertion
// that then failed would name the wrong culprit. t.Errorf rather than t.Fatalf
// because this runs off the test goroutine, where Fatalf does not stop the test
// it is reporting on.
func (s *Server) record(t *testing.T, r *http.Request) {
	t.Helper()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRecordedRequest+1))
	if err != nil {
		t.Errorf("adaptertest: reading request body: %v", err)
		return
	}
	if len(raw) > maxRecordedRequest {
		t.Errorf("adaptertest: request body is over the %d-byte bound; the adapter sent at least %d",
			maxRecordedRequest, len(raw))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, string(raw))
	s.headers = append(s.headers, r.Header.Clone())
}

// Requests returns a copy of every request body the server has received.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// Headers returns a copy of the headers of every request received.
func (s *Server) Headers() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]http.Header(nil), s.headers...)
}

// NewServer returns a server that replies with the given raw stream body.
//
// The body is written in small pieces with explicit flushes, so the adapter
// genuinely sees a chunked stream. Writing it in one call would make every
// frame arrive whole and would not exercise the reader at all.
func NewServer(t *testing.T, body string) *Server {
	t.Helper()
	s := &Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.record(t, r)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("test server cannot flush; the stream would arrive whole")
			return
		}
		for i := 0; i < len(body); i += 7 {
			end := i + 7
			if end > len(body) {
				end = len(body)
			}
			if _, err := io.WriteString(w, body[i:end]); err != nil {
				return
			}
			flusher.Flush()
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// NewStatusServer returns a server that always fails with a status and body.
func NewStatusServer(t *testing.T, status int, body string) *Server {
	t.Helper()
	s := &Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.record(t, r)
		w.WriteHeader(status)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("writing the status body: %v", err)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// Secret returns a resolver function yielding a fixed test credential.
func Secret(value string) func() (credentials.Secret, error) {
	return func() (credentials.Secret, error) {
		return credentials.NewSecret(value, "TEST"), nil
	}
}

// MissingSecret returns a resolver that always fails, for asserting that a
// missing credential is refused before any request is sent.
func MissingSecret() func() (credentials.Secret, error) {
	return func() (credentials.Secret, error) {
		return credentials.Secret{}, &credentials.ErrMissing{Provider: "test", EnvVars: []string{"TEST_KEY"}}
	}
}

// Drain reads a stream to exhaustion and returns the chunks and the settled
// response, or the first error.
func Drain(s llm.Stream) ([]llm.Chunk, llm.Response, error) {
	if s == nil {
		return nil, llm.Response{}, errors.New("adaptertest: Drain was given a nil stream")
	}
	defer s.Close()
	var chunks []llm.Chunk
	for {
		chunk, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return chunks, llm.Response{}, err
		}
		chunks = append(chunks, chunk)
	}
	resp, err := s.Response()
	return chunks, resp, err
}

// TextOf concatenates the text chunks.
func TextOf(chunks []llm.Chunk) string {
	var b strings.Builder
	for _, c := range chunks {
		if c.Kind == llm.ChunkText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// ReasoningOf concatenates the reasoning chunks.
func ReasoningOf(chunks []llm.Chunk) string {
	var b strings.Builder
	for _, c := range chunks {
		if c.Kind == llm.ChunkReasoning {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// Ctx is a background context, for brevity at call sites.
func Ctx() context.Context { return context.Background() }

// TruncationCase is one stream that ends before its provider's terminal event.
type TruncationCase struct {
	// Name labels the case, usually the provider.
	Name string
	// Provider is built against the scripted server's URL.
	Provider func(baseURL string) llm.Provider
	Request  llm.Request
	// Body is the raw stream, which must end after a tool call opened and
	// before the wire's own terminal event.
	Body string
}

// AssertTruncatedCallIsNeverDispatched is the one rule every decoder owes: a
// stream that ends without its terminal event is an error, and a tool call it
// had begun is never surfaced — in particular never as `{}` because its
// arguments had not arrived yet. It is stated here so the three wires are held
// to one assertion rather than to three that drift.
func AssertTruncatedCallIsNeverDispatched(t *testing.T, c TruncationCase) {
	t.Helper()
	server := NewServer(t, c.Body)
	stream, err := c.Provider(server.URL).Stream(Ctx(), c.Request)
	if err != nil {
		return // refused when opened: nothing was dispatched
	}
	_, resp, err := Drain(stream)
	if err == nil {
		t.Fatalf("%s: truncated stream settled: stop=%s calls=%d", c.Name, resp.StopReason, len(resp.Message.ToolCalls()))
	}
	if calls := resp.Message.ToolCalls(); len(calls) > 0 {
		t.Fatalf("%s: error %v but %d call(s) were still returned: %s", c.Name, err, len(calls), calls[0].Arguments)
	}
}

// SettlementExpect is what every adapter owes one kind of call at settlement.
// The expectations are about the outcome, not the surface: a hosted wire may
// refuse a response outright where a local server reports the same call as
// malformed (see llm.CallUnusable), and what no adapter may do is run it.
type SettlementExpect int

const (
	// ExpectCutCall: the response settles, StopMaxTokens, with the call
	// reported as exactly one MalformedCall and nothing dispatched. The
	// output limit is the model's own, and the turn survives it.
	ExpectCutCall SettlementExpect = iota
	// ExpectNoDispatch: no call is dispatched. The response is refused or the
	// call is reported as malformed; both are the rule, neither runs a tool.
	ExpectNoDispatch
	// ExpectRunnableCalls: every dispatched call can be routed and answered: a
	// name, an id, and arguments that are a JSON object.
	ExpectRunnableCalls
	// ExpectUnknownNamed: the unrecognised block or step type is named, in
	// Decoding.UnknownKinds on a settled response or in the error that refuses
	// one. What it carried is never dropped without a trace.
	ExpectUnknownNamed
)

// SettlementCase is one stream scripted through one adapter.
type SettlementCase struct {
	Name     string
	Provider func(baseURL string) llm.Provider
	Request  llm.Request
	Body     string
	Expect   SettlementExpect
	// Unknown is the type name ExpectUnknownNamed looks for.
	Unknown string
}

// AssertSettlement drives c through its adapter and holds the outcome to the
// one rule for "what is a complete call". It is stated here so the wires are
// held to one assertion rather than to three that drift.
func AssertSettlement(t *testing.T, c SettlementCase) {
	t.Helper()
	server := NewServer(t, c.Body)
	stream, err := c.Provider(server.URL).Stream(Ctx(), c.Request)
	if err != nil {
		t.Fatalf("%s: stream refused before it began: %v", c.Name, err)
	}
	_, resp, err := Drain(stream)
	calls := resp.Message.ToolCalls()
	switch c.Expect {
	case ExpectCutCall:
		if err != nil {
			t.Fatalf("%s: a call cut off by the output limit killed the turn: %v", c.Name, err)
		}
		if resp.StopReason != llm.StopMaxTokens || len(calls) != 0 || len(resp.Malformed) != 1 {
			t.Fatalf("%s: stop=%s calls=%+v malformed=%+v; want max_tokens, no call, one malformed call",
				c.Name, resp.StopReason, calls, resp.Malformed)
		}
	case ExpectNoDispatch:
		if err == nil && len(resp.Malformed) == 0 {
			t.Fatalf("%s: settled cleanly with calls=%+v and nothing malformed; the call was neither refused nor reported", c.Name, calls)
		}
		if len(calls) != 0 {
			t.Fatalf("%s: err=%v but %d call(s) were dispatched: %+v", c.Name, err, len(calls), calls)
		}
	case ExpectRunnableCalls:
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if len(calls) == 0 {
			t.Fatalf("%s: no call settled", c.Name)
		}
		for _, call := range calls {
			args := strings.TrimSpace(string(call.Arguments))
			if call.ID == "" || call.Name == "" || !strings.HasPrefix(args, "{") {
				t.Fatalf("%s: dispatched a call that cannot be routed and answered: %+v", c.Name, call)
			}
		}
	case ExpectUnknownNamed:
		if err != nil {
			if !strings.Contains(err.Error(), c.Unknown) {
				t.Fatalf("%s: refused without naming %q: %v", c.Name, c.Unknown, err)
			}
			return
		}
		for _, kind := range resp.Decoding.UnknownKinds {
			if kind == c.Unknown {
				return
			}
		}
		t.Fatalf("%s: settled with the %q type dropped and no report of it: %+v", c.Name, c.Unknown, resp.Decoding)
	}
}
