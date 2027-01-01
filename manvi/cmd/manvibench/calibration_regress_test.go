package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// outcomeDriver is an agent whose every episode is what run returns.
type outcomeDriver struct {
	run   func(EpisodeRequest) DriverOutcome
	calls int
}

func (d *outcomeDriver) Name() string            { return "aider" }
func (d *outcomeDriver) ManagesOwnSandbox() bool { return true }
func (d *outcomeDriver) Probe(context.Context) DriverProbe {
	return DriverProbe{Available: true, Binary: "/mock/aider"}
}

func (d *outcomeDriver) RunEpisode(_ context.Context, req EpisodeRequest) (DriverOutcome, error) {
	d.calls++
	return d.run(req), nil
}

func outcomeRunConfig(t *testing.T, drv *outcomeDriver, tasks ...string) RunnerConfig {
	t.Helper()
	tmp := t.TempDir()
	return RunnerConfig{
		BenchRoot:        repoBenchRoot(t),
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Tasks:            tasks,
		Harnesses:        []string{"aider"},
		Repeat:           1,
		DriverOverrides:  map[string]HarnessDriver{"aider": drv},
		AllowUncontained: true,
		Out:              io.Discard,
		Notes:            io.Discard,
	}
}

func unsolved(EpisodeRequest) DriverOutcome {
	return DriverOutcome{Finished: true, StopReason: "end_turn", Steps: 1}
}

// A pilot as large as the run, or one whose episodes an earlier run recorded, is
// still checked, and on what those episodes say.
func TestPilotIsCheckedWhenItIsTheWholeRunOrResumed(t *testing.T) {
	drv := &outcomeDriver{run: unsolved}
	cfg := outcomeRunConfig(t, drv, "classfix", "cryptic")
	cfg.Tag = "pilot"
	cfg.PilotTasks, cfg.PilotMinPassRate, cfg.PilotMaxCapShare, cfg.PilotAbort = 2, 0.5, 0.25, true
	for _, when := range []string{"first run", "resumed run"} {
		if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "pilot calibration") {
			t.Fatalf("%s: err = %v, want a failed pilot", when, err)
		}
	}
	if drv.calls != 2 {
		t.Errorf("agent ran %d episodes, want the 2 recorded ones kept", drv.calls)
	}

	var notes bytes.Buffer
	cfg.PilotAbort, cfg.Notes = false, &notes
	if _, err := Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(notes.String(), "WARNING: pilot calibration failed") {
		t.Errorf("notes = %q, want the failed pilot reported", notes.String())
	}
}

func TestTierWithoutATieredManifestIsRefused(t *testing.T) {
	drv := &outcomeDriver{run: unsolved}
	cfg := outcomeRunConfig(t, drv, "binsearch")
	cfg.Tier = "local-calibration"
	if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "--manifest") {
		t.Errorf("Run() err = %v, want --tier refused", err)
	}
	cfg.ManifestPath = filepath.Join(repoBenchRoot(t), "manifests", "local-calibration-v1.json")
	cfg.Tasks, cfg.Tier = nil, "no-such-tier"
	if _, err := Run(t.Context(), cfg); err == nil || drv.calls != 0 {
		t.Errorf("Run() err = %v after %d episodes, want an unknown tier refused", err, drv.calls)
	}
}

func TestManifestTaskMustLoadTheTaskItNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "t"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "t"), os.DirFS(filepath.Join(repoBenchRoot(t), "tasks", "binsearch"))); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "m.json")
	if err := os.WriteFile(manifest, []byte(`{"tasks":[{"name":"classfix","setup_dir":"t"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if tasks, _, err := LoadManifestTier(manifest, nil, ""); err == nil {
		t.Errorf("loaded %+v for a manifest entry named classfix", tasks)
	}
}

// A request the agent's exit abandoned counts as cut off even when the proxy
// has already dropped it; one the agent gave up on earlier, or one whose answer
// it has in full, does not.
func TestCutOffRequestsCountsWhatTheExitAbandoned(t *testing.T) {
	waiting := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<10))
		if strings.Contains(string(body), "wait") {
			waiting <- struct{}{}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name        string
		body        string
		exitedFirst bool
		want        int
	}{
		{"answered", `{}`, true, 0},
		{"abandoned by the exit", `{"model":"wait"}`, true, 1},
		{"given up while still running", `{"model":"wait"}`, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := startAccountingProxy(t.Context(), accountingProxyConfig{UpstreamBaseURL: srv.URL + "/v1"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, p.URL()+"/chat/completions", strings.NewReader(tc.body))
				if reqErr != nil {
					return
				}
				if resp, doErr := http.DefaultClient.Do(req); doErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			if strings.Contains(tc.body, "wait") {
				<-waiting
			} else {
				<-done
			}
			exited := time.Now()
			cancel()
			<-done
			for limit := time.Now().Add(5 * time.Second); p.InFlight() > 0 && time.Now().Before(limit); {
				time.Sleep(time.Millisecond)
			}
			if !tc.exitedFirst {
				// Later by the clock too, which can stand still for a while.
				for given := time.Now(); !exited.After(given); {
					exited = time.Now()
				}
			}
			if got := p.CutOffRequests(exited); got != tc.want {
				t.Errorf("CutOffRequests() = %d, want %d", got, tc.want)
			}
		})
	}
}

// A trial that an error ended is counted apart, so the parity gate can refuse it.
func TestReliabilityProbeCountsTrialsAnErrorEnded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer srv.Close()
	for stop, want := range map[string]bool{"exit_error": true, "canceled": true, "timeout": false, "end_turn": false} {
		drv := &outcomeDriver{run: func(EpisodeRequest) DriverOutcome { return DriverOutcome{StopReason: stop} }}
		got, err := runToolCallReliabilityProbes(t.Context(),
			RunnerConfig{WorkDir: t.TempDir(), Model: "m", Repeat: 1, Timeout: 15 * time.Second}, nil,
			[]resolvedDriver{{name: "aider", driver: drv, probe: drv.Probe(t.Context())}},
			"local", resolvedLocalEndpoint{BaseURL: srv.URL + "/v1", Named: true}, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if n := got["aider"].ErrorStoppedTrials; (n != nil) != want {
			t.Errorf("%s: ErrorStoppedTrials = %v, want counted %v", stop, n, want)
		}
	}
}
