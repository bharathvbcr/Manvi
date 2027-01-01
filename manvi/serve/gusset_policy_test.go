//go:build cgo

package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/bharathvbcr/gusset"
)

type countingPolicyMatcher struct {
	inner policy.Matcher
	calls int
}

func (m *countingPolicyMatcher) MatchAny(patterns []string, name string) (bool, error) {
	m.calls++
	return m.inner.MatchAny(patterns, name)
}

func (m *countingPolicyMatcher) MatchAnyFold(patterns []string, name string) (bool, error) {
	m.calls++
	return m.inner.MatchAnyFold(patterns, name)
}

type errPolicyMatcher struct {
	err error
}

func (m errPolicyMatcher) MatchAny([]string, string) (bool, error)     { return false, m.err }
func (m errPolicyMatcher) MatchAnyFold([]string, string) (bool, error) { return false, m.err }

// TestEvaluateHostWriteUsesGussetMatcher verifies that Unix cgo builds route
// evaluateHostWrite and command checks through the linked Gusset matcher.
func TestEvaluateHostWriteUsesGussetMatcher(t *testing.T) {
	gm := gussetcheck.Matcher()
	if gm == nil {
		t.Fatal("gussetcheck.Matcher() returned nil on cgo build")
	}

	root := t.TempDir()
	counted := &countingPolicyMatcher{inner: gm}
	srv := New(nil, hostOpts())
	srv.matcher = counted

	d := srv.evaluateHostWrite(root, ".env", dc.OpModify, false, nil)
	if !d.Blocked() {
		t.Fatalf("evaluateHostWrite(.env) was not blocked: %+v", d)
	}
	if counted.calls == 0 {
		t.Fatal("evaluateHostWrite did not invoke the Gusset matcher")
	}

	beforeCmd := counted.calls
	cmdDecision, rpcErr := srv.checkCommand(t.Context(), CommandCheckParams{
		Command:         "echo hi > notes.txt",
		Root:            root,
		AllowedCommands: []string{"echo *"},
	})
	if rpcErr != nil {
		t.Fatalf("checkCommand returned error: %+v", rpcErr)
	}
	if cmdDecision.Blocked() {
		t.Fatalf("checkCommand unexpectedly blocked: %+v", cmdDecision)
	}
	if counted.calls == beforeCmd {
		t.Fatal("checkCommand did not invoke the Gusset matcher")
	}
}

// TestGussetAndGoFnmatchDifferentialParity confirms identical allow and deny
// decisions between the linked Gusset matcher and Go fnmatch across host file
// write, scope, and command fixtures.
func TestGussetAndGoFnmatchDifferentialParity(t *testing.T) {
	root := t.TempDir()
	longPath := strings.Repeat("deep/", 1000) + "Secret.PEM"
	overCap := strings.Repeat("x", 16_385)

	gussetSrv := New(nil, hostOpts())
	goSrv := New(nil, hostOpts())
	goSrv.matcher = policy.GoMatcher

	scope := &HostScope{
		PlannedFiles: []string{"src/*.go", "docs/*.md"},
	}

	fileFixtures := []struct {
		name     string
		path     string
		op       dc.Operation
		internal bool
		scope    *HostScope
	}{
		{name: "ordinary source write", path: "src/main.go", op: dc.OpModify},
		{name: "secret dotenv", path: ".env", op: dc.OpModify},
		{name: "secret dotenv uppercase", path: ".ENV", op: dc.OpCreate},
		{name: "secret nested pem uppercase", path: "keys/ID.PEM", op: dc.OpModify},
		{name: "secret long pem over inline frame", path: longPath, op: dc.OpModify},
		{name: "over fnmatch rune cap", path: overCap, op: dc.OpModify},
		{name: "invalid utf8 path", path: "src/\xff\xfe.go", op: dc.OpModify},
		{name: "protected git config", path: ".git/config", op: dc.OpModify},
		{name: "planned scope allow", path: "src/app.go", op: dc.OpModify, scope: scope},
		{name: "unplanned scope deny", path: "cmd/other.go", op: dc.OpModify, scope: scope},
		{name: "internal write allowed", path: "src/internal.go", op: dc.OpModify, internal: true},
	}

	for _, tc := range fileFixtures {
		t.Run("file/"+tc.name, func(t *testing.T) {
			got := gussetSrv.evaluateHostWrite(root, tc.path, tc.op, tc.internal, tc.scope)
			want := goSrv.evaluateHostWrite(root, tc.path, tc.op, tc.internal, tc.scope)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Gusset vs Go fnmatch mismatch for %s:\n  gusset: %+v\n  go:     %+v", tc.name, got, want)
			}
		})
	}

	cmdFixtures := []struct {
		name   string
		params CommandCheckParams
	}{
		{
			name: "allowed go test",
			params: CommandCheckParams{
				Command:          "go test ./...",
				Root:             root,
				AllowedCommands:  []string{"go test *"},
				EnforceAllowlist: true,
			},
		},
		{
			name: "disallowed command",
			params: CommandCheckParams{
				Command:          "curl https://example.com",
				Root:             root,
				AllowedCommands:  []string{"go test *"},
				EnforceAllowlist: true,
			},
		},
		{
			name: "redirect to ordinary file",
			params: CommandCheckParams{
				Command:          "echo hi > notes.txt",
				Root:             root,
				AllowedCommands:  []string{"echo *"},
				EnforceAllowlist: true,
			},
		},
		{
			name: "redirect to secret file",
			params: CommandCheckParams{
				Command:          "echo leak > .env",
				Root:             root,
				AllowedCommands:  []string{"echo *"},
				EnforceAllowlist: true,
			},
		},
	}

	for _, tc := range cmdFixtures {
		t.Run("cmd/"+tc.name, func(t *testing.T) {
			got, gotErr := gussetSrv.checkCommand(t.Context(), tc.params)
			want, wantErr := goSrv.checkCommand(t.Context(), tc.params)
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("error mismatch: gusset=%v, go=%v", gotErr, wantErr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Gusset vs Go fnmatch mismatch for %s:\n  gusset: %+v\n  go:     %+v", tc.name, got, want)
			}
		})
	}
}

