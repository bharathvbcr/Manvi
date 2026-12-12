package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// This package had no test file. Its playback half was exercised second-hand by
// eight other packages that build fixtures in Go and drive their loop tests
// through them; its recording half — Load, NewRecord, Save, and the recording
// stream — was executed by nothing at all, in a package whose doc comment
// offers exactly that as the way "a real session becomes an offline regression
// test". An offered facility nobody has run is a claim, not a feature.

// drain runs a stream to completion the way the turn driver does and returns
// the settled response.
func drain(t *testing.T, s llm.Stream) ([]llm.Chunk, llm.Response) {
	t.Helper()
	var chunks []llm.Chunk
	for {
		chunk, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		chunks = append(chunks, chunk)
	}
	resp, err := s.Response()
	if err != nil {
		t.Fatalf("Response after drain: %v", err)
	}
	return chunks, resp
}

// text pulls the visible text out of a settled message. It is a helper rather
// than an inline assertion because an unchecked one panics with "interface
// conversion" and nothing else, and the thing a reader needs to know is which
// block kind arrived instead.
func text(t *testing.T, m llm.Message) string {
	t.Helper()
	if len(m.Content) == 0 {
		t.Fatalf("message carries no content blocks: %+v", m)
	}
	block, ok := m.Content[0].(llm.TextBlock)
	if !ok {
		t.Fatalf("first content block is %T (kind %q), want a TextBlock", m.Content[0], m.Content[0].Kind())
	}
	return block.Text
}

func textTurn(body string, stop llm.StopReason) Turn {
	return Turn{
		Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: body}},
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: body}}},
		StopReason: stop,
		Usage:      llm.Usage{InputTokens: 11, OutputTokens: 22},
	}
}

func ask(text string) llm.Request {
	return llm.Request{
		Model:    "mock-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}},
	}
}

func TestReplayPlaysRecordedTurnsInOrderAndRecordsWhatItWasAsked(t *testing.T) {
	p := New(Fixture{Turns: []Turn{
		textTurn("first", llm.StopToolUse),
		textTurn("second", llm.StopEndTurn),
	}})

	if got := p.Name(); got != "replay" {
		t.Errorf("Name() = %q, want the default %q", got, "replay")
	}
	if got := p.Remaining(); got != 2 {
		t.Errorf("Remaining() = %d before anything played, want 2", got)
	}

	for i, want := range []string{"first", "second"} {
		s, err := p.Stream(context.Background(), ask(want))
		if err != nil {
			t.Fatalf("turn %d: Stream: %v", i, err)
		}
		chunks, resp := drain(t, s)
		if len(chunks) != 1 || chunks[0].Text != want {
			t.Errorf("turn %d streamed %v, want one chunk of %q", i, chunks, want)
		}
		if got := text(t, resp.Message); got != want {
			t.Errorf("turn %d settled on %q, want %q", i, got, want)
		}
		if resp.Usage.OutputTokens != 22 {
			t.Errorf("turn %d lost its usage: %+v", i, resp.Usage)
		}
		// Provenance is filled in from the request rather than left nil, so a
		// replayed message is attributable the way a real one is.
		if resp.Message.Provenance == nil || resp.Message.Provenance.Model != "mock-model" {
			t.Errorf("turn %d has provenance %+v, want the request's model", i, resp.Message.Provenance)
		}
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}

	if got := p.Remaining(); got != 0 {
		t.Errorf("Remaining() = %d after both turns played, want 0", got)
	}
	reqs := p.Requests()
	if len(reqs) != 2 || text(t, reqs[0].Messages[0]) != "first" {
		t.Errorf("Requests() did not record what the loop asked for: %+v", reqs)
	}
}

