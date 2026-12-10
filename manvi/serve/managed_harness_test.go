package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/harness"
)

// These tests run a managed attempt over a real task store (the store-backed
// ones; see managed_lifecycle_test.go) in a real git work tree, with a harness
// delivered ephemerally through codingagent.Options.SessionInstructions.

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	// #nosec G304 -- test helper reading under t.TempDir.
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func harnessLifecycle(t *testing.T, root, provider string, captured *atomic.Value, starts *atomic.Int32) *managedLifecycle {
	t.Helper()
	var m *managedLifecycle
	m = newManagedLifecycleAt(t, root, provider, func(ctx context.Context, o codingagent.Options) *managedTestSession {
		starts.Add(1)
		captured.Store(o.SessionInstructions)
		s := m.fixtureSession(ctx, o)
		s.withRequest = false
		return s
	})
	resolver := newTestResolver(t)
	bad := harness.Spec{Name: "bad", Sections: []harness.Section{{Name: "policy", Order: 70, Text: "takes an essential name"}}}
	if err := resolver.Catalogue.Register(bad); err != nil {
		t.Fatal(err)
	}
	if err := m.runner.SetHarness(resolver); err != nil {
		t.Fatal(err)
	}
	return m
}

func preparing(requestID, harnessMember string) json.RawMessage {
	member := ""
	if harnessMember != "" {
		member = `,"harness":` + harnessMember
	}
	return json.RawMessage(`{"id":"run","request_id":"` + requestID + `","expected_revision":1` + member + `}`)
}

func activate(t *testing.T, m *managedLifecycle, p ManagedPrepared) {
	t.Helper()
	raw := `{"id":"run","owner_id":"` + p.Owner + `","session_id":"` + p.Session + `","process_id":123,"process_start":"fixture-native-observation"}`
	if _, err := m.runner.Activate(t.Context(), json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
}

func TestManagedHarnessIsInjectedEphemerallyWithoutTouchingCheckout(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "project rules\n"})
	var captured atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "claude", &captured, &starts)

	prepared, err := m.runner.Prepare(t.Context(), preparing("launch", `{"kind":"named","name":"registered"}`))
	if err != nil {
		t.Fatal(err)
	}
	spec, _, err := harness.Resolve("registered", m.runner.harness.catalogue())
	if err != nil {
		t.Fatal(err)
	}
	if prepared.HarnessDigest != spec.Digest() {
		t.Fatalf("prepared digest = %q, want the spec's %q", prepared.HarnessDigest, spec.Digest())
	}
	if prepared.HarnessRecovery != "" {
		t.Fatalf("prepared recovery = %q, want empty", prepared.HarnessRecovery)
	}
	instr, _ := captured.Load().(string)
	if !strings.Contains(instr, "house-rules") {
		t.Fatalf("SessionInstructions missing harness sections:\n%s", instr)
	}
	// Checkout files must NEVER be mutated before, during, or after the run.
	if got := readFile(t, root, "CLAUDE.md"); got != "project rules\n" {
		t.Fatalf("CLAUDE.md was mutated during live run:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".devcouncil", "managed-harness-pending.json")); !os.IsNotExist(err) {
		t.Fatalf("managed-harness-pending.json was created: err=%v", err)
	}
	if status := gitIn(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("checkout dirty during live run: %q", status)
	}

	activate(t, m, prepared)
	run, raw := m.finished()
	if run.State != "exited" {
		t.Fatalf("the run ended %s: %s", run.State, raw)
	}

	if got := readFile(t, root, "CLAUDE.md"); got != "project rules\n" {
		t.Fatalf("CLAUDE.md changed after run:\n%s", got)
	}
	if status := gitIn(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("checkout dirty after run: %q", status)
	}
	var configuration map[string]any
	if err := json.Unmarshal([]byte(run.Configuration), &configuration); err != nil {
		t.Fatalf("effective_configuration is no longer a JSON object: %v", err)
	}
	if configuration["harness_digest"] != spec.Digest() {
		t.Fatalf("effective configuration carries %v, want the digest %s", configuration["harness_digest"], spec.Digest())
	}
	for _, key := range []string{"cwd", "sandbox", "model"} {
		if _, ok := configuration[key]; !ok {
			t.Errorf("the adapter's own description lost %q", key)
		}
	}
	turn, _ := m.session.sent.Load().(string)
	preface, _, _ := strings.Cut(turn, "\n\n# Task brief v1\n\n")
	if strings.Contains(preface, "BEGIN MANVI HARNESS") || strings.Contains(preface, "CLAUDE.md") {
		t.Fatalf("the turn preface should not reference on-disk harness files:\n%s", preface)
	}
}

// An attempt with no harness is what it always was: no SessionInstructions,
// nothing in the configuration, nothing added to the checkout.
func TestManagedAttemptWithoutAHarnessIsUnchanged(t *testing.T) {
	root := scanRepo(t, map[string]string{"AGENTS.md": "rules\n"})
	var captured atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "codex", &captured, &starts)
	prepared, err := m.runner.Prepare(t.Context(), preparing("launch", ""))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.HarnessDigest != "" {
		t.Fatalf("a digest appeared with no harness: %q", prepared.HarnessDigest)
	}
	if instr, _ := captured.Load().(string); instr != "" {
		t.Fatalf("SessionInstructions = %q, want empty", instr)
	}
	activate(t, m, prepared)
	run, _ := m.finished()
	if strings.Contains(run.Configuration, "harness_digest") {
		t.Fatalf("the configuration names a harness there was none of: %s", run.Configuration)
	}
	if got := readFile(t, root, "AGENTS.md"); got != "rules\n" {
		t.Fatalf("an attempt with no harness changed the checkout: %q", got)
	}
}

