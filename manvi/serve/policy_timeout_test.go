package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/repomap"
)

// A slow code_graph.json read in policy.check.file returns within the fallback
// budget without stalling the read loop, degrades honestly to a nil subsystem
// map, and populates the cache once the background load completes.
func TestPolicyCheckFileSlowCodeGraphDegradesWithinBudget(t *testing.T) {
	root := t.TempDir()
	graphPath := filepath.Join(root, ".devcouncil", "graph", "code_graph.json")
	if err := os.MkdirAll(filepath.Dir(graphPath), 0o750); err != nil {
		t.Fatal(err)
	}
	graphJSON := `{
		"schema_version": 2,
		"nodes": [
			{"id": "a", "path": "pkg/a/planned.go", "area": "pkg/a", "kind": "function"},
			{"id": "b", "path": "pkg/b/neighbor.go", "area": "pkg/b", "kind": "function"}
		],
		"edges": [
			{"source": "a", "target": "b", "kind": "calls", "confidence": "extracted"}
		]
	}`
	if err := os.WriteFile(graphPath, []byte(graphJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	oldBudget := subsystemLoadBudget
	oldLoader := loadCodeGraph
	subsystemLoadBudget = 30 * time.Millisecond
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	finished := make(chan struct{})
	var calls atomic.Int32
	loadCodeGraph = func(path string) (*repomap.Map, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		m, err := repomap.LoadIfPresent(path)
		close(finished)
		return m, err
	}
	defer func() {
		subsystemLoadBudget = oldBudget
		loadCodeGraph = oldLoader
	}()

	s := startSession(t, t.Context(), Options{
		HardRules:      true,
		AllowNeighbors: true,
		Posture:        PostureDevCouncil,
	})

	scope := &HostScope{TaskID: "TASK-1", PlannedFiles: []string{"pkg/a/planned.go"}}
	params, err := json.Marshal(FileCheckParams{Root: root, Path: "pkg/b/neighbor.go", Op: "modify", Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s.send("check-1", OpPolicyCheckFile, string(params))
	resp := s.await("check-1", time.Second)
	elapsed := time.Since(start)
	if !resp.OK {
		t.Fatalf("policy.check.file failed: %+v", resp.Error)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("policy.check.file took %v with a stalled code_graph.json load (budget %v)", elapsed, subsystemLoadBudget)
	}
	var degradedDecision policy.Decision
	if err := json.Unmarshal(resp.Result, &degradedDecision); err != nil {
		t.Fatal(err)
	}
	if !containsDegraded(degradedDecision, "repo_map.unavailable") {
		t.Fatalf("expected honest degradation repo_map.unavailable while graph load stalled, got %+v", degradedDecision)
	}

	// Hard rules still deny while the graph load is stalled.
	envParams, err := json.Marshal(FileCheckParams{Root: root, Path: ".env", Op: "write"})
	if err != nil {
		t.Fatal(err)
	}
	s.send("check-env", OpPolicyCheckFile, string(envParams))
	envResp := s.await("check-env", time.Second)
	if !envResp.OK {
		t.Fatalf("policy.check.file .env failed: %+v", envResp.Error)
	}
	var d policy.Decision
	if err := json.Unmarshal(envResp.Result, &d); err != nil {
		t.Fatal(err)
	}
	if d.Action != policy.Deny || d.Severity != policy.Hard {
		t.Fatalf(".env decision = %+v, want hard deny", d)
	}

	// Only one background load was spawned despite two requests.
	<-started
	if got := calls.Load(); got != 1 {
		t.Fatalf("loadCodeGraph calls = %d, want 1 (in-flight deduplication)", got)
	}

	// Once released, the background load finishes and populates the cache.
	close(release)
	<-finished
	// Give the goroutine a brief moment to store the entry under c.mu.
	deadline := time.Now().Add(time.Second)
	for {
		s.send("check-cached", OpPolicyCheckFile, string(params))
		cachedResp := s.await("check-cached", time.Second)
		if !cachedResp.OK {
			t.Fatalf("cached policy.check.file failed: %+v", cachedResp.Error)
		}
		var cachedDecision policy.Decision
		if err := json.Unmarshal(cachedResp.Result, &cachedDecision); err != nil {
			t.Fatal(err)
		}
		if !cachedDecision.Blocked() && !containsDegraded(cachedDecision, "repo_map.unavailable") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache was not populated after background load completed: %+v", cachedDecision)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("loadCodeGraph calls after cache warm = %d, want 1", got)
	}
}