// A fixture that runs out must say so. An empty response here would look like a
// model that chose to stop, and the test above it would pass for the wrong
// reason — which is the whole failure mode this package exists to avoid.
func TestReplayRefusesToInventATurnPastTheFixture(t *testing.T) {
	p := New(Fixture{Turns: []Turn{textTurn("only", llm.StopEndTurn)}})
	if _, err := p.Stream(context.Background(), ask("one")); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	_, err := p.Stream(context.Background(), ask("two"))
	if err == nil {
		t.Fatal("a second turn was served from a one-turn fixture")
	}
	if !strings.Contains(err.Error(), "exhausted") {
		t.Errorf("error %q does not say the fixture ran out", err)
	}
}

func TestARecordedErrorReplaysAsAnError(t *testing.T) {
	p := New(Fixture{Turns: []Turn{{Err: "the server hung up"}}})
	_, err := p.Stream(context.Background(), ask("hello"))
	if err == nil || !strings.Contains(err.Error(), "the server hung up") {
		t.Fatalf("Stream error = %v, want the recorded failure", err)
	}
}

func TestAStreamRefusesToSettleBeforeItIsDrained(t *testing.T) {
	p := New(Fixture{Turns: []Turn{textTurn("text", llm.StopEndTurn)}})
	s, err := p.Stream(context.Background(), ask("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Response(); err == nil {
		t.Error("Response() answered before the stream was drained; a partial turn would read as a settled one")
	}
}

func TestAClosedStreamRefusesToKeepReading(t *testing.T) {
	p := New(Fixture{Turns: []Turn{textTurn("text", llm.StopEndTurn)}})
	s, err := p.Stream(context.Background(), ask("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Next(); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("Next() after Close returned %v, want a refusal rather than a clean end", err)
	}
}

// An unknown model is a false return, not a permissive default — the same rule
// the real adapters follow, so a fixture cannot make a request serviceable that
// a live provider would reject at assembly.
func TestCapabilityIsUnknownRatherThanPermissive(t *testing.T) {
	p := New(Fixture{Capabilities: []llm.Capability{{Model: "known", ContextWindow: 4096}}})
	got, ok := p.Capability("known")
	if !ok {
		t.Fatal("a model the fixture declares is not served")
	}
	if got.Provider != "replay" {
		t.Errorf("Provider = %q, want it filled in from the adapter name", got.Provider)
	}
	if _, ok := p.Capability("never-declared"); ok {
		t.Error("a model the fixture does not describe was served anyway")
	}
}

func TestLoadReadsAFixtureAndRefusesOneItCannotRead(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "good.json")
	encoded, err := json.Marshal(Fixture{Provider: "recorded", Turns: []Turn{textTurn("from disk", llm.StopEndTurn)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(good, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(good)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.Name() != "recorded" {
		t.Errorf("Name() = %q, want the fixture's own provider", p.Name())
	}
	if p.Remaining() != 1 {
		t.Errorf("Remaining() = %d, want the one recorded turn", p.Remaining())
	}

	if _, err := Load(filepath.Join(dir, "absent.json")); err == nil {
		t.Error("Load of a missing fixture succeeded")
	}

	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil {
		t.Error("Load of an unparseable fixture succeeded, so a corrupt fixture would replay as an empty session")
	}
}

// scripted is a provider standing in for a live one, so Record has something
// real to wrap.
type scripted struct {
	turns []Turn
	at    int
	err   error
}

func (s *scripted) Name() string { return "scripted" }

func (s *scripted) Capability(model string) (llm.Capability, bool) {
	if model != "mock-model" {
		return llm.Capability{}, false
	}
	return llm.Capability{Provider: "scripted", Model: model, ContextWindow: 8192}, true
}

func (s *scripted) Stream(context.Context, llm.Request) (llm.Stream, error) {
	if s.err != nil {
		return nil, s.err
	}
	turn := s.turns[s.at]
	s.at++
	return &scriptedStream{turn: turn}, nil
}

type scriptedStream struct {
	turn Turn
	at   int
	done bool
}

func (s *scriptedStream) Next() (llm.Chunk, error) {
	if s.at >= len(s.turn.Chunks) {
		s.done = true
		return llm.Chunk{}, io.EOF
	}
	c := s.turn.Chunks[s.at]
	s.at++
	return c, nil
}

func (s *scriptedStream) Response() (llm.Response, error) {
	if !s.done {
		return llm.Response{}, errors.New("scripted: not drained")
	}
	return llm.Response{
		Message:    s.turn.Message,
		StopReason: s.turn.StopReason,
		Usage:      s.turn.Usage,
	}, nil
}

func (s *scriptedStream) Close() error { return nil }

// The round trip this package promises: drive a live provider through Record,
// write the fixture to disk, load it back, and replay it. If the recorded
// session does not reproduce, the facility does not work — and until this test
// existed nothing had ever run it.
func TestRecordRoundTripsALiveSessionThroughDisk(t *testing.T) {
	live := &scripted{turns: []Turn{
		textTurn("recorded one", llm.StopToolUse),
		textTurn("recorded two", llm.StopEndTurn),
	}}
	rec := NewRecord(live)

	if rec.Name() != "scripted" {
		t.Errorf("Name() = %q, want the wrapped provider's", rec.Name())
	}
	// Asked twice; the fixture must carry it once.
	if _, ok := rec.Capability("mock-model"); !ok {
		t.Fatal("the wrapped provider's capability did not come through")
	}
	if _, ok := rec.Capability("mock-model"); !ok {
		t.Fatal("second Capability call disagreed with the first")
	}
	if _, ok := rec.Capability("not-served"); ok {
		t.Error("a model the wrapped provider does not serve was reported as served")
	}

	for i := range 2 {
		s, err := rec.Stream(context.Background(), ask("go"))
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		drain(t, s)
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}

	fixture := rec.Fixture()
	if len(fixture.Turns) != 2 {
		t.Fatalf("recorded %d turn(s), want 2", len(fixture.Turns))
	}
	if len(fixture.Capabilities) != 1 {
		t.Errorf("recorded %d capabilities, want the same one recorded once: %+v",
			len(fixture.Capabilities), fixture.Capabilities)
	}

	path := filepath.Join(t.TempDir(), "session.json")
	if err := rec.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	back, err := Load(path)
	if err != nil {
		t.Fatalf("Load of the file just saved: %v", err)
	}
	if back.Remaining() != 2 {
		t.Fatalf("the reloaded fixture holds %d turn(s), want 2", back.Remaining())
	}
	if _, ok := back.Capability("mock-model"); !ok {
		t.Error("the reloaded fixture does not serve the model the session ran on")
	}

	for i, want := range []string{"recorded one", "recorded two"} {
		s, err := back.Stream(context.Background(), ask("go"))
		if err != nil {
			t.Fatalf("replay turn %d: %v", i, err)
		}
		chunks, resp := drain(t, s)
		if len(chunks) != 1 || chunks[0].Text != want {
			t.Errorf("replay turn %d streamed %v, want one chunk of %q", i, chunks, want)
		}
		if got := text(t, resp.Message); got != want {
			t.Errorf("replay turn %d settled on %q, want %q", i, got, want)
		}
		if resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 22 {
			t.Errorf("replay turn %d lost the recorded usage: %+v", i, resp.Usage)
		}
	}

	stops := []llm.StopReason{llm.StopToolUse, llm.StopEndTurn}
	for i, turn := range fixture.Turns {
		if turn.StopReason != stops[i] {
			t.Errorf("recorded turn %d stopped as %q, want %q", i, turn.StopReason, stops[i])
		}
	}
}

// A turn the provider failed is recorded as a failure. Dropping it would leave
// a fixture that replays a session shorter than the one that happened.
func TestRecordCapturesAFailedTurnAsAFailedTurn(t *testing.T) {
	rec := NewRecord(&scripted{err: errors.New("upstream refused")})
	if _, err := rec.Stream(context.Background(), ask("go")); err == nil {
		t.Fatal("the wrapped provider's failure did not surface")
	}
	fixture := rec.Fixture()
	if len(fixture.Turns) != 1 || fixture.Turns[0].Err == "" {
		t.Fatalf("the failure was not recorded as a turn: %+v", fixture.Turns)
	}
	if !strings.Contains(fixture.Turns[0].Err, "upstream refused") {
		t.Errorf("recorded error %q does not name the cause", fixture.Turns[0].Err)
	}

	// And it replays as one.
	replayed := New(fixture)
	if _, err := replayed.Stream(context.Background(), ask("go")); err == nil {
		t.Error("a recorded failure replayed as a success")
	}
}

func TestSaveReportsAPathItCannotWrite(t *testing.T) {
	rec := NewRecord(&scripted{})
	if err := rec.Save(filepath.Join(t.TempDir(), "no-such-dir", "f.json")); err == nil {
		t.Error("Save into a directory that does not exist reported success")
	}
}

// richProvider implements all six optional provider contracts and returns a
// stream implementing budget.UsageReporter, optionally routing attempts through
// transport.Client so budget.Provider admission gating is exercised end to end.
type richProvider struct {
	name          string
	capability    llm.Capability
	attemptGated  bool
	prices        map[string]budget.Prices
	unbilledCodes map[int]bool
	appliedTokens int
	maxSearches   int
	replayable    func(fromModel, toModel string) bool
	client        *transport.Client
	turns         []Turn
	at            int
	partialUsage  llm.Usage
	hasPartial    bool
	streamErr     error
	streamFn      func(ctx context.Context, req llm.Request) (llm.Stream, error)
	streamCalls   atomic.Int32
}

func (p *richProvider) Name() string {
	if p.name != "" {
		return p.name
	}
	return "rich"
}

func (p *richProvider) Capability(model string) (llm.Capability, bool) {
	if model != p.capability.Model {
		return llm.Capability{}, false
	}
	return p.capability, true
}

func (p *richProvider) AttemptGateSupported() bool { return p.attemptGated }

func (p *richProvider) PriceOf(model string) (budget.Prices, bool) {
	pr, ok := p.prices[model]
	return pr, ok
}

func (p *richProvider) RejectionUnbilled(status int) bool { return p.unbilledCodes[status] }

func (p *richProvider) AppliedMaxTokens(llm.Request) int { return p.appliedTokens }

func (p *richProvider) MaxSearches(llm.Request) int { return p.maxSearches }

func (p *richProvider) ReplayableOn(fromModel, toModel string) bool {
	if p.replayable != nil {
		return p.replayable(fromModel, toModel)
	}
	return fromModel == toModel
}

func (p *richProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.streamCalls.Add(1)
	if p.streamFn != nil {
		return p.streamFn(ctx, req)
	}
	if p.client != nil {
		resp, err := p.client.Post(ctx, "/messages", req)
		if err != nil {
			return nil, err
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if p.streamErr != nil {
		return nil, p.streamErr
	}
	turn := p.turns[p.at]
	p.at++
	return &richStream{
		scriptedStream: scriptedStream{turn: turn},
		partialUsage:   p.partialUsage,
		hasPartial:     p.hasPartial,
	}, nil
}

type richStream struct {
	scriptedStream
	partialUsage llm.Usage
	hasPartial   bool
}

func (s *richStream) UsageSoFar() (llm.Usage, bool) {
	return s.partialUsage, s.hasPartial
}

func testPrices() budget.Prices {
	return budget.Prices{
		Rates: budget.Rates{
			Input:      1_000,
			Output:     2_000,
			CacheWrite: 1_250,
			CacheRead:  100,
		},
		SearchRequest: 10_000_000,
	}
}

func TestRecordForwardsOptionalProviderAndStreamContracts(t *testing.T) {
	prices := testPrices()
	live := &richProvider{
		capability: llm.Capability{
			Provider:        "rich",
			Model:           "mock-model",
			ContextWindow:   32768,
			MaxOutputTokens: 8192,
		},
		attemptGated:  true,
		prices:        map[string]budget.Prices{"mock-model": prices},
		unbilledCodes: map[int]bool{http.StatusTooManyRequests: true},
		appliedTokens: 4096,
		maxSearches:   3,
		replayable: func(fromModel, toModel string) bool {
			return fromModel == "mock-model" && toModel == "mock-model-sibling"
		},
		turns:        []Turn{textTurn("ok", llm.StopEndTurn)},
		partialUsage: llm.Usage{InputTokens: 42},
		hasPartial:   true,
	}
	rec := NewRecord(live)

	if !rec.AttemptGateSupported() {
		t.Error("AttemptGateSupported() = false, want true")
	}
	live.attemptGated = false
	if rec.AttemptGateSupported() {
		t.Error("AttemptGateSupported() = true when inner returned false")
	}

	gotPrices, ok := rec.PriceOf("mock-model")
	if !ok || !reflect.DeepEqual(gotPrices, prices) {
		t.Errorf("PriceOf(mock-model) = (%+v, %v), want (%+v, true)", gotPrices, ok, prices)
	}
	if _, ok := rec.PriceOf("unknown"); ok {
		t.Error("PriceOf(unknown) = true, want false")
	}

	if !rec.RejectionUnbilled(http.StatusTooManyRequests) {
		t.Error("RejectionUnbilled(429) = false, want true")
	}
	if rec.RejectionUnbilled(http.StatusInternalServerError) {
		t.Error("RejectionUnbilled(500) = true, want false")
	}

	if got := rec.AppliedMaxTokens(ask("hi")); got != 4096 {
		t.Errorf("AppliedMaxTokens() = %d, want 4096", got)
	}
	if got := rec.MaxSearches(ask("hi")); got != 3 {
		t.Errorf("MaxSearches() = %d, want 3", got)
	}
	if !rec.ReplayableOn("mock-model", "mock-model-sibling") {
		t.Error("ReplayableOn(mock-model, mock-model-sibling) = false, want true")
	}
	if rec.ReplayableOn("mock-model", "other") {
		t.Error("ReplayableOn(mock-model, other) = true, want false")
	}

	// Verify PrepareHistoryFor honours forwarded ReasoningReplayer through Record.
	history := []llm.Message{{
		Role:       llm.RoleAssistant,
		Provenance: &llm.AssistantProvenance{Provider: "rich", Model: "mock-model"},
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "thought"},
			llm.TextBlock{Text: "answer"},
		},
	}}
	adapted, drops := llm.PrepareHistoryFor(history, rec, "mock-model-sibling")
	if len(drops) != 0 || len(adapted[0].Content) != 2 {
		t.Errorf("PrepareHistoryFor dropped replayable reasoning: drops=%+v content=%+v", drops, adapted[0].Content)
	}

	s, err := rec.Stream(context.Background(), ask("hi"))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	reporter, ok := s.(budget.UsageReporter)
	if !ok {
		t.Fatalf("recordingStream does not implement budget.UsageReporter")
	}
	u, ok := reporter.UsageSoFar()
	if !ok || u.InputTokens != 42 {
		t.Errorf("UsageSoFar() = (%+v, %v), want ({InputTokens:42}, true)", u, ok)
	}
	drain(t, s)
	_ = s.Close()
}

type minimalWithOutputCap struct {
	scripted
}

func (m *minimalWithOutputCap) Capability(model string) (llm.Capability, bool) {
	if model != "mock-model" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:        "scripted",
		Model:           model,
		ContextWindow:   8192,
		MaxOutputTokens: 2048,
	}, true
}

func TestRecordMinimalProviderFallbacks(t *testing.T) {
	live := &minimalWithOutputCap{scripted: scripted{turns: []Turn{textTurn("hi", llm.StopEndTurn)}}}
	rec := NewRecord(live)

	if rec.AttemptGateSupported() {
		t.Error("AttemptGateSupported() = true for minimal provider, want false")
	}
	if _, ok := rec.PriceOf("mock-model"); ok {
		t.Error("PriceOf() = true for minimal provider, want false")
	}
	if rec.RejectionUnbilled(http.StatusTooManyRequests) {
		t.Error("RejectionUnbilled() = true for minimal provider, want false")
	}
	if got := rec.MaxSearches(ask("hi")); got != 0 {
		t.Errorf("MaxSearches() = %d for minimal provider, want 0", got)
	}
	if !rec.ReplayableOn("mock-model", "mock-model") {
		t.Error("ReplayableOn(same, same) = false for minimal provider, want true")
	}
	if rec.ReplayableOn("mock-model", "other") {
		t.Error("ReplayableOn(a, b) = true for minimal provider, want false")
	}

	reqWithMax := ask("hi")
	reqWithMax.MaxTokens = 512
	if got := rec.AppliedMaxTokens(reqWithMax); got != 512 {
		t.Errorf("AppliedMaxTokens(MaxTokens=512) = %d, want 512", got)
	}
	if got := rec.AppliedMaxTokens(ask("hi")); got != 2048 {
		t.Errorf("AppliedMaxTokens(MaxTokens=0) = %d, want Capability.MaxOutputTokens (2048)", got)
	}
	if got := rec.AppliedMaxTokens(llm.Request{Model: "unknown"}); got != 0 {
		t.Errorf("AppliedMaxTokens(unknown) = %d, want 0", got)
	}
	// AppliedMaxTokens must query inner.Capability directly without mutating fixture.Capabilities.
	if caps := rec.Fixture().Capabilities; len(caps) != 0 {
		t.Errorf("AppliedMaxTokens polluted Fixture().Capabilities: %+v", caps)
	}

	s, err := rec.Stream(context.Background(), ask("hi"))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	reporter, ok := s.(budget.UsageReporter)
	if !ok {
		t.Fatalf("stream %T does not implement budget.UsageReporter", s)
	}
	if u, ok := reporter.UsageSoFar(); ok || u != (llm.Usage{}) {
		t.Errorf("UsageSoFar() = (%+v, %v) for minimal stream, want zero/false", u, ok)
	}
	drain(t, s)
	_ = s.Close()
}

func TestRecordWorksWithBudgetProviderInBothOrders(t *testing.T) {
	prices := testPrices()

	t.Run("budget_wraps_record", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := transport.New("rich", server.URL, nil)
		live := &richProvider{
			capability: llm.Capability{
				Provider:        "rich",
				Model:           "mock-model",
				ContextWindow:   32768,
				MaxOutputTokens: 8192,
			},
			attemptGated:  true,
			prices:        map[string]budget.Prices{"mock-model": prices},
			unbilledCodes: map[int]bool{http.StatusTooManyRequests: true},
			appliedTokens: 1024,
			maxSearches:   1,
			client:        client,
			turns: []Turn{
				textTurn("first", llm.StopEndTurn),
				textTurn("aborted", llm.StopEndTurn),
			},
			partialUsage: llm.Usage{InputTokens: 100},
			hasPartial:   true,
		}
		rec := NewRecord(live)
		ledger, err := budget.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), 1_000_000_000)
		if err != nil {
			t.Fatal(err)
		}
		bp := &budget.Provider{Inner: rec, Ledger: ledger}

		// Turn 1: 429 (unbilled, released) followed by 200 OK (settled).
		s, err := bp.Stream(context.Background(), ask("hello"))
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		drain(t, s)
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		snap, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantCost := int64(11*1_000 + 22*2_000)
		if snap.Settled != 1 || snap.SpentNanoUSD != wantCost || snap.RetainedAttempts != 0 || len(snap.InFlight) != 0 {
			t.Fatalf("after turn 1: snapshot = %+v, want 1 settled (%d), 0 retained (429 unbilled)", snap, wantCost)
		}
		if len(rec.Fixture().Turns) != 1 {
			t.Fatalf("recorded %d turn(s), want 1", len(rec.Fixture().Turns))
		}

		// Turn 2: closed before Response(), so budgetStream uses UsageSoFar() via recordingStream.
		s2, err := bp.Stream(context.Background(), ask("cut short"))
		if err != nil {
			t.Fatalf("Stream 2: %v", err)
		}
		if err := s2.Close(); err != nil {
			t.Fatalf("Close 2: %v", err)
		}
		snap2, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// partialBound = 100*1000 (prompt) + 1024*2000 (appliedTokens) + 1*10_000_000 (search) = 12_148_000.
		wantPartialBound := int64(100*1_000 + 1024*2_000 + 10_000_000)
		if snap2.RetainedAttempts != 1 || snap2.RetainedNanoUSD != wantPartialBound {
			t.Fatalf("after aborted turn 2: retained=%d (%d nano-USD), want 1 (%d nano-USD from partial UsageSoFar)",
				snap2.RetainedAttempts, snap2.RetainedNanoUSD, wantPartialBound)
		}
	})

	t.Run("record_wraps_budget", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := transport.New("rich", server.URL, nil)
		live := &richProvider{
			capability: llm.Capability{
				Provider:        "rich",
				Model:           "mock-model",
				ContextWindow:   32768,
				MaxOutputTokens: 8192,
			},
			attemptGated:  true,
			prices:        map[string]budget.Prices{"mock-model": prices},
			appliedTokens: 1024,
			replayable: func(fromModel, toModel string) bool {
				return fromModel == "mock-model" && toModel == "mock-model-sibling"
			},
			client: client,
			turns: []Turn{
				textTurn("ok", llm.StopEndTurn),
				textTurn("canceled-before-response", llm.StopEndTurn),
			},
			partialUsage: llm.Usage{InputTokens: 100},
			hasPartial:   true,
		}
		ledger, err := budget.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), 1_000_000_000)
		if err != nil {
			t.Fatal(err)
		}
		bp := &budget.Provider{Inner: live, Ledger: ledger}
		rec := NewRecord(bp)

		if gotPrices, ok := rec.PriceOf("mock-model"); !ok || !reflect.DeepEqual(gotPrices, prices) {
			t.Fatalf("Record(budget.Provider).PriceOf = (%+v, %v), want (%+v, true)", gotPrices, ok, prices)
		}
		if !rec.ReplayableOn("mock-model", "mock-model-sibling") {
			t.Fatal("Record(budget.Provider).ReplayableOn did not forward inner rule")
		}

		// Normal turn settles ledger and records turn.
		s, err := rec.Stream(context.Background(), ask("hello"))
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		drain(t, s)
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if len(rec.Fixture().Turns) != 1 {
			t.Fatalf("recorded %d turn(s), want 1", len(rec.Fixture().Turns))
		}

		// Canceled before Response(): recordingStream calls inner budgetStream.Response()
		// first so the ledger reconciles its reservation without recording a turn.
		ctx, cancel := context.WithCancel(context.Background())
		s2, err := rec.Stream(ctx, ask("cancel me"))
		if err != nil {
			t.Fatalf("Stream 2: %v", err)
		}
		for {
			_, err := s2.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next 2: %v", err)
			}
		}
		cancel()
		if _, err := s2.Response(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Response after cancel = %v, want context.Canceled", err)
		}
		snap, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.InFlight) != 0 || snap.RetainedAttempts != 1 {
			t.Fatalf("after canceled Response: snapshot = %+v, want reservation reconciled (0 in-flight, 1 retained)", snap)
		}
		if len(rec.Fixture().Turns) != 1 {
			t.Fatalf("canceled Response recorded a turn: %+v", rec.Fixture().Turns)
		}
	})
}

