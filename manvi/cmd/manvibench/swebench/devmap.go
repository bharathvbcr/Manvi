package swebench

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// DevMapReport records the outcome of running `devmap build` inside an
// instance workspace before the agent turn loop starts.
type DevMapReport struct {
	Enabled      bool   `json:"enabled"`
	Built        bool   `json:"built"`
	Binary       string `json:"binary,omitempty"`
	GenerationID int    `json:"generation_id,omitempty"`
	NodeCount    int    `json:"node_count,omitempty"`
	EdgeCount    int    `json:"edge_count,omitempty"`
	DurationMs   int64  `json:"duration_ms,omitempty"`
	Error        string `json:"error,omitempty"`
}

// ResolveDevMapBinary finds the devmap executable from explicit flag,
// MANVI_MAP_BINARY, or PATH.
func ResolveDevMapBinary(explicit string) (string, error) {
	cand := strings.TrimSpace(explicit)
	if cand == "" {
		cand = strings.TrimSpace(os.Getenv("MANVI_MAP_BINARY"))
	}
	if cand == "" {
		cand = "devmap"
	}
	resolved, err := exec.LookPath(cand)
	if err != nil {
		return "", fmt.Errorf("devmap binary %q not found: %w", cand, err)
	}
	return resolved, nil
}

// PrepareDevMap builds the DevMap index inside workspaceDir and returns a
// ready *devmap.Client to attach to devcouncil.Deps.Map (enabling devcouncil_code).
func PrepareDevMap(ctx context.Context, workspaceDir, explicitBin string, timeout time.Duration) (*devmap.Client, DevMapReport, error) {
	rep := DevMapReport{Enabled: true}
	bin, err := ResolveDevMapBinary(explicitBin)
	if err != nil {
		rep.Error = err.Error()
		return nil, rep, err
	}
	rep.Binary = bin
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}

	client := devmap.New(bin, workspaceDir)
	started := time.Now()
	buildRep, err := client.Build(ctx, timeout)
	rep.DurationMs = time.Since(started).Milliseconds()
	if err != nil {
		rep.Error = err.Error()
		return nil, rep, fmt.Errorf("devmap build in %s: %w", workspaceDir, err)
	}
	rep.Built = true
	if buildRep != nil {
		if g, ok := buildRep.Stat("generation"); ok {
			rep.GenerationID = g
		}
		if n, ok := buildRep.Stat("symbols"); ok {
			rep.NodeCount = n
		}
		if e, ok := buildRep.Stat("edges"); ok {
			rep.EdgeCount = e
		}
	}
	if status, sErr := client.Status(ctx); sErr == nil && status != nil {
		if status.GenerationID > 0 {
			rep.GenerationID = status.GenerationID
		}
		if status.NodeCount > 0 {
			rep.NodeCount = status.NodeCount
		}
		if status.EdgeCount > 0 {
			rep.EdgeCount = status.EdgeCount
		}
	}
	return client, rep, nil
}
