package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	maxOllamaPSBytes = 256 * 1024
	shareGPUMaxPeers = 1
)

// RunnerLease matches the lease files written by bench/mh/runtime.py so
// concurrent Python and Go benchmark runners coordinate local GPU residency.
type RunnerLease struct {
	PID     int    `json:"pid"`
	Model   string `json:"model"`
	Runner  string `json:"runner"`
	Started string `json:"started"`
}

// CheckLocalResidency verifies that starting a local model run will not clash
// with another live benchmark runner holding a different local model or exceed
// Ollama's resident model allowance.
func CheckLocalResidency(ctx context.Context, resultsRoot, baseURL, model string, shareGPU bool) error {
	if resultsRoot != "" {
		if err := checkConflictingLeases(resultsRoot, model, os.Getpid()); err != nil {
			return err
		}
	}
	if baseURL == "" {
		return nil
	}
	resident, reachable := queryOllamaResidentModels(ctx, baseURL)
	if !reachable {
		return nil
	}
	var others []string
	for _, m := range resident {
		if m != "" && m != model {
			others = append(others, m)
		}
	}
	limit := 0
	if shareGPU {
		limit = shareGPUMaxPeers
	}
	if len(others) > limit {
		return fmt.Errorf("refusing to start local model %q: another local model is already resident (%s); unload it or pass --share-gpu",
			model, strings.Join(others, ", "))
	}
	return nil
}

// AcquireRunnerLease writes a runner-<pid>.lease.json file under resultsRoot
// and returns a release function.
func AcquireRunnerLease(resultsRoot, model string) (func(), error) {
	if resultsRoot == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(resultsRoot, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(resultsRoot, fmt.Sprintf("runner-%d.lease.json", os.Getpid()))
	lease := RunnerLease{
		PID:     os.Getpid(),
		Model:   model,
		Runner:  "manvibench",
		Started: time.Now().UTC().Format(time.RFC3339),
	}
	if err := WriteJSONAtomic(path, lease); err != nil {
		return nil, err
	}
	return func() {
		_ = os.Remove(path)
	}, nil
}

func checkConflictingLeases(resultsRoot, model string, selfPID int) error {
	entries, err := os.ReadDir(resultsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var conflicts []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "runner-") || !strings.HasSuffix(name, ".lease.json") {
			continue
		}
		p := filepath.Join(resultsRoot, name)
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var lease RunnerLease
		if err := json.Unmarshal(raw, &lease); err != nil {
			continue
		}
		if lease.PID == 0 || lease.PID == selfPID {
			continue
		}
		if !pidAlive(lease.PID) {
			_ = os.Remove(p)
			continue
		}
		if lease.Model != "" && lease.Model != model {
			conflicts = append(conflicts, fmt.Sprintf("%s (pid %d)", lease.Model, lease.PID))
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("refusing to start local model %q: another benchmark runner holds %s",
			model, strings.Join(conflicts, ", "))
	}
	return nil
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

func queryOllamaResidentModels(ctx context.Context, baseURL string) ([]string, bool) {
	u := strings.TrimRight(baseURL, "/")
	u = strings.TrimSuffix(u, "/v1")
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u+"/api/ps", nil)
	if err != nil {
		return nil, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOllamaPSBytes))
	if err != nil {
		return nil, false
	}
	var body struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, false
	}
	var out []string
	for _, m := range body.Models {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = strings.TrimSpace(m.Model)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out, true
}