func TestRecordSkipsCancellationAndRefusesToSettleCanceledStream(t *testing.T) {
	t.Run("pre_canceled_context_does_not_call_inner_or_record", func(t *testing.T) {
		live := &richProvider{
			turns: []Turn{textTurn("never", llm.StopEndTurn)},
		}
		rec := NewRecord(live)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := rec.Stream(ctx, ask("go")); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stream error = %v, want context.Canceled", err)
		}
		if live.streamCalls.Load() != 0 {
			t.Fatalf("inner Stream called %d time(s) on canceled context, want 0", live.streamCalls.Load())
		}
		if len(rec.Fixture().Turns) != 0 {
			t.Fatalf("canceled Stream recorded turns: %+v", rec.Fixture().Turns)
		}
	})

	t.Run("cancellation_and_deadline_errors_during_stream_are_not_recorded", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "canceled", err: fmt.Errorf("aborted: %w", context.Canceled)},
			{name: "deadline_exceeded", err: fmt.Errorf("timed out: %w", context.DeadlineExceeded)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := NewRecord(&scripted{err: tc.err})
				if _, err := rec.Stream(context.Background(), ask("go")); !errors.Is(err, tc.err) {
					t.Fatalf("Stream error = %v, want %v", err, tc.err)
				}
				if len(rec.Fixture().Turns) != 0 {
					t.Fatalf("cancellation error %q was recorded: %+v", tc.name, rec.Fixture().Turns)
				}
			})
		}

		// Also verify when ctx is canceled during inner.Stream and inner returns a non-context error.
		ctx, cancel := context.WithCancel(context.Background())
		live := &richProvider{
			streamFn: func(context.Context, llm.Request) (llm.Stream, error) {
				cancel()
				return nil, errors.New("connection reset by peer")
			},
		}
		rec := NewRecord(live)
		if _, err := rec.Stream(ctx, ask("go")); err == nil {
			t.Fatal("expected error from canceled Stream")
		}
		if len(rec.Fixture().Turns) != 0 {
			t.Fatalf("error during canceled context was recorded: %+v", rec.Fixture().Turns)
		}
	})

	t.Run("canceled_recording_stream_refuses_to_settle_or_record", func(t *testing.T) {
		live := &scripted{turns: []Turn{textTurn("done", llm.StopEndTurn)}}
		rec := NewRecord(live)
		ctx, cancel := context.WithCancel(context.Background())
		s, err := rec.Stream(ctx, ask("go"))
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for {
			_, err := s.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
		}
		cancel()
		if _, err := s.Response(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Response after cancel = %v, want context.Canceled", err)
		}
		if len(rec.Fixture().Turns) != 0 {
			t.Fatalf("canceled stream recorded a turn: %+v", rec.Fixture().Turns)
		}
	})
}

func TestRecordCapabilityClonesEffortLevels(t *testing.T) {
	innerLevels := []string{"low", "medium", "high"}
	live := &richProvider{
		capability: llm.Capability{
			Provider:        "rich",
			Model:           "mock-model",
			ContextWindow:   8192,
			MaxOutputTokens: 2048,
			EffortLevels:    innerLevels,
		},
	}
	rec := NewRecord(live)

	got, ok := rec.Capability("mock-model")
	if !ok {
		t.Fatal("Capability(mock-model) = false, want true")
	}
	// Mutating the returned slice must not affect inner provider or recorded fixture.
	got.EffortLevels[0] = "caller-mutated"
	// Mutating the inner provider's slice must not affect the recorded fixture either.
	innerLevels[1] = "inner-mutated"

	fixture := rec.Fixture()
	if len(fixture.Capabilities) != 1 {
		t.Fatalf("recorded %d capabilities, want 1", len(fixture.Capabilities))
	}
	want := []string{"low", "medium", "high"}
	if !slices.Equal(fixture.Capabilities[0].EffortLevels, want) {
		t.Errorf("Fixture().Capabilities[0].EffortLevels = %v, want %v", fixture.Capabilities[0].EffortLevels, want)
	}
}
