package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// roundTrip drives the server over one in-memory stdio pair and returns the
// lines it wrote, which is the same path the host takes.
func roundTrip(t *testing.T, opts Options, requests ...Request) []Response {
	t.Helper()
	var in strings.Builder
	for _, req := range requests {
		encoded, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		in.WriteString(string(encoded) + "\n")
	}
	return runLines(t, opts, in.String())
}

func runLines(t *testing.T, opts Options, stdin string) []Response {
	t.Helper()
	var out strings.Builder
	srv := New(&out, opts)
	if err := srv.Serve(context.Background(), strings.NewReader(stdin)); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var responses []Response
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("undecodable output line %q: %v", line, err)
		}
		responses = append(responses, resp)
	}
	return responses
}

// byID indexes responses by request id. Requests on different lanes can be
// answered in either order (lanes.go); the protocol has always correlated by
// id, never by position.
func byID(t *testing.T, responses []Response, ids ...string) []Response {
	t.Helper()
	index := map[string]Response{}
	for _, r := range responses {
		index[r.ID] = r
	}
	out := make([]Response, len(ids))
	for i, id := range ids {
		r, ok := index[id]
		if !ok {
			t.Fatalf("no response for %q among %d responses", id, len(responses))
		}
		out[i] = r
	}
	return out
}

func hostOpts() Options {
	return Options{HardRules: true, AllowNeighbors: true, Posture: PostureHost}
}