// If the provider rejects session instructions at start, Prepare fails closed
// without mutating the checkout and records the run failed.
func TestManagedProviderRejectionFailsClosedWithoutTouchingCheckout(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "rules\n"})
	var captured atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "claude", &captured, &starts)
	m.runner.factory = func(ctx context.Context, o codingagent.Options) (ManagedSession, error) {
		starts.Add(1)
		captured.Store(o.SessionInstructions)
		return nil, errors.New("provider rejected session instructions")
	}

	_, err := m.runner.Prepare(t.Context(), preparing("launch", `{"kind":"named","name":"registered"}`))
	if err == nil || !strings.Contains(err.Error(), "provider rejected session instructions") {
		t.Fatalf("Prepare err = %v, want provider rejection", err)
	}
	run, raw := m.finished()
	if run.State != "failed" && run.State != "unresolved" {
		t.Fatalf("the aborted run is recorded %s, want failed or unresolved: %s", run.State, raw)
	}
	if got := readFile(t, root, "CLAUDE.md"); got != "rules\n" {
		t.Fatalf("CLAUDE.md was mutated: %q", got)
	}
	if status := gitIn(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("checkout dirty after provider rejection: %q", status)
	}
}

// A harness whose rendered instructions exceed the 128 KiB combined turn budget
// fails closed before spawning any provider process.
func TestManagedOversizedHarnessFailsClosedBeforeSpawn(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "rules\n"})
	var captured atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "claude", &captured, &starts)
	huge := harness.Spec{
		Name:     "huge",
		Sections: []harness.Section{{Name: "house-rules", Order: 70, Text: strings.Repeat("x", codingagent.MaxTurnBytes)}},
	}
	if err := m.runner.harness.Catalogue.Register(huge); err != nil {
		t.Fatal(err)
	}

	_, err := m.runner.Prepare(t.Context(), preparing("launch", `{"kind":"named","name":"huge"}`))
	if err == nil {
		t.Fatal("Prepare admitted oversized harness, want refusal")
	}
	if starts.Load() != 0 {
		t.Fatalf("provider started %d times for oversized harness, want 0", starts.Load())
	}
	if status := gitIn(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("checkout dirty after oversized harness refusal: %q", status)
	}
}

// A refused harness is refused before anything is claimed: the saved attempt
// stays prepared and the host can send it again, corrected.
func TestManagedRefusedHarnessLeavesTheAttemptPrepared(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "rules\n"})
	var captured atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "claude", &captured, &starts)

	for name, member := range map[string]string{
		"reserved section name": `{"kind":"named","name":"bad"}`,
		"unknown spec":          `{"kind":"named","name":"nonesuch"}`,
		"inline":                `{"kind":"inline","name":"x"}`,
	} {
		_, err := m.runner.Prepare(t.Context(), preparing("launch-"+name, member))
		var typed *Error
		if !errors.As(err, &typed) || (typed.Code != ErrHarnessRefused && typed.Code != ErrHarnessNotFound) {
			t.Fatalf("%s: err = %v, want a typed harness refusal", name, err)
		}
	}
	if starts.Load() != 0 {
		t.Fatal("a process was started for a refused harness")
	}
	if got := readFile(t, root, "CLAUDE.md"); got != "rules\n" {
		t.Fatalf("a refused harness changed the checkout: %q", got)
	}
	m.runner.mu.Lock()
	job := m.runner.jobs["run"]
	m.runner.mu.Unlock()
	if job != nil {
		enhancementWait(t, job.done)
	}
	if run, _, err := m.runner.run(t.Context(), "run"); err != nil || run.State != "prepared" {
		t.Fatalf("a refused harness consumed the attempt: state=%s err=%v", run.State, err)
	}
	prepared, err := m.runner.Prepare(t.Context(), preparing("corrected", ""))
	if err != nil {
		t.Fatalf("the corrected attempt was not admitted: %v", err)
	}
	activate(t, m, prepared)
	m.finished()
}

// Stopping a live harnessed run (or an ungraceful crash) leaves zero checkout
// mutation because harness instructions live solely in the ephemeral session.
func TestManagedStopLeavesCheckoutClean(t *testing.T) {
	root := scanRepo(t, map[string]string{"AGENTS.md": "rules\n"})
	var m *managedLifecycle
	var captured atomic.Value
	var starts atomic.Int32
	m = harnessLifecycle(t, root, "codex", &captured, &starts)
	// A session that is waiting on a human never finishes by itself.
	m.runner.factory = func(ctx context.Context, o codingagent.Options) (ManagedSession, error) {
		captured.Store(o.SessionInstructions)
		s := m.fixtureSession(ctx, o)
		m.session = s
		return s, nil
	}
	prepared, err := m.runner.Prepare(t.Context(), preparing("launch", `{"kind":"named","name":"registered"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "AGENTS.md"); got != "rules\n" {
		t.Fatalf("AGENTS.md was mutated during live run:\n%s", got)
	}
	activate(t, m, prepared)
	m.awaitDecisions(1)
	if err := m.runner.Stop(stopRequest()); err != nil {
		t.Fatal(err)
	}
	m.finished()
	if got := readFile(t, root, "AGENTS.md"); got != "rules\n" {
		t.Fatalf("a stopped run changed the checkout:\n%s", got)
	}
	if status := gitIn(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("the stopped run's diff is dirty: %q", status)
	}
}
