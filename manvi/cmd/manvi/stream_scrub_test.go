package main

import (
	"bufio"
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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// streamedToken is a made-up value, watched because it is in GH_TOKEN.
const streamedToken = "ghp_madeUpForThisTest0123456789"

// envRegistry is the registry a command builds, settings from the environment
// included.
func envRegistry(t *testing.T) *flags.Registry {
	t.Helper()
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// piecewiseModel answers every request with reasoning and then text, size
// bytes to a chunk.
func piecewiseModel(t *testing.T, size int, reasoning, text string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"mock-model","object":"model","max_model_len":32768}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			b, err := json.Marshal(map[string]any{"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}})
			if err != nil {
				t.Errorf("encoding a chunk: %v", err)
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		}
		for _, part := range []struct{ field, text string }{{"reasoning_content", reasoning}, {"content", text}} {
			for rest := part.text; rest != ""; {
				n := min(size, len(rest))
				send(map[string]any{part.field: rest[:n]}, nil)
				rest = rest[n:]
			}
		}
		send(map[string]any{}, "stop")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// A whole turn on each face outside the TUI: the provider streams a watched
// value in pieces, and a reader who joins the output must not have it.
func TestAStreamedCredentialDoesNotReachAnOutputFace(t *testing.T) {
	const thought, reply = "I found " + streamedToken + " there", "The token is " + streamedToken + ", rotate it."
	wantThought := strings.ReplaceAll(thought, streamedToken, credentials.Redacted)
	wantReply := strings.ReplaceAll(reply, streamedToken, credentials.Redacted)

	repo := e2eRepo(t)
	t.Chdir(repo)
	t.Setenv("GH_TOKEN", streamedToken)
	t.Setenv("MANVI_STATE_DIR", t.TempDir())
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	t.Setenv("MANVI_LLM_PROVIDER_DEFAULT", "local")
	t.Setenv("MANVI_LLM_LOCAL_MODEL", "mock-model")

	for _, size := range []int{1, 7, 20} {
		t.Setenv("MANVI_LLM_LOCAL_BASE_URL", piecewiseModel(t, size, thought, reply))

		t.Run(fmt.Sprintf("line/%d", size), func(t *testing.T) {
			var out bytes.Buffer
			if err := runHeadless(&out, io.Discard, envRegistry(t), []string{"--chat-only", "-p", "go"}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), streamedToken) || !strings.Contains(out.String(), wantReply) {
				t.Errorf("printed %q", out.String())
			}
		})

		t.Run(fmt.Sprintf("json/%d", size), func(t *testing.T) {
			var out bytes.Buffer
			if err := runHeadless(&out, io.Discard, envRegistry(t), []string{"--chat-only", "--json", "-p", "go"}); err != nil {
				t.Fatal(err)
			}
			got := map[ui.Kind]string{}
			for line := range strings.Lines(out.String()) {
				var e ui.Event
				if err := json.Unmarshal([]byte(line), &e); err != nil {
					t.Fatalf("%q: %v", line, err)
				}
				got[e.Kind] += e.Text
			}
			if got[ui.KindText] != wantReply {
				t.Errorf("text joins to %q", got[ui.KindText])
			}
			if got[ui.KindReasoning] != wantThought {
				t.Errorf("reasoning joins to %q", got[ui.KindReasoning])
			}
		})

		t.Run(fmt.Sprintf("acp/%d", size), func(t *testing.T) {
			got := acpTurnText(t, repo)
			if got["agent_message_chunk"] != wantReply {
				t.Errorf("message joins to %q", got["agent_message_chunk"])
			}
			if got["agent_thought_chunk"] != wantThought {
				t.Errorf("thought joins to %q", got["agent_thought_chunk"])
			}
		})
	}
}

// acpTurnText runs one prompt through a real ACP server and joins the text of
// its updates by kind, as a client does. What arrives after the turn's result
// is not counted: a client has stopped listening by then.
func acpTurnText(t *testing.T, cwd string) map[string]string {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := newACPServer(inR, outW, io.Discard, envRegistry(t), acpOptions{stdio: true})
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(t.Context())
		_ = outW.Close()
	}()
	send := func(id int, method string, params map[string]any) {
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	reader := bufio.NewReader(outR)
	send(1, "session/new", map[string]any{"cwd": cwd})
	id := acpResult(t, readJSONLine(t, reader))["sessionId"]
	send(2, "session/prompt", map[string]any{
		"sessionId": id, "prompt": []map[string]any{{"type": "text", "text": "go"}},
	})
	got := map[string]string{}
	for {
		frame := readJSONLine(t, reader)
		if frame["method"] != "session/update" {
			acpResult(t, frame)
			break
		}
		update := frame["params"].(map[string]any)["update"].(map[string]any)
		if content, ok := update["content"].(map[string]any); ok {
			got[update["sessionUpdate"].(string)] += content["text"].(string)
		}
	}
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return got
}

// What the ACP sink keeps back reaches the client before the event after it,
// before the prompt's result however the turn ends, and once when events come
// from several goroutines.
func TestACPReleasesTextThatWaited(t *testing.T) {
	watching := credentials.NewScrubber()
	t.Cleanup(watching.Close)
	watching.WatchValue(streamedToken, "TEST")

	var out bytes.Buffer
	srv := newACPServer(strings.NewReader(""), &out, io.Discard, nil, acpOptions{stdio: true})
	sink := &acpSink{server: srv, sessionID: "s"}
	sink.watch(watching)
	sink.Emit(ui.Event{Kind: ui.KindText, Text: "ends ghp_"})
	sink.Emit(ui.Event{Kind: ui.KindToolStart, Tool: "read"})
	if text, tool := strings.Index(out.String(), `"ghp_"`), strings.Index(out.String(), `"tool_call"`); text < 0 || tool < text {
		t.Errorf("order: %s", out.String())
	}

	out.Reset()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			agent := fmt.Sprintf("kid-%d", i)
			for _, b := range []byte("x " + streamedToken + " y") {
				sink.Emit(ui.Event{Kind: ui.KindText, Agent: agent, Text: string(b)})
			}
		})
	}
	wg.Wait()
	sink.flush()
	if n := strings.Count(out.String(), credentials.Redacted); n != 4 {
		t.Errorf("%d of 4 values redacted: %s", n, out.String())
	}

	for name, turnErr := range map[string]error{"failed": errors.New("the provider went away"), "cancelled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			srv := newACPServer(strings.NewReader(""), &out, io.Discard, nil, acpOptions{stdio: true})
			srv.runTurn = func(_ context.Context, sess *acpSession, _ string, sink ui.Sink, _ ui.Approver) (acpTurnResult, error) {
				sess.sink.watch(watching)
				sink.Emit(ui.Event{Kind: ui.KindText, Text: "ends ghp_"})
				return acpTurnResult{}, turnErr
			}
			srv.sessions["s"] = &acpSession{id: "s", sink: &acpSink{server: srv, sessionID: "s"}}
			srv.handleSessionPrompt(t.Context(), json.RawMessage("7"), json.RawMessage(`{"sessionId":"s","prompt":[{"type":"text","text":"go"}]}`))
			srv.wg.Wait()
			if text, result := strings.Index(out.String(), `"ghp_"`), strings.Index(out.String(), `"id":7`); text < 0 || result < text {
				t.Errorf("order: %s", out.String())
			}
		})
	}
}

