package harnessrun

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// Which dcstore a run's store is given: not one the run's own checkout holds.
func TestPipelineStoreIsJudgedByTheRunsRoot(t *testing.T) {
	root := hp.Repo(t)
	standIn := hp.NewStandIn(t, filepath.Join(root, "target"), "dcstore")
	hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	// A standalone task makes building the pipeline use the store at once.
	pipeline, err := BuildPipeline(context.Background(), PipelineConfig{Flags: reg, Root: root, StandaloneTask: &dc.Task{ID: "T-1"}})
	if err == nil {
		pipeline.Close()
		t.Error("the run's store was had")
	}
	standIn.Untouched(t)
}

// A pipeline is not built around lookups its caller gave up on.
func TestNoPipelineForAGivenUpCaller(t *testing.T) {
	root := hp.Repo(t)
	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	pipeline, err := BuildPipeline(gone, PipelineConfig{Flags: reg, Root: root})
	if err == nil {
		pipeline.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// A lookup too slow to answer builds no pipeline, and the next try does.
func TestNoPipelineAroundASlowLookup(t *testing.T) {
	root := hp.Repo(t)
	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := PipelineConfig{Flags: reg, Root: root}
	pipeline, err := BuildPipeline(hostprogram.WithLookupLimit(t.Context(), 0), cfg)
	if err == nil {
		pipeline.Close()
	}
	var slow *hostprogram.SlowLookup
	if !errors.As(err, &slow) || !strings.Contains(err.Error(), "looking for dcstore took too long; try again") {
		t.Errorf("err = %v", err)
	}
	pipeline, err = BuildPipeline(t.Context(), cfg)
	if err != nil {
		t.Fatalf("second try: %v", err)
	}
	pipeline.Close()
}
