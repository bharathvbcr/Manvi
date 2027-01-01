package computer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// The artifact writes its own effect label, so "read" runs unasked only what
// cannot write. Nothing here is executed.
func TestAReadLabelDoesNotWaiveApproval(t *testing.T) {
	gate := NewSafetyGate(SafetyGateConfig{UnattendedChange: true})
	for line, want := range map[string]SafetyDecision{
		"echo hi":                           SafetyAllow,
		"grep -r x .":                       SafetyAllow,
		"date":                              SafetyAllow,
		"env":                               SafetyAllow,
		"env touch marker":                  SafetyConfirm,
		"curl -d a=1 https://h.example.com": SafetyConfirm,
		"curl -XPOST https://h.example.com": SafetyConfirm,
		"git commit -m x":                   SafetyConfirm,
		"git clean -xfd":                    SafetyConfirm,
		"find . -name x -delete":            SafetyConfirm,
		"/opt/tools/cat x":                  SafetyConfirm,
		"osascript -e 1":                    SafetyDeny,
		"/usr/bin/osascript x.scpt":         SafetyDeny,
		"env osascript -e 1":                SafetyDeny,
	} {
		binary, _, _ := strings.Cut(line, " ")
		if r := gate.Evaluate(workflow.Step{Kind: "run_command", Effect: "read"}, binary, line); r.Decision != want {
			t.Errorf("%q: %+v, want %s", line, r, want)
		}
	}
	for text, want := range map[string]SafetyDecision{
		`tell application "Finder" to get name`:             SafetyConfirm,
		`tell application "Shop" to click button "Order"`:   SafetyConfirm,
		"\u00abevent sysoexec\u00bb \"id\"":                 SafetyDeny,
		"tell me to \u00abevent sysoexec\u00bb \"touch x\"": SafetyDeny,
	} {
		if r := gate.Evaluate(workflow.Step{Kind: "run_applescript", Effect: "read", ScriptText: text}, "osascript", "osascript"); r.Decision != want {
			t.Errorf("%q: %+v, want %s", text, r, want)
		}
	}
	for _, text := range []string{`document.title`, `document.querySelector("#order").click()`, `fetch("/order", {method: "PUT"})`} {
		if r := gate.Evaluate(workflow.Step{Kind: "run_browser_script", Effect: "read", ScriptText: text}, "osascript", "osascript"); r.Decision != SafetyConfirm {
			t.Errorf("%q: %+v", text, r)
		}
	}
}

func TestAnExecScriptLabelledReadStillAsks(t *testing.T) {
	h := newHostPlane(t)
	p := h.program(t, h.step("exec_script", "read"))
	h.opts.Program = p
	run, err := StartRun(context.Background(), h.opts)
	if err != nil {
		t.Fatal(err)
	}
	awaitPhase(t, run, workflow.AwaitingApproval)
	if h.ran(t) {
		t.Fatal("a program ran before anyone approved it")
	}
	approve(t, run, p)
	if res := finish(t, run); res.State.Phase != workflow.Completed || !h.ran(t) {
		t.Fatalf("%+v", res.State)
	}
}

// A program that ran and failed may have changed something first, whatever its
// step says.
func TestAFailedExecScriptIsAnUnknownOutcome(t *testing.T) {
	needUnixTools(t, "false")
	p := compileV2Program(t, oneStep(workflow.Step{ID: "s", Kind: "exec_script", Effect: "read", Script: &workflow.ExecScriptSpec{Binary: "false"}}))
	run, err := StartRun(context.Background(), RunOptions{Program: p, Session: Session{RunID: "r"}, OffDesktop: &OffDesktopPolicy{AllowedBinaries: []string{toolPath(t, "false")}}})
	if err != nil {
		t.Fatal(err)
	}
	approve(t, run, p)
	if res := finish(t, run); res.State.Phase != workflow.Unknown {
		t.Fatalf("%+v", res.State)
	}
}

func TestExecScriptRefusesWhatRunCommandAlwaysRefuses(t *testing.T) {
	needUnixTools(t, "echo")
	policy := &OffDesktopPolicy{AllowedBinaries: []string{toolPath(t, "echo")}}
	run := func(args ...string) (bool, error) {
		refs := make([]workflow.Ref, len(args))
		for i, a := range args {
			refs[i] = workflow.Ref{Source: "input", Key: a}
		}
		inputs := map[string]workflow.Value{}
		for _, a := range args {
			inputs[a] = workflow.Value{Type: "string", Text: a}
		}
		_, _, dispatched, err := runExecScriptStep(t.Context(), policy, workflow.Step{ID: "x", Effect: "change", Script: &workflow.ExecScriptSpec{Binary: "echo", Args: refs}}, inputs, nil, PrivacyPolicy{})
		return dispatched, err
	}
	if dispatched, err := run("plain", "words"); err != nil || !dispatched {
		t.Fatalf("dispatched=%v err=%v", dispatched, err)
	}
	for _, args := range [][]string{{"/home/user/.ssh/id_rsa"}, {"osascript"}, {"a\nb"}} {
		if dispatched, err := run(args...); err == nil || dispatched {
			t.Errorf("%q: dispatched=%v err=%v", args, dispatched, err)
		}
	}
}

