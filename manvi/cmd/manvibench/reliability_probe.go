package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

const (
	reliabilityProbeCorpusName = "tool-call-reliability-probe-v1"
	reliabilityProbeToken      = "ALPHA-42"
	reliabilityProbePrompt     = "Read notes.txt and calc.py, fix double(x) in calc.py so it returns x * 2, write the token value from notes.txt to result.txt, and run python3 test_calc.py to verify."

	toolProtocolStructured     = "structured_tool_calls"
	toolProtocolNonToolCalling = "non_tool_calling"
)

// writeReliabilityProbeRepo creates a small deterministic multi-tool git
// repository (read notes.txt and calc.py, edit calc.py, write result.txt, run
// test_calc.py) so tool-call validity does not depend on full coding-suite
// pass rates.
func writeReliabilityProbeRepo(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	write := func(name, content string) error {
		return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	}
	if err := write("notes.txt", "token="+reliabilityProbeToken+"\n"); err != nil {
		return err
	}
	if err := write("calc.py", "def double(x: int) -> int:\n    return x + 1\n"); err != nil {
		return err
	}
	if err := write("test_calc.py", "from calc import double\n\nassert double(3) == 6\nassert double(0) == 0\nassert double(-4) == -8\n"); err != nil {
		return err
	}
	return initSandboxGitRepo(ctx, dir)
}

// verifyReliabilityProbeRepo checks deterministically that calc.py passes
// test_calc.py and result.txt contains the token from notes.txt.
func verifyReliabilityProbeRepo(ctx context.Context, dir string) bool {
	rawResult, err := os.ReadFile(filepath.Join(dir, "result.txt")) //nolint:gosec // G304: sandbox directory created by manvibench
	if err != nil || !strings.Contains(string(rawResult), reliabilityProbeToken) {
		return false
	}
	if py, err := exec.LookPath("python3"); err == nil {
		cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cmdCtx, py, "test_calc.py") //nolint:gosec // G204: fixed probe script in sandbox
		cmd.Dir = dir
		return cmd.Run() == nil
	}
	// Fallback if python3 is unavailable in the environment.
	rawCalc, err := os.ReadFile(filepath.Join(dir, "calc.py")) //nolint:gosec // G304: sandbox directory created by manvibench
	if err != nil {
		return false
	}
	src := string(rawCalc)
	return strings.Contains(src, "x * 2") || strings.Contains(src, "2 * x") || strings.Contains(src, "x*2") || strings.Contains(src, "2*x")
}

