package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

type stubCritic struct{}

type fakeScanDevmap struct {
	status *mapclient.Status
}

type fakeScanBoard struct{}

type moduleFunc func(*Router) error

// Every registered error code and workbenchHostError mapping must emit a
// canonical uppercase E_* code and a policy-defined retryable flag.
func TestCanonicalErrorRegistryAndWorkbenchHostErrorContract(t *testing.T) {
	for code, policy := range canonicalErrorPolicies {
		if !isCanonicalErrorCode(code) {
			t.Errorf("registered code %q is not a canonical uppercase E_* code", code)
		}
		if policy.Code != code {
			t.Errorf("policy key %q disagrees with policy.Code %q", code, policy.Code)
		}
		got := newServeError(code, "detail")
		if got.Code != code || got.Retryable != policy.Retryable {
			t.Errorf("newServeError(%q) = %+v, want code=%q retryable=%v", code, got, code, policy.Retryable)
		}
	}

	// All required store.WorkbenchError codes map to canonical E_* codes and
	// policy-defined retryable values.
	requiredMappings := map[string]errorPolicy{
		"invalid_input":        {Code: ErrBadRequest, Retryable: false},
		"busy":                 {Code: ErrBusy, Retryable: true},
		"not_found":            {Code: ErrNotFound, Retryable: false},
		"unavailable":          {Code: ErrUnavailable, Retryable: true},
		"revision_conflict":    {Code: ErrRevisionConflict, Retryable: false},
		"request_conflict":     {Code: ErrRequestConflict, Retryable: false},
		"closed":               {Code: ErrClosed, Retryable: false},
		"unreadable_remainder": {Code: ErrUnreadableRemainder, Retryable: false},
	}
	for rawCode, want := range requiredMappings {
		got := workbenchHostError("workbench", &store.WorkbenchError{Code: rawCode, Message: "refused"})
		if !isCanonicalErrorCode(got.Code) {
			t.Errorf("workbenchHostError(%q) produced non-canonical code %q", rawCode, got.Code)
		}
		if got.Code != want.Code || got.Retryable != want.Retryable {
			t.Errorf("workbenchHostError(%q) = {Code:%q Retryable:%v}, want {Code:%q Retryable:%v}",
				rawCode, got.Code, got.Retryable, want.Code, want.Retryable)
		}
	}

	// Every entry in workbenchCodeMap must resolve to a registered canonical code.
	for rawCode := range workbenchCodeMap {
		got := workbenchHostError("workbench", &store.WorkbenchError{Code: rawCode, Message: "refused"})
		if !isCanonicalErrorCode(got.Code) {
			t.Errorf("workbenchCodeMap[%q] -> %q is not a canonical code", rawCode, got.Code)
		}
	}

	// Unknown store codes fall back to a canonical E_* code, never raw lowercase.
	unknown := workbenchHostError("workbench", &store.WorkbenchError{Code: "future_lowercase_code", Message: "boom"})
	if !isCanonicalErrorCode(unknown.Code) || unknown.Retryable {
		t.Errorf("unknown store code = %+v, want canonical non-retryable fallback", unknown)
	}

	// Typed *Error values survive workbenchHostError with their exact Code and Retryable.
	typed := harnessBusy("checkout is held")
	gotTyped := workbenchHostError("verification", typed)
	if gotTyped != typed || gotTyped.Code != ErrHarnessBusy || !gotTyped.Retryable {
		t.Errorf("typed *Error altered by workbenchHostError: %+v", gotTyped)
	}

	// Harness materialise error maps to canonical E_HARNESS_MATERIALISE.
	mat := workbenchHostError("managed", &harnessMaterialiseError{cause: errors.New("disk full")})
	if mat.Code != ErrHarnessMaterialise || mat.Retryable {
		t.Errorf("materialise error = %+v, want %s retryable=false", mat, ErrHarnessMaterialise)
	}
}

func TestHelloAdvertisesCanonicalErrorsAtProtocolVersion1(t *testing.T) {
	responses := roundTrip(t, Options{}, Request{ID: "h1", Op: OpHello})
	if len(responses) != 1 || !responses[0].OK {
		t.Fatalf("hello failed: %+v", responses)
	}
	var res HelloResult
	if err := json.Unmarshal(responses[0].Result, &res); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if res.Protocol != 1 {
		t.Errorf("protocol = %d, want 1", res.Protocol)
	}
	if !res.CanonicalErrors {
		t.Errorf("canonical_errors = false, want true")
	}
}