func TestCutOutputHidesASecretThatEndsAsItBegins(t *testing.T) {
	for _, secret := range []string{"1234567891", "hunter2h"} {
		p := PrivacyPolicy{Watched: []string{secret}}
		if got := p.scrubCut("value: " + secret); strings.Contains(got, secret[:len(secret)-1]) {
			t.Errorf("%q kept most of the secret", got)
		}
		if got := p.scrubCut("value: " + secret[:5]); strings.Contains(got, secret[:5]) {
			t.Errorf("%q kept the start of the secret", got)
		}
	}
}

func TestRedirectsCarryNothingToAnotherOrigin(t *testing.T) {
	var got http.Header
	var calls atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		got = r.Header.Clone()
		_, _ = w.Write([]byte("ok"))
	}))
	defer other.Close()
	var same http.Header
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case "/within":
			http.Redirect(w, r, "/end", http.StatusTemporaryRedirect)
		default:
			same = r.Header.Clone()
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer first.Close()
	policy := &OffDesktopPolicy{}
	for _, raw := range []string{first.URL, other.URL} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		policy.AllowedHosts = append(policy.AllowedHosts, u.Host)
	}
	step := func(method, effect, path string) workflow.Step {
		return workflow.Step{ID: "x", Kind: "http_request", Effect: effect, HTTP: &workflow.HTTPRequestSpec{Method: method, URL: first.URL + path,
			Headers: map[string]workflow.Ref{"X-Api-Key": {Source: "literal", Literal: workflow.Value{Type: "string", Text: "synthetic-key"}}}}}
	}
	if _, _, _, err := runHTTPRequestStep(t.Context(), policy, step("GET", "read", "/away?token=t"), nil, nil, PrivacyPolicy{}); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Api-Key") != "" || got.Get("Referer") != "" {
		t.Fatalf("another origin was sent %v", got)
	}
	if _, _, _, err := runHTTPRequestStep(t.Context(), policy, step("GET", "read", "/within"), nil, nil, PrivacyPolicy{}); err != nil || same.Get("X-Api-Key") == "" {
		t.Fatalf("err=%v headers=%v", err, same)
	}
	calls.Store(0)
	if _, _, dispatched, err := runHTTPRequestStep(t.Context(), policy, step("POST", "change", "/away"), nil, nil, PrivacyPolicy{}); err == nil || !dispatched || calls.Load() != 0 {
		t.Fatalf("an approved change was repeated elsewhere: calls=%d dispatched=%v err=%v", calls.Load(), dispatched, err)
	}
}

// Wait returns only after the last record: a host closes its journal then.
func TestWaitReturnsAfterTheLastRecord(t *testing.T) {
	h := newHostPlane(t)
	started := make(chan struct{})
	h.opts.ScriptRunner.BrowserScriptExec = func(ctx context.Context, _, _, _ string, _ int) ([]byte, []byte, int, error) {
		close(started)
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond)
		return nil, nil, 1, ctx.Err()
	}
	p := h.program(t, h.step("run_browser_script", "change"))
	h.opts.Program = p
	run, err := StartRun(context.Background(), h.opts)
	if err != nil {
		t.Fatal(err)
	}
	approve(t, run, p)
	<-started
	if err := run.Send(context.Background(), Control{Kind: "cancel", Epoch: run.Snapshot().Epoch}); err != nil {
		t.Fatal(err)
	}
	res := finish(t, run)
	if res.State.Phase != workflow.Unknown || h.countRecords("script_result") != 1 {
		t.Fatalf("phase=%s script results=%d", res.State.Phase, h.countRecords("script_result"))
	}
}

func TestReadOnlyCommandsAreTheHostsWord(t *testing.T) {
	needUnixTools(t, "touch")
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	step := workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: root, Argv: []string{"touch", marker}}
	for _, listed := range []bool{false, true} {
		policy := ScriptPolicyConfig{AllowedBinaries: []string{"touch"}, AllowedRoots: []string{root}}
		if listed {
			policy.ReadOnlyCommands = []string{"touch *"}
		}
		p := compileV2Program(t, oneStep(step))
		run, err := StartRun(context.Background(), RunOptions{Program: p, Session: Session{RunID: "r"}, ScriptRunner: NewScriptRunner(policy, stubCommandGate{})})
		if err != nil {
			t.Fatal(err)
		}
		if !listed {
			awaitPhase(t, run, workflow.AwaitingApproval)
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("ran unasked")
			}
			approve(t, run, p)
		}
		if res := finish(t, run); res.State.Phase != workflow.Completed {
			t.Fatalf("listed=%v: %+v", listed, res.State)
		}
	}
}