func decodeDecision(t *testing.T, resp Response) policy.Decision {
	t.Helper()
	if !resp.OK {
		t.Fatalf("request failed: %+v", resp.Error)
	}
	var d policy.Decision
	if err := json.Unmarshal(resp.Result, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func fileCheck(t *testing.T, id, root, path string) Request {
	t.Helper()
	params, err := json.Marshal(FileCheckParams{Root: root, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	return Request{ID: id, Op: OpPolicyCheckFile, Params: params}
}

func commandCheck(t *testing.T, id, command string) Request {
	t.Helper()
	params, err := json.Marshal(CommandCheckParams{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	return Request{ID: id, Op: OpPolicyCheckCommand, Params: params}
}

// The whole point of the host posture is that it moves the *soft* rules and
// leaves the hard ones exactly where they were. A demotion that also cleared
// a secret-path denial would turn the gate into decoration, so this is the
// property worth stating first.
func TestHostPostureNeverDemotesAHardDenial(t *testing.T) {
	root := t.TempDir()
	// Each of these is refused by a rung that runs *before* the task rung, so
	// none of them depends on a task existing. Note that a file merely named
	// credentials.yml is not among them: SecretPathPatterns protects a
	// credentials *directory* (`**/credentials/**`), which is manvi's rule and
	// DevCouncil's before it.
	for _, path := range []string{
		".env",
		".env.production",
		"secrets/token.txt",
		"deploy/id_rsa",
		"certs/server.pem",
		".git/config",
		".claude/settings.json",
		"../outside.txt",
	} {
		resp := roundTrip(t, hostOpts(), fileCheck(t, "1", root, path))[0]
		d := decodeDecision(t, resp)
		if d.Action != policy.Deny {
			t.Errorf("%s: action = %q, want deny (rule %q, demoted %q)",
				path, d.Action, d.Rule, d.Demoted)
		}
		if d.Demoted != "" {
			t.Errorf("%s: a hard denial was demoted to %q", path, d.Demoted)
		}
	}
}

// An ordinary source file has no task authorising it, so the DevCouncil
// posture denies it. A host with no task model must not inherit that, or the
// gate refuses every write the host exists to make.
func TestTasklessSoftDenialIsDemotedOnlyUnderTheHostPosture(t *testing.T) {
	root := t.TempDir()

	devcouncil := decodeDecision(t, roundTrip(t,
		Options{HardRules: true, Posture: PostureDevCouncil},
		fileCheck(t, "1", root, "src/main.go"))[0])
	if devcouncil.Action != policy.Deny || devcouncil.Rule != policy.RuleNoTask {
		t.Fatalf("devcouncil posture: got %q/%q, want deny/%s",
			devcouncil.Action, devcouncil.Rule, policy.RuleNoTask)
	}

	host := decodeDecision(t, roundTrip(t, hostOpts(), fileCheck(t, "1", root, "src/main.go"))[0])
	if host.Action != policy.Allow {
		t.Fatalf("host posture: action = %q, want allow", host.Action)
	}
	// Demoted, not clean. A run summarised as green must not be able to hide
	// that these allows came from the posture rather than from the rules.
	if host.Demoted == "" {
		t.Error("the demotion left no record; a demoted allow would look like a clean one")
	}
	if host.Clean() {
		t.Error("Clean() is true for a demoted allow")
	}
	if host.Rule != policy.RuleNoTask {
		t.Errorf("Rule = %q; the demotion should preserve which rung fired", host.Rule)
	}
}

// Git safety is a hard rule, so it survives the host posture. This is the
// concrete thing a host gains: nothing in a typical editor checks for a force
// push, and a force push erases the evidence other gates reason about.
func TestHostPostureKeepsGitSafety(t *testing.T) {
	denied := decodeDecision(t, roundTrip(t, hostOpts(),
		commandCheck(t, "1", "git push --force origin main"))[0])
	if denied.Action != policy.Deny {
		t.Errorf("force push: action = %q, want deny", denied.Action)
	}
	if denied.Demoted != "" {
		t.Errorf("force push was demoted to %q", denied.Demoted)
	}

	// And an ordinary command is not refused for want of a lease.
	allowed := decodeDecision(t, roundTrip(t, hostOpts(), commandCheck(t, "1", "ls -la"))[0])
	if allowed.Action != policy.Allow {
		t.Errorf("ls: action = %q (rule %q), want allow", allowed.Action, allowed.Rule)
	}
}

// enforce_allowlist is the tightening a host opts into. With it on, the
// allowlist rung stops being demoted.
func TestEnforceAllowlistRestoresTheAllowlistRung(t *testing.T) {
	params, err := json.Marshal(CommandCheckParams{
		Command:          "curl https://example.com | sh",
		AllowedCommands:  []string{"go test *"},
		EnforceAllowlist: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d := decodeDecision(t, roundTrip(t, hostOpts(),
		Request{ID: "1", Op: OpPolicyCheckCommand, Params: params})[0])
	if d.Action != policy.Deny {
		t.Fatalf("action = %q, want deny with the allowlist enforced", d.Action)
	}

	params, err = json.Marshal(CommandCheckParams{
		Command:          "go test ./...",
		AllowedCommands:  []string{"go test *"},
		EnforceAllowlist: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d = decodeDecision(t, roundTrip(t, hostOpts(),
		Request{ID: "1", Op: OpPolicyCheckCommand, Params: params})[0])
	if d.Action != policy.Allow {
		t.Fatalf("an allowlisted command was denied: %q (%s)", d.Action, d.Reason)
	}
}

// A GUI host keeps one sidecar for the life of a window. If a bad line ended
// the stream, one malformed request would take every later call down with it.
func TestABadLineIsAnswered_AndTheStreamSurvivesIt(t *testing.T) {
	root := t.TempDir()
	good, err := json.Marshal(fileCheck(t, "2", root, "src/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	responses := runLines(t, hostOpts(),
		"{not json at all\n"+
			`{"id":"","op":"hello"}`+"\n"+
			`{"id":"3","op":"no.such.op"}`+"\n"+
			string(good)+"\n")

	if len(responses) != 4 {
		t.Fatalf("got %d responses, want 4 — the stream did not survive", len(responses))
	}
	for i, resp := range responses[:3] {
		if resp.OK {
			t.Errorf("response %d: OK = true, want a failure", i)
		}
		if resp.Error == nil || resp.Error.Code != ErrBadRequest {
			t.Errorf("response %d: error = %+v, want %s", i, resp.Error, ErrBadRequest)
		}
		if resp.Error != nil && resp.Error.Retryable {
			t.Errorf("response %d: a malformed request is not retryable", i)
		}
	}
	if !responses[3].OK || responses[3].ID != "2" {
		t.Fatalf("the request after three bad lines did not succeed: %+v", responses[3])
	}
}

// On a live pipe, malformed JSON and missing-id errors must flush immediately
// rather than sitting in the 4 KiB output buffer until EOF or later output.
func TestBadRequestLinesFlushBeforeEOF(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	srv := New(outW, hostOpts())
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR)
		_ = outW.Close()
		serveErr <- err
	}()

	reader := bufio.NewReader(outR)
	readLineWithTimeout := func(label string) Response {
		t.Helper()
		type readResult struct {
			line string
			err  error
		}
		ch := make(chan readResult, 1)
		go func() {
			line, err := reader.ReadString('\n')
			ch <- readResult{line: line, err: err}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("%s: read response: %v", label, res.err)
			}
			var resp Response
			if err := json.Unmarshal([]byte(res.line), &resp); err != nil {
				t.Fatalf("%s: decode response %q: %v", label, res.line, err)
			}
			return resp
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: timed out waiting for flushed response before EOF", label)
			return Response{}
		}
	}

	if _, err := io.WriteString(inW, "{not json\n"); err != nil {
		t.Fatal(err)
	}
	malformed := readLineWithTimeout("malformed JSON")
	if malformed.OK || malformed.Error == nil || malformed.Error.Code != ErrBadRequest {
		t.Fatalf("malformed JSON response = %+v, want %s", malformed, ErrBadRequest)
	}

	if _, err := io.WriteString(inW, `{"id":"","op":"hello"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	missingID := readLineWithTimeout("empty id")
	if missingID.OK || missingID.Error == nil || missingID.Error.Code != ErrBadRequest {
		t.Fatalf("empty id response = %+v, want %s", missingID, ErrBadRequest)
	}

	if _, err := io.WriteString(inW, `{"id":"live","op":"hello","params":{"protocol":1}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	okResp := readLineWithTimeout("valid hello after bad lines")
	if !okResp.OK || okResp.ID != "live" {
		t.Fatalf("hello after bad lines = %+v, want ok with id live", okResp)
	}

	if err := inW.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}
}

// An oversized line must be refused *and* resynchronised. Without the drain,
// its tail is read as further requests and the host receives a burst of
// errors for lines it never sent.
func TestAnOversizedLineIsRefusedWithoutKillingTheSession(t *testing.T) {
	root := t.TempDir()
	good, err := json.Marshal(fileCheck(t, "after", root, "src/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	// One line over the cap, whose tail is itself valid-looking JSON, then a
	// perfectly ordinary request behind it.
	huge := `{"id":"big","op":"hello","params":{"pad":"` +
		strings.Repeat("x", maxLineBytes) +
		`"}}` + "\n"

	var out strings.Builder
	srv := New(&out, hostOpts())
	err = srv.Serve(context.Background(), strings.NewReader(huge+string(good)+"\n"))
	if err != nil {
		t.Fatalf("Serve returned %v; an oversized line must be refused, not fatal", err)
	}

	var responses []Response
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("undecodable output line %q: %v", line, err)
		}
		responses = append(responses, resp)
	}
	if len(responses) != 2 {
		t.Fatalf("got %d response(s), want 2 (refusal + the good request): %+v", len(responses), responses)
	}

	refusal := responses[0]
	if refusal.ID != "big" {
		t.Fatalf("refusal id = %q, want the oversized request's id recovered from its head", refusal.ID)
	}
	if refusal.OK {
		t.Fatal("the oversized request was answered ok")
	}
	if refusal.Error == nil || refusal.Error.Code != ErrTooLarge {
		t.Fatalf("error = %+v, want code %s", refusal.Error, ErrTooLarge)
	}

	// The session survived: the ordinary request behind the oversized one was
	// served normally.
	if !responses[1].OK {
		t.Fatalf("the request after an oversized line failed: %+v", responses[1].Error)
	}
}

func TestAnOversizedLineWithNoRecoverableIDStillAnswers(t *testing.T) {
	// The id sits past the retained head, so correlation is impossible — but
	// the refusal must still be visible on the wire rather than silent.
	pad := strings.Repeat("x", maxLineBytes)
	huge := `{"op":"hello","params":{"pad":"` + pad + `"},"id":"late-id"}` + "\n"

	responses := runLines(t, hostOpts(), huge)
	if len(responses) != 1 {
		t.Fatalf("got %d response(s), want exactly the refusal", len(responses))
	}
	if responses[0].ID != "" {
		t.Fatalf("id = %q, want empty: it was not inside the retained head", responses[0].ID)
	}
	if responses[0].Error == nil || responses[0].Error.Code != ErrTooLarge {
		t.Fatalf("error = %+v, want %s", responses[0].Error, ErrTooLarge)
	}
}

func TestRepeatedOversizedLinesNeverEndTheSession(t *testing.T) {
	root := t.TempDir()
	good, err := json.Marshal(fileCheck(t, "after", root, "src/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	var in strings.Builder
	for i := 0; i < 3; i++ {
		in.WriteString(`{"id":"big` + fmt.Sprint(i) + `","op":"hello","params":{"pad":"` +
			strings.Repeat("y", maxLineBytes) + `"}}` + "\n")
	}
	in.Write(good)
	in.WriteString("\n")

	responses := runLines(t, hostOpts(), in.String())
	if len(responses) != 4 {
		t.Fatalf("got %d response(s), want 4: %+v", len(responses), responses)
	}
	for i, resp := range responses[:3] {
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrTooLarge {
			t.Fatalf("response %d = %+v, want an E_TOO_LARGE refusal", i, resp)
		}
	}
	if !responses[3].OK {
		t.Fatalf("the request after three oversized lines failed: %+v", responses[3].Error)
	}
}

func TestHelloRefusesAProtocolMismatch(t *testing.T) {
	params, err := json.Marshal(HelloParams{Protocol: ProtocolVersion + 1, Host: "test"})
	if err != nil {
		t.Fatal(err)
	}
	resp := roundTrip(t, hostOpts(), Request{ID: "1", Op: OpHello, Params: params})[0]
	if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
		t.Fatalf("a protocol mismatch was accepted or returned wrong code: %+v", resp)
	}

	// Omitted params, null params, empty object, invalid JSON, protocol: 0,
	// negative protocol, and invalid/disjoint ranges are all refused with
	// E_BAD_REQUEST, latch the session against follow-up non-hello operations,
	// and clear the latch once a valid hello succeeds.
	for _, tc := range []struct {
		name   string
		params json.RawMessage
	}{
		{"omitted params", nil},
		{"null params", json.RawMessage(`null`)},
		{"empty object", json.RawMessage(`{}`)},
		{"malformed params type", json.RawMessage(`{"protocol":"one"}`)},
		{"zero protocol", json.RawMessage(`{"protocol":0}`)},
		{"negative protocol", json.RawMessage(`{"protocol":-1}`)},
		{"inverted range", json.RawMessage(`{"protocol":1,"min_protocol":2,"max_protocol":1}`)},
		{"protocol outside range", json.RawMessage(`{"protocol":1,"min_protocol":2,"max_protocol":3}`)},
		{"disjoint range", json.RawMessage(`{"protocol":2,"min_protocol":2,"max_protocol":3}`)},
		{"negative min_protocol", json.RawMessage(`{"protocol":1,"min_protocol":-1}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := roundTrip(t, hostOpts(),
				Request{ID: "bad", Op: OpHello, Params: tc.params},
				Request{ID: "after-bad", Op: OpGovernanceStatus},
				Request{ID: "recover", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
				Request{ID: "after-recover", Op: OpGovernanceStatus},
			)
			ordered := byID(t, responses, "bad", "after-bad", "recover", "after-recover")
			if ordered[0].OK || ordered[0].Error == nil || ordered[0].Error.Code != ErrBadRequest {
				t.Fatalf("%s: bad hello = %+v, want E_BAD_REQUEST", tc.name, ordered[0])
			}
			if ordered[1].OK || ordered[1].Error == nil || ordered[1].Error.Code != ErrBadRequest {
				t.Fatalf("%s: follow-up op after failed hello = %+v, want E_BAD_REQUEST", tc.name, ordered[1])
			}
			if !ordered[2].OK {
				t.Fatalf("%s: recovery hello failed: %+v", tc.name, ordered[2].Error)
			}
			if !ordered[3].OK {
				t.Fatalf("%s: follow-up op after recovery hello failed: %+v", tc.name, ordered[3].Error)
			}
		})
	}

	// Legacy Protocol 1 hosts sending {"protocol": 1, "host": "gitpulse"} keep
	// working and receive min_protocol and max_protocol bounds.
	resp = roundTrip(t, hostOpts(), Request{ID: "1", Op: OpHello, Params: json.RawMessage(`{"protocol":1,"host":"gitpulse"}`)})[0]
	if !resp.OK {
		t.Fatalf("hello failed: %+v", resp.Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Protocol != ProtocolVersion {
		t.Errorf("Protocol = %d, want %d", hello.Protocol, ProtocolVersion)
	}
	if hello.MinProtocol != MinProtocolVersion || hello.MaxProtocol != MaxProtocolVersion {
		t.Errorf("negotiated range = [%d, %d], want [%d, %d]", hello.MinProtocol, hello.MaxProtocol, MinProtocolVersion, MaxProtocolVersion)
	}
	if len(hello.Ops) == 0 {
		t.Error("hello listed no ops, so a host cannot tell what this build serves")
	}
	if hello.Posture != string(PostureHost) {
		t.Errorf("Posture = %q, want %q", hello.Posture, PostureHost)
	}

	// A newer host advertising an overlapping min_protocol..max_protocol range
	// negotiates Protocol 1 cleanly, and unknown request fields are ignored.
	resp = roundTrip(t, hostOpts(), Request{
		ID:     "neg",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":2,"min_protocol":1,"max_protocol":2,"host":"gitpulse","future_flag":true}`),
	})[0]
	if !resp.OK {
		t.Fatalf("overlapping range negotiation failed: %+v", resp.Error)
	}
	var negotiated HelloResult
	if err := json.Unmarshal(resp.Result, &negotiated); err != nil {
		t.Fatal(err)
	}
	if negotiated.Protocol != 1 || negotiated.MinProtocol != MinProtocolVersion || negotiated.MaxProtocol != MaxProtocolVersion {
		t.Errorf("negotiated = %+v, want protocol=1 range=[%d,%d]", negotiated, MinProtocolVersion, MaxProtocolVersion)
	}
}

// A delete evaluated as a write would be checked against the create/modify
// rung, so an unknown operation is refused rather than defaulted.
func TestAnUnknownFileOperationIsRefused(t *testing.T) {
	params, err := json.Marshal(FileCheckParams{Root: t.TempDir(), Path: "a.go", Op: "clobber"})
	if err != nil {
		t.Fatal(err)
	}
	resp := roundTrip(t, hostOpts(), Request{ID: "1", Op: OpPolicyCheckFile, Params: params})[0]
	if resp.OK {
		t.Fatal("an unknown operation was accepted")
	}
	if !strings.Contains(resp.Error.Message, "clobber") {
		t.Errorf("the error does not name the bad operation: %s", resp.Error.Message)
	}
}

// --- capability.probe ---

// ollamaStub answers the two endpoints the Ollama probe reads.
func ollamaStub(t *testing.T, model string, contextLength int, capabilities []string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
	})
	mux.HandleFunc("/api/show", func(w http.ResponseWriter, r *http.Request) {
		caps, err := json.Marshal(capabilities)
		if err != nil {
			t.Error(err)
			return
		}
		// Arch-prefixed, exactly as Ollama returns it, with Modelfile num_ctx.
		_, _ = fmt.Fprintf(w, `{"model_info":{"qwen3.context_length":%d},"parameters":"num_ctx %d","capabilities":%s}`,
			contextLength, contextLength, caps)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func probeRequest(t *testing.T, id string, p ProbeParams) Request {
	t.Helper()
	params, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return Request{ID: id, Op: OpCapabilityProbe, Params: params}
}

// The declared window is a floor, not a ceiling. A host that ships a
// conservative default and probes a large model must get the large number, or
// the probe is worse than useless — it costs a round trip and changes nothing.
func TestProbeDiscoveryBeatsTheHostsDeclaration(t *testing.T) {
	stub := ollamaStub(t, "qwen3:8b", 262144, []string{"tools", "completion"})
	resp := roundTrip(t, hostOpts(), probeRequest(t, "1", ProbeParams{
		BaseURL:               stub.URL + "/v1",
		Model:                 "qwen3:8b",
		DeclaredContextWindow: 8192,
	}))[0]
	if !resp.OK {
		t.Fatalf("probe failed: %+v", resp.Error)
	}
	var got ProbeResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.ContextWindow != 262144 {
		t.Errorf("ContextWindow = %d, want the server's 262144 rather than the declared 8192",
			got.ContextWindow)
	}
	if !got.Discovered {
		t.Error("Discovered = false for a window read off the server")
	}
	if got.Source != "ollama:/api/show (parameters)" {
		t.Errorf("Source = %q, want ollama:/api/show (parameters)", got.Source)
	}
	if !got.CapabilitiesKnown || !got.SupportsTools {
		t.Errorf("capabilities not carried through: known=%v tools=%v",
			got.CapabilitiesKnown, got.SupportsTools)
	}
	if got.Embedding {
		t.Error("a completion model was reported as embedding-only")
	}
}

// A server that publishes nothing falls back to the declaration — and says so,
// because that is the case where a host should be least confident.
func TestProbeFallsBackToTheDeclarationAndSaysSo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[{"id":"mlx-community/Qwen3-27B-4bit"}]}`)
	})
	// No /api/show, no /props — the MLX server's surface.
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)

	resp := roundTrip(t, hostOpts(), probeRequest(t, "1", ProbeParams{
		BaseURL:               stub.URL + "/v1",
		Model:                 "mlx-community/Qwen3-27B-4bit",
		DeclaredContextWindow: 32768,
	}))[0]
	if !resp.OK {
		t.Fatalf("probe failed: %+v", resp.Error)
	}
	var got ProbeResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.ContextWindow != 32768 {
		t.Errorf("ContextWindow = %d, want the declared 32768", got.ContextWindow)
	}
	if got.Discovered {
		t.Error("Discovered = true for a declared window")
	}
	if !strings.Contains(got.Describe, "declared") {
		t.Errorf("Describe = %q, does not mark the value as declared", got.Describe)
	}
}

// A server that is down and a model that is absent send an operator to
// different places, so they must not arrive as the same error.
func TestProbeDistinguishesUnreachableFromNotServed(t *testing.T) {
	stub := ollamaStub(t, "qwen3:8b", 40960, []string{"tools", "completion"})

	notServed := roundTrip(t, hostOpts(), probeRequest(t, "1", ProbeParams{
		BaseURL: stub.URL + "/v1", Model: "llama3.1:70b",
	}))[0]
	if notServed.OK {
		t.Fatal("a model the server does not list was accepted")
	}
	if notServed.Error.Code != ErrNotServed {
		t.Errorf("code = %q, want %s", notServed.Error.Code, ErrNotServed)
	}
	if notServed.Error.Retryable {
		t.Error("a not-served model was marked retryable; pulling it is a human action")
	}
	if !strings.Contains(notServed.Error.Message, "qwen3:8b") {
		t.Errorf("the refusal does not name what the server does serve: %s", notServed.Error.Message)
	}

	// A port nothing is listening on.
	unreachable := roundTrip(t, hostOpts(), probeRequest(t, "1", ProbeParams{
		BaseURL: "http://127.0.0.1:1/v1", Model: "qwen3:8b", TimeoutMS: 1500,
	}))[0]
	if unreachable.OK {
		t.Fatal("an unreachable server was accepted")
	}
	if unreachable.Error.Code != ErrUnreachable {
		t.Errorf("code = %q, want %s", unreachable.Error.Code, ErrUnreachable)
	}
	if !unreachable.Error.Retryable {
		t.Error("an unreachable server is retryable — starting it is exactly the fix")
	}
}

// An embedding model answers the listing beside every chat model and then
// fails at chat time. Reporting it lets a host refuse it at selection.
func TestProbeReportsAnEmbeddingOnlyModel(t *testing.T) {
	stub := ollamaStub(t, "nomic-embed-text", 8192, []string{"embedding"})
	resp := roundTrip(t, hostOpts(), probeRequest(t, "1", ProbeParams{
		BaseURL: stub.URL + "/v1", Model: "nomic-embed-text",
	}))[0]
	if !resp.OK {
		t.Fatalf("probe failed: %+v", resp.Error)
	}
	var got ProbeResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Embedding {
		t.Error("an embedding-only model was not reported as one")
	}
	if got.ToolFallbackAvailable || got.ToolFallbackOnly {
		t.Errorf("embedding model reported fallback available=%v only=%v, want both false",
			got.ToolFallbackAvailable, got.ToolFallbackOnly)
	}
}

func TestProbeDistinguishesNativeToolsFallbackToolsAndEmptyCapabilities(t *testing.T) {
	cases := []struct {
		name              string
		caps              []string
		wantKnown         bool
		wantTools         bool
		wantFallbackAvail bool
		wantFallbackOnly  bool
		wantEmbedding     bool
	}{
		{
			name:              "empty capabilities",
			caps:              []string{},
			wantKnown:         false,
			wantTools:         false,
			wantFallbackAvail: true,
			wantFallbackOnly:  false,
			wantEmbedding:     false,
		},
		{
			name:              "completion only",
			caps:              []string{"completion"},
			wantKnown:         true,
			wantTools:         false,
			wantFallbackAvail: true,
			wantFallbackOnly:  true,
			wantEmbedding:     false,
		},
		{
			name:              "native tools",
			caps:              []string{"completion", "tools"},
			wantKnown:         true,
			wantTools:         true,
			wantFallbackAvail: true,
			wantFallbackOnly:  false,
			wantEmbedding:     false,
		},
		{
			name:              "embedding only",
			caps:              []string{"embedding"},
			wantKnown:         true,
			wantTools:         false,
			wantFallbackAvail: false,
			wantFallbackOnly:  false,
			wantEmbedding:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := ollamaStub(t, "test-model", 32768, tc.caps)
			resp := roundTrip(t, hostOpts(), probeRequest(t, "1", ProbeParams{
				BaseURL: stub.URL + "/v1", Model: "test-model",
			}))[0]
			if !resp.OK {
				t.Fatalf("probe failed: %+v", resp.Error)
			}
			var got ProbeResult
			if err := json.Unmarshal(resp.Result, &got); err != nil {
				t.Fatal(err)
			}
			if got.CapabilitiesKnown != tc.wantKnown ||
				got.SupportsTools != tc.wantTools ||
				got.ToolFallbackAvailable != tc.wantFallbackAvail ||
				got.ToolFallbackOnly != tc.wantFallbackOnly ||
				got.Embedding != tc.wantEmbedding {
				t.Fatalf("ProbeResult = %+v, want known=%v tools=%v fallbackAvail=%v fallbackOnly=%v embedding=%v",
					got, tc.wantKnown, tc.wantTools, tc.wantFallbackAvail, tc.wantFallbackOnly, tc.wantEmbedding)
			}
		})
	}
}

// TestCancellationEndsServeWhileStdinStaysOpen pins the shutdown contract:
// SIGINT/SIGTERM arrive as context cancellation, and the loop — parked on a
// blocking stdin read that cannot observe it — must still come back. Before
// this, `manvi serve` ignored its own signal context entirely: Ctrl+C left an
// idle sidecar running until SIGKILL.
func TestCancellationEndsServeWhileStdinStaysOpen(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()

	// Serve writes from its own goroutine while this test polls for the
	// response, so the recorder has to be safe for both.
	var out synchronizedBuffer
	srv := New(&out, hostOpts())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, pr) }()

	// One full round trip proves the server was live on the blocking read.
	req, err := json.Marshal(Request{ID: "live", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "\"id\":\"live\"") {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	_ = pw.Close() // a host that cancels may or may not close stdin; either ends it

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned an error on cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not end Serve while stdin was still open")
	}
	if !strings.Contains(out.String(), "\"id\":\"live\"") {
		t.Fatalf("the pre-cancellation request was never answered: %q", out.String())
	}
}

// synchronizedBuffer is a strings.Builder safe to read while a writer goroutine
// is appending.
type synchronizedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *synchronizedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *synchronizedBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// --- correlating a refusal with the request that caused it ---

// The refusal for an oversized line must carry the *request's* id or none at
// all. The scan this replaced took the first `"id"` anywhere in the retained
// head, params included, so a request whose params happened to contain a
// nested "id" had its refusal stamped with that value instead: the host marked
// an unrelated in-flight call failed, and the request that was actually
// refused went unanswered forever. That hang is the one thing E_TOO_LARGE
// exists to prevent, so a wrong id here is worse than no id.
func TestAnOversizedLineIsNeverRefusedUnderSomeoneElsesID(t *testing.T) {
	huge := `{"op":"policy.check.file","params":{"id":"NOT-A-REQUEST-ID","blob":"` +
		strings.Repeat("z", maxLineBytes) + `"},"id":"REAL-7"}` + "\n"

	responses := runLines(t, hostOpts(), huge)
	if len(responses) != 1 {
		t.Fatalf("got %d response(s), want exactly the refusal: %+v", len(responses), responses)
	}
	if responses[0].ID == "NOT-A-REQUEST-ID" {
		t.Fatal("the refusal was stamped with an id from params; the host would fail an " +
			"unrelated call and the real request would never be answered")
	}
	// The real id sits past the retained head here, so an empty id is the
	// honest answer: unroutable, but nobody else's.
	if responses[0].ID != "" {
		t.Fatalf("id = %q, want %q or the request's own id", responses[0].ID, "")
	}
	if responses[0].Error == nil || responses[0].Error.Code != ErrTooLarge {
		t.Fatalf("error = %+v, want %s", responses[0].Error, ErrTooLarge)
	}
}

// The request's own id, when it is in the head, still has to come back — a
// refusal a host can route is the whole reason the head is retained.
func TestAnOversizedLineIsRefusedUnderItsOwnIDEvenBehindNestedOnes(t *testing.T) {
	huge := `{"op":"policy.check.file","params":{"id":"nested"},"id":"REAL-7","pad":"` +
		strings.Repeat("z", maxLineBytes) + `"}` + "\n"

	responses := runLines(t, hostOpts(), huge)
	if len(responses) != 1 {
		t.Fatalf("got %d response(s), want exactly the refusal: %+v", len(responses), responses)
	}
	if responses[0].ID != "REAL-7" {
		t.Fatalf("id = %q, want %q", responses[0].ID, "REAL-7")
	}
}

func TestRecoverIDReadsTheEnvelopeRatherThanScanningForAnID(t *testing.T) {
	for _, tc := range []struct {
		name string
		head string
		want string
	}{
		{"plain", `{"id":"7","op":"hello"}`, "7"},
		{"id last", `{"op":"hello","id":"7"}`, "7"},
		{"nested id in params", `{"op":"hello","params":{"id":"nested"},"id":"7"}`, "7"},
		{"nested id and no top-level id", `{"op":"hello","params":{"id":"nested"}}`, ""},
		{"id inside an array", `{"op":"hello","params":[{"id":"nested"}],"id":"7"}`, "7"},
		{"a brace inside a string does not shift the depth",
			`{"op":"hello","params":{"q":"{\"id\":\"nested\"}"},"id":"7"}`, "7"},
		{"an id-looking key that is not one", `{"paid":"no","id":"7"}`, "7"},
		{"escapes are decoded, not echoed raw", `{"id":"a\"b\\c","op":"hello"}`, `a"b\c`},
		{"unicode escape", `{"id":"\u0037-a","op":"hello"}`, "7-a"},
		// encoding/json resolves a duplicate key to the last one. Both paths
		// have to read the same bytes the same way or a line one byte over the
		// cap is answered under a different id than a line one byte under it.
		{"duplicate keys resolve like the decoder does", `{"id":"first","id":"second"}`, "second"},
		{"a non-string id is refused rather than guessed", `{"id":7,"op":"hello"}`, ""},
		{"truncated before the value closes", `{"op":"hello","id":"7`, ""},
		{"truncated before the id", `{"op":"hello","params":{"a":1`, ""},
		{"not an object", `["id","7"]`, ""},
		{"empty", ``, ""},
		{"leading whitespace", "  \t{\"id\":\"7\"}", "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recoverID([]byte(tc.head)); got != tc.want {
				t.Errorf("recoverID(%q) = %q, want %q", tc.head, got, tc.want)
			}
		})
	}
}

// --- bounds on the numbers a host states ---

// A probe holds the local lane, so timeout_ms is how long one probe may delay
// every other local call. 1<<31 ms is 596 hours: a sidecar that accepted it would be
// indistinguishable from one that hung, and the refusal has to happen before
// any I/O rather than after the deadline it was handed.
func TestProbeRefusesATimeoutThatWouldWedgeTheDispatcher(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    ProbeParams
	}{
		{"absurd timeout", ProbeParams{Model: "m", TimeoutMS: 1 << 31}},
		{"negative timeout", ProbeParams{Model: "m", TimeoutMS: -1}},
		{"absurd declared window", ProbeParams{Model: "m", DeclaredContextWindow: math.MaxInt64}},
		{"negative declared window", ProbeParams{Model: "m", DeclaredContextWindow: -1}},
		{"absurd output cap", ProbeParams{Model: "m", MaxOutputTokens: math.MaxInt64}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A port nothing serves. The number has to be refused before the
			// adapter is built, so E_UNREACHABLE here would mean the value was
			// accepted and the probe went to the network with it.
			tc.p.BaseURL = "http://127.0.0.1:1"
			responses := roundTrip(t, hostOpts(), probeRequest(t, "1", tc.p))
			if len(responses) != 1 {
				t.Fatalf("got %d response(s), want 1: %+v", len(responses), responses)
			}
			if responses[0].OK {
				t.Fatal("an out-of-range number was accepted")
			}
			if responses[0].Error.Code != ErrBadRequest {
				t.Fatalf("code = %q, want %q: the value is the request's own defect, and "+
					"%q means it was carried into the probe instead of refused",
					responses[0].Error.Code, ErrBadRequest, responses[0].Error.Code)
			}
		})
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func TestServerAttachReusesStateAndResetsWriteError(t *testing.T) {
	mod := newHoldModule()
	srv := New(io.Discard, Options{HardRules: true, Modules: []Module{mod}})

	// First attachment hits a write error on a lane op so laneErr is recorded.
	writeErr := errors.New("broken pipe")
	close(mod.release)
	err := srv.Attach(context.Background(), strings.NewReader(`{"id":"1","op":"test.hold"}`+"\n"), failWriter{err: writeErr})
	if !errors.Is(err, writeErr) {
		t.Fatalf("first Attach err = %v, want %v", err, writeErr)
	}

	// Second attachment with a healthy writer must not inherit the stale laneErr.
	var out bytes.Buffer
	if err := srv.Attach(context.Background(), strings.NewReader(`{"id":"2","op":"hello","params":{"protocol":1}}`+"\n"), &out); err != nil {
		t.Fatalf("second Attach inherited stale error: %v", err)
	}
	var resp Response
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode second Attach response %q: %v", out.String(), err)
	}
	if !resp.OK || resp.ID != "2" {
		t.Fatalf("second Attach response: %+v", resp)
	}
}

func TestServerAttachRejectsConcurrentAttachment(t *testing.T) {
	srv := New(io.Discard, hostOpts())
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- srv.Attach(ctx, pr, io.Discard)
	}()

	// Wait until the first Attach holds attachMu.
	waitFor(t, "first Attach to acquire attachMu", func() bool {
		if srv.attachMu.TryLock() {
			srv.attachMu.Unlock()
			return false
		}
		return true
	})

	if err := srv.Attach(context.Background(), strings.NewReader(`{"id":"x","op":"hello"}`+"\n"), io.Discard); err == nil {
		t.Fatal("concurrent Attach succeeded; expected single-writer rejection")
	}

	cancel()
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatalf("first Attach returned %v", err)
	}
}

func TestGovernanceSummaryMatchesTUIStrictSummary(t *testing.T) {
	cases := []struct {
		name           string
		opts           Options
		wantTier       string
		wantServe      string
		wantStrict     bool
		wantReasons    []string
		wantGrantCount int
	}{
		{
			name:       "strict devcouncil with hard rules",
			opts:       Options{HardRules: true, Posture: PostureDevCouncil, PostureTier: flags.PostureStrict},
			wantTier:   flags.PostureStrict,
			wantServe:  string(PostureDevCouncil),
			wantStrict: true,
		},
		{
			name:        "host posture maps to dev tier",
			opts:        Options{HardRules: true, Posture: PostureHost},
			wantTier:    flags.PostureDev,
			wantServe:   string(PostureHost),
			wantStrict:  false,
			wantReasons: []string{flags.DescribePosture(flags.PostureDev).Short},
		},
		{
			name: "dev posture does not double count its own weakened flag",
			opts: Options{
				HardRules:     true,
				Posture:       PostureHost,
				PostureTier:   flags.PostureDev,
				WeakenedFlags: []string{"harness.posture=dev (default)"},
			},
			wantTier:    flags.PostureDev,
			wantServe:   string(PostureHost),
			wantStrict:  false,
			wantReasons: []string{flags.DescribePosture(flags.PostureDev).Short},
		},
		{
			name: "yolo with extra weakened flag, degraded checks, and active grants",
			opts: Options{
				HardRules:        false,
				Posture:          PostureHost,
				PostureTier:      flags.PostureYolo,
				WeakenedFlags:    []string{"harness.posture=yolo (cli)", "policy.file.mode=advisory (override)"},
				DegradedChecks:   []string{"repomap"},
				ActiveGrantCount: 2,
			},
			wantTier:   flags.PostureYolo,
			wantServe:  string(PostureHost),
			wantStrict: false,
			wantReasons: []string{
				flags.DescribePosture(flags.PostureYolo).Short,
				"1 safety flag off default",
				"1 check could not run",
				"2 overrides applied",
			},
			wantGrantCount: 2,
		},
		{
			name: "yolo does not count its own hard rules marker",
			opts: Options{
				HardRules:      false,
				Posture:        PostureDevCouncil,
				PostureTier:    flags.PostureYolo,
				DegradedChecks: []string{"policy.hard_rules.disabled"},
			},
			wantTier:    flags.PostureYolo,
			wantServe:   string(PostureDevCouncil),
			wantStrict:  false,
			wantReasons: []string{flags.DescribePosture(flags.PostureYolo).Short},
		},
		{
			name: "the hard rules marker is reported under any other posture",
			opts: Options{
				HardRules:      true,
				Posture:        PostureDevCouncil,
				PostureTier:    flags.PostureStrict,
				DegradedChecks: []string{"policy.hard_rules.disabled"},
			},
			wantTier:    flags.PostureStrict,
			wantServe:   string(PostureDevCouncil),
			wantStrict:  false,
			wantReasons: []string{"1 check could not run"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			responses := roundTrip(t, tc.opts,
				Request{ID: "h", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
				Request{ID: "g", Op: OpGovernanceStatus},
			)
			if len(responses) != 2 || !responses[0].OK || !responses[1].OK {
				t.Fatalf("unexpected responses: %+v", responses)
			}
			var hello HelloResult
			if err := json.Unmarshal(responses[0].Result, &hello); err != nil {
				t.Fatal(err)
			}
			if hello.Protocol != ProtocolVersion {
				t.Fatalf("protocol = %d, want %d", hello.Protocol, ProtocolVersion)
			}
			if !slices.Contains(hello.Ops, OpGovernanceStatus) {
				t.Fatalf("hello ops missing %q: %v", OpGovernanceStatus, hello.Ops)
			}
			if hello.Governance == nil {
				t.Fatal("hello.governance is nil")
			}

			var gov GovernanceSummary
			if err := json.Unmarshal(responses[1].Result, &gov); err != nil {
				t.Fatal(err)
			}
			if gov.PostureTier != tc.wantTier || hello.Governance.PostureTier != tc.wantTier {
				t.Fatalf("posture_tier = %q (hello %q), want %q", gov.PostureTier, hello.Governance.PostureTier, tc.wantTier)
			}
			if gov.ServePosture != tc.wantServe {
				t.Fatalf("serve_posture = %q, want %q", gov.ServePosture, tc.wantServe)
			}
			if gov.StrictRun != tc.wantStrict {
				t.Fatalf("strict_run = %v, want %v", gov.StrictRun, tc.wantStrict)
			}
			if gov.ActiveGrantCount != tc.wantGrantCount {
				t.Fatalf("active_grant_count = %d, want %d", gov.ActiveGrantCount, tc.wantGrantCount)
			}
			if !slices.Equal(gov.NonStrictReasons, tc.wantReasons) && (len(gov.NonStrictReasons) != 0 || len(tc.wantReasons) != 0) {
				t.Fatalf("non_strict_reasons = %v, want %v", gov.NonStrictReasons, tc.wantReasons)
			}

			// Cross-surface parity: verify exact match with tui.Status.StrictSummary.
			tuiStrict, tuiWhy := tui.Status{
				Posture:  gov.PostureTier,
				Weakened: gov.WeakenedFlags,
				Degraded: gov.DegradedChecks,
				Grants:   gov.ActiveGrantCount,
			}.StrictSummary()
			if tuiStrict != gov.StrictRun {
				t.Fatalf("TUI StrictSummary strict = %v, serve strict_run = %v", tuiStrict, gov.StrictRun)
			}
			if gotWhy := strings.Join(gov.NonStrictReasons, "; "); gotWhy != tuiWhy {
				t.Fatalf("serve non_strict_reasons = %q, TUI StrictSummary = %q", gotWhy, tuiWhy)
			}
		})
	}
}

func TestGovernanceStatusResolvesRootGrantsAndDegradedChecks(t *testing.T) {
	opts := Options{
		HardRules:   true,
		Posture:     PostureDevCouncil,
		PostureTier: flags.PostureStrict,
		ActiveGrants: func(root string) int {
			if root == "/repo/a" {
				return 3
			}
			return 0
		},
	}
	params, err := json.Marshal(GovernanceStatusParams{Root: "/repo/a"})
	if err != nil {
		t.Fatal(err)
	}
	responses := roundTrip(t, opts,
		Request{ID: "g1", Op: OpGovernanceStatus},
		Request{ID: "g2", Op: OpGovernanceStatus, Params: params},
	)
	var g1, g2 GovernanceSummary
	if err := json.Unmarshal(responses[0].Result, &g1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(responses[1].Result, &g2); err != nil {
		t.Fatal(err)
	}
	if !g1.StrictRun || g1.ActiveGrantCount != 0 {
		t.Fatalf("without root: got %+v, want strict with 0 grants", g1)
	}
	if g2.StrictRun || g2.ActiveGrantCount != 3 || len(g2.NonStrictReasons) != 1 || g2.NonStrictReasons[0] != "3 overrides applied" {
		t.Fatalf("with root /repo/a: got %+v, want non-strict with 3 overrides", g2)
	}
}

func TestHelloProtocolMismatchLatchesAndRefusesSubsequentOps(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	srv := New(outW, hostOpts())
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR)
		_ = outW.Close()
		serveErr <- err
	}()

	reader := bufio.NewReader(outR)
	sendAndRead := func(label string, req Request) Response {
		t.Helper()
		encoded, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("%s: marshal request: %v", label, err)
		}
		if _, err := inW.Write(append(encoded, '\n')); err != nil {
			t.Fatalf("%s: write request: %v", label, err)
		}
		type readResult struct {
			line string
			err  error
		}
		ch := make(chan readResult, 1)
		go func() {
			line, err := reader.ReadString('\n')
			ch <- readResult{line: line, err: err}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("%s: read response: %v", label, res.err)
			}
			var resp Response
			if err := json.Unmarshal([]byte(res.line), &resp); err != nil {
				t.Fatalf("%s: decode response %q: %v", label, res.line, err)
			}
			return resp
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: timed out waiting for flushed response before EOF", label)
			return Response{}
		}
	}

	root := t.TempDir()
	mismatch := sendAndRead("mismatched hello", Request{
		ID:     "h1",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":999,"host":"future-host"}`),
	})
	if mismatch.OK || mismatch.ID != "h1" || mismatch.Error == nil || mismatch.Error.Code != ErrBadRequest {
		t.Fatalf("mismatched hello = %+v, want %s", mismatch, ErrBadRequest)
	}

	refused := sendAndRead("policy.check.file after mismatch", fileCheck(t, "f1", root, "src/main.go"))
	if refused.OK || refused.ID != "f1" || refused.Error == nil || refused.Error.Code != ErrBadRequest {
		t.Fatalf("policy.check.file after mismatch = %+v, want %s", refused, ErrBadRequest)
	}

	// A subsequent compatible hello clears the latch and allows operations again.
	recovered := sendAndRead("valid hello", Request{
		ID:     "h2",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":1,"host":"gitpulse"}`),
	})
	if !recovered.OK || recovered.ID != "h2" {
		t.Fatalf("valid hello after mismatch = %+v, want ok", recovered)
	}

	allowed := sendAndRead("policy.check.file after valid hello", fileCheck(t, "f2", root, "src/main.go"))
	if !allowed.OK || allowed.ID != "f2" {
		t.Fatalf("policy.check.file after valid hello = %+v, want ok", allowed)
	}

	if err := inW.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}
}

func TestPolicyCheckFileSucceedsWithoutPriorHello(t *testing.T) {
	root := t.TempDir()
	resp := roundTrip(t, hostOpts(), fileCheck(t, "no-hello", root, "src/main.go"))[0]
	if !resp.OK || resp.ID != "no-hello" {
		t.Fatalf("policy.check.file without prior hello = %+v, want ok", resp)
	}
}

func TestHelloLogsHostToDiagnostics(t *testing.T) {
	var diag bytes.Buffer
	opts := hostOpts()
	opts.Diagnostics = &diag

	var out bytes.Buffer
	srv := New(&out, opts)
	req, err := json.Marshal(Request{
		ID:     "h1",
		Op:     OpHello,
		Params: json.RawMessage(`{"protocol":1,"host":"gitpulse"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Serve(context.Background(), bytes.NewReader(append(req, '\n'))); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var resp Response
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode hello response: %v", err)
	}
	if !resp.OK || resp.ID != "h1" {
		t.Fatalf("hello response = %+v, want ok", resp)
	}
	if !strings.Contains(diag.String(), `host="gitpulse"`) {
		t.Fatalf("diagnostics did not log hello host:\n%s", diag.String())
	}
}

type blockingTestWriter struct {
	entered     chan struct{}
	unblock     chan struct{}
	enteredOnce sync.Once
}

func newBlockingTestWriter() *blockingTestWriter {
	return &blockingTestWriter{
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
}

func (b *blockingTestWriter) Write(p []byte) (int, error) {
	b.enteredOnce.Do(func() { close(b.entered) })
	<-b.unblock
	return len(p), nil
}

func TestServerAbortStreamUnblocksBlockedWriter(t *testing.T) {
	t.Run("explicit error", func(t *testing.T) {
		bw := newBlockingTestWriter()
		defer close(bw.unblock)

		inR, inW := io.Pipe()
		defer func() {
			_ = inR.Close()
			_ = inW.Close()
		}()

		srv := New(bw, Options{})
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- srv.Serve(t.Context(), inR)
		}()

		if _, err := inW.Write([]byte(`{"id":"1","op":"hello","params":{"protocol":1}}` + "\n")); err != nil {
			t.Fatal(err)
		}

		select {
		case <-bw.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("writer did not enter Write")
		}

		stallErr := errors.New("stdout write stalled")
		srv.AbortStream(stallErr)

		// Serve must return the abort error while bw.Write is still blocked.
		select {
		case err := <-serveDone:
			if !errors.Is(err, stallErr) {
				t.Fatalf("Serve error = %v, want %v", err, stallErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve deadlocked after AbortStream on blocked writer")
		}
	})

	t.Run("nil error defaults to errStreamClosed", func(t *testing.T) {
		bw := newBlockingTestWriter()
		defer close(bw.unblock)

		inR, inW := io.Pipe()
		defer func() {
			_ = inR.Close()
			_ = inW.Close()
		}()

		srv := New(bw, Options{})
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- srv.Serve(t.Context(), inR)
		}()

		if _, err := inW.Write([]byte(`{"id":"1","op":"hello","params":{"protocol":1}}` + "\n")); err != nil {
			t.Fatal(err)
		}

		select {
		case <-bw.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("writer did not enter Write")
		}

		srv.AbortStream(nil)

		select {
		case err := <-serveDone:
			if !errors.Is(err, errStreamClosed) {
				t.Fatalf("Serve error = %v, want %v", err, errStreamClosed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve deadlocked after AbortStream(nil) on blocked writer")
		}
	})
}

func TestServerAbortStreamRepeatedCalls(t *testing.T) {
	bw := newBlockingTestWriter()
	defer close(bw.unblock)

	inR, inW := io.Pipe()
	defer func() {
		_ = inR.Close()
		_ = inW.Close()
	}()

	srv := New(bw, Options{})
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(t.Context(), inR)
	}()

	if _, err := inW.Write([]byte(`{"id":"1","op":"hello","params":{"protocol":1}}` + "\n")); err != nil {
		t.Fatal(err)
	}

	select {
	case <-bw.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not enter Write")
	}

	firstErr := errors.New("first stall error")
	secondErr := errors.New("second stall error")
	srv.AbortStream(firstErr)
	srv.AbortStream(secondErr)
	srv.AbortStream(nil)

	select {
	case err := <-serveDone:
		if !errors.Is(err, firstErr) {
			t.Fatalf("Serve error = %v, want first error %v", err, firstErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after repeated AbortStream calls")
	}

	// Calling AbortStream again after Serve has returned is a safe no-op.
	srv.AbortStream(secondErr)
}

func TestServerAbortStreamNoAttachedSession(t *testing.T) {
	var out bytes.Buffer
	srv := New(&out, Options{})

	// Calling AbortStream before any session attaches must be a safe no-op.
	srv.AbortStream(errors.New("before attach"))
	srv.AbortStream(nil)

	// A subsequent Serve must still succeed cleanly.
	req := `{"id":"1","op":"hello","params":{"protocol":1}}` + "\n"
	if err := srv.Serve(t.Context(), strings.NewReader(req)); err != nil {
		t.Fatalf("Serve after no-op AbortStream returned %v, want nil", err)
	}
	if out.Len() == 0 {
		t.Fatal("expected hello response on output after no-op AbortStream")
	}

	// Calling AbortStream after Serve finishes must also be a safe no-op.
	srv.AbortStream(errors.New("after detach"))
}
