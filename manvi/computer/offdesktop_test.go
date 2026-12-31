package computer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func compileV2Program(t *testing.T, cap workflow.Capability) *workflow.Program {
	t.Helper()
	raw, err := json.Marshal(cap)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHeadlessHTTPRequestExecutionAndPrivacyScrub(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Member") != "M-1001" {
			http.Error(w, "missing member", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"balance":"1250.00 USD","echo":"secret M-1001"}}`))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	p := compileV2Program(t, workflow.Capability{
		SchemaVersion: workflow.SchemaVersionV2,
		ID:            "bank.balance.api",
		Revision:      "1",
		Application:   "jarvis-bank",
		Description:   "Headless HTTP balance check",
		Parameters:    []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}},
		Outputs:       []workflow.OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "Balance"}},
		Outcomes:      []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "OK", Outputs: []string{"balance"}}},
		Steps: []workflow.Step{
			{
				ID:     "fetch",
				Kind:   "http_request",
				Effect: "read",
				HTTP: &workflow.HTTPRequestSpec{
					Method:      "GET",
					URL:         srv.URL + "/balance",
					Headers:     map[string]workflow.Ref{"X-Member": {Source: "input", Key: "member_id"}},
					ExtractPath: "data.balance",
				},
				Output:     "balance",
				OutputType: "money",
				Currency:   "USD",
				Next:       "done",
			},
			{ID: "done", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})

	var mu sync.Mutex
	var records []Record
	run, err := StartRun(context.Background(), RunOptions{
		Program: p,
		Inputs:  map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}},
		Session: Session{RunID: "headless-http-1"},
		OffDesktop: &OffDesktopPolicy{
			AllowedHosts: []string{u.Host},
		},
		OnRecord: func(rec Record) error {
			mu.Lock()
			records = append(records, rec)
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("phase=%s reason=%s", res.State.Phase, res.State.Reason)
	}
	if got := res.State.Outputs["balance"]; got.Integer != 125000 || got.Currency != "USD" {
		t.Fatalf("unexpected balance output: %+v", got)
	}
	hasActionStarted, hasObs, hasReceipt := false, false, false
	for _, rec := range records {
		if rec.Kind == "action_started" && rec.StepKind == "http_request" {
			hasActionStarted = true
		}
		if rec.Kind == "observation" && rec.Observation != nil && rec.Observation.Complete {
			hasObs = true
		}
		if rec.Kind == "event" && rec.Event != nil && rec.Event.Kind == "receipt" && rec.Event.Delivery == "sent" {
			hasReceipt = true
		}
	}
	if !hasActionStarted || !hasObs || !hasReceipt {
		t.Fatalf("missing expected records: action_started=%v obs=%v receipt=%v", hasActionStarted, hasObs, hasReceipt)
	}
}

func TestHeadlessHTTPRejectsUnallowlistedHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	p := compileV2Program(t, workflow.Capability{
		SchemaVersion: workflow.SchemaVersionV2,
		ID:            "bank.unallowlisted",
		Revision:      "1",
		Application:   "jarvis-bank",
		Description:   "Unallowlisted host",
		Steps: []workflow.Step{
			{ID: "fetch", Kind: "http_request", Effect: "read", HTTP: &workflow.HTTPRequestSpec{Method: "GET", URL: srv.URL}},
		},
		Limits: workflow.DefaultLimits(),
	})

	run, err := StartRun(context.Background(), RunOptions{
		Program:    p,
		Inputs:     map[string]workflow.Value{},
		Session:    Session{RunID: "headless-deny-host"},
		OffDesktop: &OffDesktopPolicy{AllowedHosts: []string{"allowed.example.com"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Failed || !strings.Contains(res.State.Reason, "not allowlisted") {
		t.Fatalf("expected failed not allowlisted, got phase=%s reason=%s", res.State.Phase, res.State.Reason)
	}
}

func TestHeadlessExecScriptStripsProviderEnvAndChecksDigest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture uses /bin/sh")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret-must-not-leak")
	t.Setenv("GEMINI_API_KEY", "gm-secret-must-not-leak")

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "check_env.sh")
	scriptBody := "#!/bin/sh\nif [ -n \"$ANTHROPIC_API_KEY\" ] || [ -n \"$GEMINI_API_KEY\" ]; then\n  echo \"LEAKED\" >&2\n  exit 1\nfi\necho '{\"balance\":\"42.50 USD\"}'\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir must be executable
		t.Fatal(err)
	}
	sumBytes := sha256.Sum256([]byte(scriptBody))
	sumHex := hex.EncodeToString(sumBytes[:])

	p := compileV2Program(t, workflow.Capability{
		SchemaVersion: workflow.SchemaVersionV2,
		ID:            "bank.script.check",
		Revision:      "1",
		Application:   "jarvis-bank",
		Description:   "Script execution with childenv stripping and sha256 check",
		Outputs:       []workflow.OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "Balance"}},
		Outcomes:      []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "OK", Outputs: []string{"balance"}}},
		Steps: []workflow.Step{
			{
				ID:         "run_script",
				Kind:       "exec_script",
				Effect:     "read",
				Script:     &workflow.ExecScriptSpec{Binary: scriptPath, SHA256: sumHex, ExtractPath: "balance"},
				Output:     "balance",
				OutputType: "money",
				Currency:   "USD",
				Next:       "done",
			},
			{ID: "done", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})

	run, err := StartRun(context.Background(), RunOptions{
		Program: p,
		Inputs:  map[string]workflow.Value{},
		Session: Session{RunID: "headless-script-1"},
		OffDesktop: &OffDesktopPolicy{
			AllowedBinaries:      []string{scriptPath},
			AllowedScriptDigests: []string{sumHex},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	approve(t, run, p)
	res, err := run.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("expected Completed, got phase=%s reason=%s", res.State.Phase, res.State.Reason)
	}
	if got := res.State.Outputs["balance"]; got.Integer != 4250 || got.Currency != "USD" {
		t.Fatalf("unexpected balance: %+v", got)
	}
}

func TestHeadlessChangeEffectPausesForApprovalAndFailsClosedOnDeny(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	p := compileV2Program(t, workflow.Capability{
		SchemaVersion: workflow.SchemaVersionV2,
		ID:            "bank.change.api",
		Revision:      "1",
		Application:   "jarvis-bank",
		Description:   "Change effect HTTP step",
		Steps: []workflow.Step{
			{ID: "mutate", Kind: "http_request", Effect: "change", HTTP: &workflow.HTTPRequestSpec{Method: "POST", URL: srv.URL}},
		},
		Limits: workflow.DefaultLimits(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := StartRun(ctx, RunOptions{
		Program:    p,
		Inputs:     map[string]workflow.Value{},
		Session:    Session{RunID: "headless-change-deny"},
		OffDesktop: &OffDesktopPolicy{AllowedHosts: []string{u.Host}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for AwaitingApproval
	deadline := time.Now().Add(2 * time.Second)
	var snap workflow.State
	for time.Now().Before(deadline) {
		snap = run.Snapshot()
		if snap.Phase == workflow.AwaitingApproval {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snap.Phase != workflow.AwaitingApproval {
		t.Fatalf("expected AwaitingApproval, got %s", snap.Phase)
	}
	if called {
		t.Fatal("HTTP endpoint was called before human approval")
	}
	if err := run.Send(ctx, Control{Kind: "deny", ActionID: snap.ActionID(p), Epoch: snap.Epoch}); err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Cancelled || res.State.Cause != workflow.FailureHumanDenied {
		t.Fatalf("expected Cancelled/human_denied, got phase=%s cause=%s", res.State.Phase, res.State.Cause)
	}
	if called {
		t.Fatal("HTTP endpoint was called despite human denial")
	}
}