// TestEvaluateHostWriteFailsClosedOnPoisonedHandle verifies that a poisoned or
// panicking Gusset handle fails closed (never permits a write or demotes the
// refusal under PostureHost) and drains the Gusset log ring.
func TestEvaluateHostWriteFailsClosedOnPoisonedHandle(t *testing.T) {
	root := t.TempDir()

	// Induce a real panic on a throwaway Gusset handle so we exercise real
	// gusset.ErrPanic and gusset.ErrPoisoned values without disturbing the
	// shared gussetfn handle used by other tests.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := gussetcheck.SelfTest(ctx); err != nil {
		t.Fatalf("SelfTest: %v", err)
	}
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithOpcode(0x7fff_0001))
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			t.Errorf("close the poisoned handle: %v", err)
		}
	}()

	_, panicErr := h.Call(ctx, nil)
	if !errors.Is(panicErr, gusset.ErrPanic) {
		t.Fatalf("first call on panicking handle = %v, want ErrPanic", panicErr)
	}
	_, poisonedErr := h.Call(ctx, nil)
	if !errors.Is(poisonedErr, gusset.ErrPoisoned) {
		t.Fatalf("second call on panicking handle = %v, want ErrPoisoned", poisonedErr)
	}

	// Drain logs after the induced panic to confirm DrainLogs works cleanly.
	var logBuf bytes.Buffer
	if _, err := gussetcheck.DrainLogs(&logBuf); err != nil {
		t.Fatalf("DrainLogs: %v", err)
	}

	for name, engineErr := range map[string]error{
		"ErrPanic":    fmt.Errorf("manvi: gusset engine poisoned the handle: %w", panicErr),
		"ErrPoisoned": fmt.Errorf("manvi: gusset engine poisoned the handle: %w", poisonedErr),
		"Timeout":     context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			srv := New(nil, hostOpts())
			srv.matcher = errPolicyMatcher{err: engineErr}

			d := srv.evaluateHostWrite(root, "src/a.go", dc.OpModify, false, nil)
			if !d.Blocked() {
				t.Fatalf("evaluateHostWrite permitted write on %s: %+v", name, d)
			}
			if d.Rule != policy.RulePathEngineUnavailable {
				t.Errorf("Rule = %q, want %q", d.Rule, policy.RulePathEngineUnavailable)
			}
			if d.Severity != policy.Hard {
				t.Errorf("Severity = %q, want %q (must not be demoted)", d.Severity, policy.Hard)
			}

			cd, rpcErr := srv.checkCommand(t.Context(), CommandCheckParams{
				Command:          "go test ./...",
				Root:             root,
				AllowedCommands:  []string{"go test *"},
				EnforceAllowlist: true,
			})
			if rpcErr != nil {
				t.Fatalf("checkCommand returned RPC error on %s: %+v", name, rpcErr)
			}
			if !cd.Blocked() {
				t.Fatalf("checkCommand permitted command on %s: %+v", name, cd)
			}
			if cd.Rule != policy.RuleCommandEngineUnavailable {
				t.Errorf("command Rule = %q, want %q", cd.Rule, policy.RuleCommandEngineUnavailable)
			}
			if cd.Severity != policy.Hard {
				t.Errorf("command Severity = %q, want %q", cd.Severity, policy.Hard)
			}
		})
	}
}