// runToolCallReliabilityProbes executes a dedicated wire-level reliability
// probe against every active harness and records uniform wire tool_calls,
// tool_errors, and tool_protocol counts directly from the loopback accounting
// proxy (never trusting peer-reported tool-error totals).
func runToolCallReliabilityProbes(
	ctx context.Context,
	cfg RunnerConfig,
	reg *flags.Registry,
	active []resolvedDriver,
	providerName string,
	resolvedLocal resolvedLocalEndpoint,
	allowUncontained bool,
	strictToolDecoding bool,
) (map[string]ParityProbeSummary, error) {
	upstream := strings.TrimSpace(resolvedLocal.BaseURL)
	if upstream == "" {
		upstream = strings.TrimSpace(cfg.BaseURL)
	}
	if upstream == "" {
		return nil, nil
	}

	results := make(map[string]ParityProbeSummary, len(active))
	for _, rd := range active {
		var walls []float64
		passedCount := 0
		validTrials := 0
		totalProxyRequests := 0
		timedOutTrials := 0
		totalToolCalls := 0
		totalToolErrors := 0
		sawToolDefs := false
		trials := max(1, cfg.Repeat)

		for trial := range trials {
			epRoot, err := os.MkdirTemp(cfg.WorkDir, fmt.Sprintf("reliability-probe-%s-%d-*", Slugify(rd.name), trial))
			if err != nil {
				return nil, err
			}
			sandboxDir := filepath.Join(epRoot, "sandbox")
			privateTmpDir := filepath.Join(epRoot, "tmp")
			if err := os.MkdirAll(privateTmpDir, 0o700); err != nil {
				_ = os.RemoveAll(epRoot)
				return nil, err
			}
			if err := writeReliabilityProbeRepo(ctx, sandboxDir); err != nil {
				_ = os.RemoveAll(epRoot)
				return nil, err
			}

			trialSeed := cfg.Seed
			if cfg.Seed != nil {
				seed := *cfg.Seed + trial
				trialSeed = &seed
			}
			proxy, err := startAccountingProxy(ctx, accountingProxyConfig{
				UpstreamBaseURL: upstream,
				MaxSteps:        8,
				Temperature:     cfg.Temperature,
				TopP:            cfg.TopP,
				Seed:            trialSeed,
			})
			if err != nil {
				_ = os.RemoveAll(epRoot)
				return nil, err
			}

			probeLocal := resolvedLocal
			probeLocal.BaseURL = proxy.URL()
			probeLocal.Named = true
			probeTask := Task{
				Meta: TaskMeta{
					Name:    reliabilityProbeCorpusName,
					Timeout: 120,
				},
				Instruction: reliabilityProbePrompt,
			}

			timeout := effectiveEpisodeTimeout(cfg, rd.name)
			if timeout <= 0 {
				timeout = 2 * time.Minute
			}
			out, runErr := rd.driver.RunEpisode(ctx, EpisodeRequest{
				Task:                       probeTask,
				Rep:                        trial,
				SandboxDir:                 sandboxDir,
				PrivateTmpDir:              privateTmpDir,
				BenchRoot:                  cfg.BenchRoot,
				Provider:                   providerName,
				Model:                      cfg.Model,
				MaxSteps:                   8,
				Timeout:                    timeout,
				AllowUncontained:           allowUncontained,
				StrictToolDecoding:         strictToolDecoding,
				ForwardProviderCredentials: cfg.ForwardProviderCredentials,
				Seed:                       trialSeed,
				Temperature:                cfg.Temperature,
				TopP:                       cfg.TopP,
				NumCtx:                     cfg.NumCtx,
				NumPredict:                 cfg.NumPredict,
				Think:                      cfg.Think,
				BaseURL:                    proxy.URL(),
				CoreToolsOnly:              cfg.CoreToolsOnly,
				Notes:                      cfg.Notes,
				Flags:                      reg,
				ResolvedLocal:              probeLocal,
			})
			killStragglers(epRoot)
			snap := proxy.Snapshot()
			_ = proxy.Close()
			passed := verifyReliabilityProbeRepo(ctx, sandboxDir)
			_ = os.RemoveAll(epRoot)

			if runErr != nil {
				return nil, fmt.Errorf("tool_call_reliability probe (%s): %w", rd.name, runErr)
			}
			if providerName == "local" {
				if err := modelServerAnswers(ctx, upstream); err != nil {
					return nil, fmt.Errorf("tool_call_reliability probe (%s): %w", rd.name, err)
				}
			}

			wall := out.WallS
			if wall < 0 {
				wall = 0
			}
			walls = append(walls, wall)
			totalProxyRequests += snap.Steps
			totalToolCalls += snap.ToolCalls
			totalToolErrors += snap.ToolErrors
			if snap.SawToolDefinitions || snap.ToolCalls > 0 {
				sawToolDefs = true
			}
			timedOut := out.StopReason == "timeout" || out.ExitCode == 124
			if timedOut {
				timedOutTrials++
			} else if snap.Steps > 0 {
				validTrials++
				if passed {
					passedCount++
				}
			}
		}

		passedVal := passedCount
		validVal := validTrials
		proxyReqVal := totalProxyRequests
		toolCallsVal := totalToolCalls
		toolErrorsVal := totalToolErrors
		toolProtocol := ""
		if sawToolDefs {
			toolProtocol = toolProtocolStructured
		} else if validTrials > 0 || totalProxyRequests > 0 {
			toolProtocol = toolProtocolNonToolCalling
		}

		summary := ParityProbeSummary{
			Corpus:             reliabilityProbeCorpusName,
			Total:              trials,
			Passed:             &passedVal,
			ValidTrials:        &validVal,
			TotalProxyRequests: &proxyReqVal,
			ToolCalls:          &toolCallsVal,
			ToolErrors:         &toolErrorsVal,
			ToolProtocol:       toolProtocol,
			WallSpread:         ComputeWallSpread(walls),
		}
		if timedOutTrials > 0 {
			timedOutVal := timedOutTrials
			summary.TimedOutTrials = &timedOutVal
		}
		results[rd.name] = summary
	}
	return results, nil
}
