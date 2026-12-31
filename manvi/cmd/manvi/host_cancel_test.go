package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

// A session keeps the programs it was built with for its whole life, so none is
// built around lookups its caller gave up on: it would report no code graph
// from then on.
func TestNoSessionForAGivenUpCaller(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()
	reg := newTestRegistry(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := newSessionState(gone, reg, "S1", "", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// A lookup too slow to answer builds no session, and the next try does.
func TestNoSessionAroundASlowLookup(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()
	for _, env := range []string{"MANVI_STORE_BINARY", "MANVI_MAP_BINARY", "MANVI_VERIFY_BINARY", "MANVI_DEVMAP_MCP_BINARY"} {
		t.Setenv(env, "")
	}
	reg := newTestRegistry(t)
	tiny := hostprogram.WithLookupLimit(t.Context(), 0)
	_, err := newSessionState(tiny, reg, "S1", "", nil)
	var slow *hostprogram.SlowLookup
	if !errors.As(err, &slow) || !strings.HasPrefix(err.Error(), "looking for ") || !strings.HasSuffix(err.Error(), " took too long; try again") {
		t.Errorf("session: err = %v", err)
	}
	if _, err := newSessionState(t.Context(), reg, "S1", "", nil); err != nil {
		t.Fatalf("second try: %v", err)
	}

	options := codingagent.Options{Provider: "claude", Mode: "edit", Cwd: root}
	if err := attachManagedServers(tiny, &options); !errors.As(err, &slow) {
		t.Errorf("managed servers: err = %v", err)
	}
	options = codingagent.Options{Provider: "claude", Mode: "edit", Cwd: root}
	if err := attachManagedServers(t.Context(), &options); err != nil {
		t.Errorf("managed servers, second try: %v", err)
	}
}

// The CLI review's store is one it records into for the whole review.
func TestNoReviewStoreAroundASlowLookup(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()
	t.Setenv("MANVI_STORE_BINARY", "")
	reg := newTestRegistry(t)
	db := filepath.Join(t.TempDir(), "review.sqlite")
	_, cleanup, err := buildCLIReviewModule(hostprogram.WithLookupLimit(t.Context(), 0), reg, db, false, nil)
	if err == nil {
		cleanup()
	}
	var slow *hostprogram.SlowLookup
	if !errors.As(err, &slow) || err.Error() != "looking for dcstore took too long; try again" {
		t.Errorf("err = %v", err)
	}
	_, cleanup, err = buildCLIReviewModule(t.Context(), reg, db, false, nil)
	if err != nil {
		t.Fatalf("second try: %v", err)
	}
	cleanup()
}

// A sub-agent's surface in its own worktree keeps its code map and search for
// the child's whole turn.
func TestNoSubAgentSurfaceAroundASlowLookup(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_POLICY_FILE_MODE", "advisory")
	for _, env := range []string{"MANVI_MAP_BINARY", "MANVI_SEARCH_BINARY", "MANVI_GREP_BINARY"} {
		t.Setenv(env, "")
	}
	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(t.Context(), flagReg)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}
	provider := &isolatedWorktreeProvider{}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider: provider, models: models, model: "worker-model", registry: pipeline,
		native: native, systemPrompt: "You are an isolated worker.", meter: &subAgentMeter{},
	})
	args := json.RawMessage(`{"tasks":[{"label":"reader","prompt":"READER: inspect shared.txt","workspace":"worktree","read_only":true}]}`)
	spawn := func(ctx context.Context) string {
		res := pipeline.Run(ctx, tools.Call{ID: "spawn", Name: "devcouncil_spawn_subagents", Arguments: args})
		var payload struct {
			Results []struct {
				Path string `json:"worktree_path"`
			} `json:"results"`
		}
		if json.Unmarshal([]byte(res.Text), &payload) == nil {
			for _, r := range payload.Results {
				if r.Path != "" {
					t.Cleanup(func() {
						_, _ = (&devcouncil.GitWorktreeCoordinator{Root: repo}).ReleaseWorktree(context.WithoutCancel(ctx),
							&devcouncil.WorkspaceLease{Path: r.Path, ContainerDir: filepath.Dir(r.Path)}, false)
					})
				}
			}
		}
		return res.Text
	}
	const refused = "took too long; try again"
	if said := spawn(hostprogram.WithLookupLimit(t.Context(), 0)); !strings.Contains(said, refused) {
		t.Errorf("a surface was built: %s", said)
	}
	if said := spawn(t.Context()); strings.Contains(said, refused) || !strings.Contains(said, "reader verified parent baseline") {
		t.Errorf("second try: %s", said)
	}
}
