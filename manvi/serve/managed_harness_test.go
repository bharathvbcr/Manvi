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
// ones; see managed_lifecycle_test.go) in a real git work tree, with a harness.
// Harnesses are delivered ephemerally over the provider session channel
// (codingagent.Options.Instructions) and never mutate CLAUDE.md, AGENTS.md, or
// .devcouncil/managed-harness-pending.json on disk.

func harnessLifecycle(t *testing.T, root, provider string, capturedInstructions *atomic.Value, starts *atomic.Int32) *managedLifecycle {
	t.Helper()
	var m *managedLifecycle
	m = newManagedLifecycleAt(t, root, provider, func(ctx context.Context, o codingagent.Options) *managedTestSession {
		starts.Add(1)
		capturedInstructions.Store(o.Instructions)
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

func TestManagedHarnessIsDeliveredEphemerallyAndNeverTouchesDisk(t *testing.T) {
	for _, tc := range []struct {
		provider string
		file     string
	}{
		{provider: "claude", file: "CLAUDE.md"},
		{provider: "codex", file: "AGENTS.md"},
		{provider: "agy", file: "AGENTS.md"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			root := scanRepo(t, map[string]string{tc.file: "project rules\n"})
			var gotInstructions atomic.Value
			var starts atomic.Int32
			m := harnessLifecycle(t, root, tc.provider, &gotInstructions, &starts)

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
			instructions, _ := gotInstructions.Load().(string)
			wantInstructions := renderHarnessInstructions(spec)
			if instructions != wantInstructions || instructions == "" {
				t.Fatalf("session instructions = %q, want %q", instructions, wantInstructions)
			}
			if got := readFile(t, root, tc.file); got != "project rules\n" {
				t.Fatalf("managed run modified %s on disk during prepare:\n%s", tc.file, got)
			}
			if _, err := os.Stat(filepath.Join(root, ".devcouncil", "managed-harness-pending.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("managed-harness-pending.json must never be created: err=%v", err)
			}
			activate(t, m, prepared)
			run, raw := m.finished()
			if run.State != "exited" {
				t.Fatalf("the run ended %s: %s", run.State, raw)
			}
			if got := readFile(t, root, tc.file); got != "project rules\n" {
				t.Fatalf("managed run modified %s on disk after exit:\n%s", tc.file, got)
			}
			if status := gitIn(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("the run's diff is not clean: %q", status)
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
		})
	}
}

// An attempt with no harness passes empty Instructions and leaves the checkout untouched.
func TestManagedAttemptWithoutAHarnessIsUnchanged(t *testing.T) {
	root := scanRepo(t, map[string]string{"AGENTS.md": "rules\n"})
	var gotInstructions atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "codex", &gotInstructions, &starts)
	prepared, err := m.runner.Prepare(t.Context(), preparing("launch", ""))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.HarnessDigest != "" {
		t.Fatalf("a digest appeared with no harness: %q", prepared.HarnessDigest)
	}
	if got, _ := gotInstructions.Load().(string); got != "" {
		t.Fatalf("instructions = %q, want empty", got)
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

// A refused harness is refused before anything is claimed: the saved attempt
// stays prepared and the host can send it again, corrected.
func TestManagedRefusedHarnessLeavesTheAttemptPrepared(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "rules\n"})
	var gotInstructions atomic.Value
	var starts atomic.Int32
	m := harnessLifecycle(t, root, "claude", &gotInstructions, &starts)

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