// A thought without text sends the client nothing, so the reply on either side
// of it is one text there.
func TestACPDoesNotReleaseAValueAtAnEmptyThought(t *testing.T) {
	watching := credentials.NewScrubber()
	t.Cleanup(watching.Close)
	watching.WatchValue(streamedToken, "TEST")
	for _, tc := range []struct {
		streamed, between ui.Kind
		state             ui.ReasoningState
		update            string
	}{
		{ui.KindText, ui.KindReasoning, "", "agent_message_chunk"},
		{ui.KindText, ui.KindReasoning, ui.ReasoningStarted, "agent_message_chunk"},
		{ui.KindReasoning, ui.KindText, "", "agent_thought_chunk"},
		{ui.KindReasoning, ui.KindReasoning, "", "agent_thought_chunk"},
		{ui.KindReasoning, ui.KindReasoning, ui.ReasoningOmitted, "agent_thought_chunk"},
	} {
		for cut := 1; cut < len(streamedToken); cut++ {
			var out bytes.Buffer
			sink := &acpSink{server: newACPServer(strings.NewReader(""), &out, io.Discard, nil, acpOptions{stdio: true}), sessionID: "s"}
			sink.watch(watching)
			sink.Emit(ui.Event{Kind: tc.streamed, Text: "k " + streamedToken[:cut]})
			sink.Emit(ui.Event{Kind: tc.between, ReasoningState: tc.state})
			sink.Emit(ui.Event{Kind: tc.streamed, Text: streamedToken[cut:] + " z"})
			sink.Emit(ui.Event{Kind: ui.KindTurnEnd})
			var got strings.Builder
			for line := range strings.Lines(out.String()) {
				var frame struct {
					Params struct {
						Update struct {
							SessionUpdate string `json:"sessionUpdate"`
							Content       struct{ Text string }
						}
					}
				}
				if err := json.Unmarshal([]byte(line), &frame); err != nil {
					t.Fatal(err)
				}
				if frame.Params.Update.SessionUpdate == tc.update {
					got.WriteString(frame.Params.Update.Content.Text)
				}
			}
			if got.String() != "k "+credentials.Redacted+" z" {
				t.Fatalf("%s around %s, cut at %d: %q", tc.streamed, tc.between, cut, got.String())
			}
		}
	}
}