func TestVerifyPreservesTypedErrorsAndShutdownRetryable(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)

	// 1. canonicalRepoRoot failure (non-git directory) preserves E_BAD_ROOT and Retryable=false.
	nonGitDir := t.TempDir()
	runner, err := NewVerifyRunner(VerifyDeps{
		Client: client,
		Critic: stubCritic{},
		Devmap: func(string) DevmapClient { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	badRootParams, err := json.Marshal(VerifyTaskParams{
		RequestID: "req-bad-root",
		ItemID:    "item-1",
		Worktree:  nonGitDir,
		Base:      "HEAD",
		Head:      "HEAD",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.Start(t.Context(), badRootParams)
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != ErrBadRoot || typed.Retryable {
		t.Fatalf("canonicalRepoRoot error = %T (%v), want *Error{Code:%s Retryable:false}", err, err, ErrBadRoot)
	}
	wireBadRoot := workbenchHostError("verification", err)
	if wireBadRoot.Code != ErrBadRoot || wireBadRoot.Retryable {
		t.Fatalf("wire bad root = %+v, want Code=%s Retryable=false", wireBadRoot, ErrBadRoot)
	}

	// 2. Lease refusal preserves E_HARNESS_BUSY and Retryable=true end to end.
	repo := initTestGitRepo(t)
	busyRunner, err := NewVerifyRunner(VerifyDeps{
		Client: client,
		Critic: stubCritic{},
		Devmap: func(string) DevmapClient { return nil },
		Lease: func(string) (func(), *Error) {
			return nil, harnessBusy("worktree %s is held by a managed run", repo)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = busyRunner.Close() })

	leaseParams, err := json.Marshal(VerifyTaskParams{
		RequestID: "req-lease",
		ItemID:    "item-1",
		Worktree:  repo,
		Base:      "HEAD",
		Head:      "HEAD",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = busyRunner.Start(t.Context(), leaseParams)
	var leaseErr *Error
	if !errors.As(err, &leaseErr) || leaseErr.Code != ErrHarnessBusy || !leaseErr.Retryable {
		t.Fatalf("lease error = %T (%v), want *Error{Code:%s Retryable:true}", err, err, ErrHarnessBusy)
	}
	wireLease := workbenchHostError("verification", err)
	if wireLease.Code != ErrHarnessBusy || !wireLease.Retryable {
		t.Fatalf("wire lease error = %+v, want Code=%s Retryable=true", wireLease, ErrHarnessBusy)
	}

	// 3. Closed verification worker maps to canonical non-retryable E_CLOSED.
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	closedParams, err := json.Marshal(VerifyTaskParams{
		RequestID: "req-closed",
		ItemID:    "item-1",
		Worktree:  repo,
		Base:      "HEAD",
		Head:      "HEAD",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.Start(t.Context(), closedParams)
	wireClosed := workbenchHostError("verification", err)
	if wireClosed.Code != ErrClosed || wireClosed.Retryable {
		t.Fatalf("closed verify worker = %+v, want Code=%s Retryable=false", wireClosed, ErrClosed)
	}
}

func TestManagedBusyAndShutdownRetryableAlignment(t *testing.T) {
	// Managed harness busy is retryable: true.
	hb := harnessBusy("checkout busy")
	if hb.Code != ErrHarnessBusy || !hb.Retryable {
		t.Fatalf("harnessBusy = %+v, want Code=%s Retryable=true", hb, ErrHarnessBusy)
	}

	// Scan runner shutdown is retryable: false.
	repo := initTestGitRepo(t)
	scanRunner, err := NewScanRunner(ScanDeps{
		Devmap: func(string) ScanDevmap {
			return fakeScanDevmap{status: &mapclient.Status{
				NodeCount:    1,
				ReaderReady:  true,
				QueryReady:   true,
				IsFresh:      true,
				GenerationID: 1,
			}}
		},
		Text:  func(string) ScanText { return nil },
		Board: fakeScanBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := scanRunner.Close(); err != nil {
		t.Fatal(err)
	}
	scanParams, err := json.Marshal(GapScanParams{RepoRoot: repo})
	if err != nil {
		t.Fatal(err)
	}
	_, scanErr := scanRunner.Start(t.Context(), scanParams)
	if scanErr == nil || scanErr.Code != ErrClosed || scanErr.Retryable {
		t.Fatalf("closed scan runner = %+v, want Code=%s Retryable=false", scanErr, ErrClosed)
	}

	// Socket server shutdown refusals are retryable: false.
	ss := &SocketServer{closing: true}
	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = c2.Close()
	})
	_, _, sockErr := ss.takeover(t.Context(), c1)
	if sockErr == nil || sockErr.Code != ErrControllerBusy || sockErr.Retryable {
		t.Fatalf("closing socket takeover = %+v, want Code=%s Retryable=false", sockErr, ErrControllerBusy)
	}

	// Context cancellation during takeover wait is also retryable: false.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ssWait := &SocketServer{
		ctrl: &controller{
			conn:   c2,
			cancel: func() {},
			done:   make(chan struct{}),
		},
	}
	_, _, cancelErr := ssWait.takeover(ctx, c1)
	if cancelErr == nil || cancelErr.Code != ErrControllerBusy || cancelErr.Retryable {
		t.Fatalf("cancelled socket takeover = %+v, want Code=%s Retryable=false", cancelErr, ErrControllerBusy)
	}
}

func TestPanicAndMarshalErrorsAreSanitizedOnTheWire(t *testing.T) {
	secretPanic := "secret-internal-token-0xdeadbeef"
	var diag bytes.Buffer
	var out bytes.Buffer
	s := New(&out, Options{
		Diagnostics: &diag,
		Modules: []Module{
			moduleFunc(func(r *Router) error {
				if err := r.Register("test.panic", func(context.Context, json.RawMessage) (any, *Error) {
					panic(secretPanic)
				}); err != nil {
					return err
				}
				return r.Register("test.unmarshalable", func(context.Context, json.RawMessage) (any, *Error) {
					return make(chan int), nil
				})
			}),
		},
	})

	s.dispatch(t.Context(), Request{ID: "p1", Op: "test.panic"})
	s.dispatch(t.Context(), Request{ID: "m1", Op: "test.unmarshalable"})
	if err := s.flush(); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d response lines, want 2:\n%s", len(lines), out.String())
	}

	var panicResp, marshalResp Response
	if err := json.Unmarshal([]byte(lines[0]), &panicResp); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &marshalResp); err != nil {
		t.Fatal(err)
	}

	if panicResp.OK || panicResp.Error == nil || panicResp.Error.Code != ErrInternal || panicResp.Error.Retryable {
		t.Fatalf("panic response = %+v, want E_INTERNAL retryable=false", panicResp)
	}
	if strings.Contains(panicResp.Error.Message, secretPanic) || strings.Contains(panicResp.Error.Message, "goroutine") {
		t.Errorf("wire panic message leaked internals: %q", panicResp.Error.Message)
	}
	if !strings.Contains(diag.String(), secretPanic) || !strings.Contains(diag.String(), "goroutine") {
		t.Errorf("diagnostics missing panic value or stack trace:\n%s", diag.String())
	}

	if marshalResp.OK || marshalResp.Error == nil || marshalResp.Error.Code != ErrInternal || marshalResp.Error.Retryable {
		t.Fatalf("marshal response = %+v, want E_INTERNAL retryable=false", marshalResp)
	}
	if strings.Contains(marshalResp.Error.Message, "chan int") || strings.Contains(marshalResp.Error.Message, "json:") {
		t.Errorf("wire marshal error leaked Go type details: %q", marshalResp.Error.Message)
	}
	if !strings.Contains(diag.String(), "chan int") {
		t.Errorf("diagnostics missing marshal error details:\n%s", diag.String())
	}
}

func (stubCritic) Judge(context.Context, string, string, int) (string, error) {
	return "", nil
}

func (f fakeScanDevmap) Status(context.Context) (*mapclient.Status, error) { return f.status, nil }
func (fakeScanDevmap) Dead(context.Context) (mapclient.Result[mapclient.DeadSymbol], error) {
	return mapclient.Result[mapclient.DeadSymbol]{}, nil
}
func (fakeScanDevmap) Advanced(context.Context, mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	return mapclient.AdvancedResult{}, nil
}

func (fakeScanBoard) Workbench(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (f moduleFunc) Configure(r *Router) error { return f(r) }

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	return dir
}
