package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/proctree"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const (
	reliabilityProbeCorpusName = "tool-call-reliability-probe-v1"
	reliabilityProbeToken      = "ALPHA-42"
	reliabilityProbePrompt     = "Read notes.txt and calc.py, fix double(x) in calc.py so it returns x * 2, write the token value from notes.txt to result.txt, and run python3 test_calc.py to verify."

	reliabilityProbeTestName = "test_calc.py"
	reliabilityProbeTest     = "from calc import double\n\nassert double(3) == 6\nassert double(0) == 0\nassert double(-4) == -8\n"
	// reliabilityProbeCheckTimeout bounds the run of the model's calc.py.
	reliabilityProbeCheckTimeout = 15 * time.Second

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
	if err := write(reliabilityProbeTestName, reliabilityProbeTest); err != nil {
		return err
	}
	return initSandboxGitRepo(ctx, dir)
}

// verifyReliabilityProbeRepo checks deterministically that calc.py passes the
// probe's own test and result.txt contains the token from notes.txt. calc.py is
// code the model under test wrote, so it runs as hidden tests do: inside OS
// containment unless the operator allowed otherwise, with provider credentials
// withheld and a deadline. An error means the check could not run, which says
// nothing about the harness.
func verifyReliabilityProbeRepo(ctx context.Context, benchRoot, dir, privateTmpDir string, allowUncontained bool) (bool, error) {
	if !reliabilityResultHoldsToken(filepath.Join(dir, "result.txt")) {
		return false, nil
	}
	// The agent could have changed the test: put the probe's own back.
	testPath := filepath.Join(dir, reliabilityProbeTestName)
	if err := os.RemoveAll(testPath); err != nil {
		return false, fmt.Errorf("replace probe test: %w", err)
	}
	if err := os.WriteFile(testPath, []byte(reliabilityProbeTest), 0o600); err != nil {
		return false, fmt.Errorf("replace probe test: %w", err)
	}

	python := strings.TrimSpace(os.Getenv("MANVIBENCH_PYTHON"))
	if python == "" {
		python = "python3"
	}
	runCtx, cancel := context.WithTimeout(ctx, reliabilityProbeCheckTimeout)
	defer cancel()

	argv := []string{python, reliabilityProbeTestName}
	var extraFiles []*os.File
	if !allowUncontained {
		wrapped, err := sandbox.WrapExecCommand(runCtx, BuildContainmentSpec(benchRoot, "", dir, privateTmpDir), argv)
		if err != nil {
			return false, fmt.Errorf("contain probe check: %w", err)
		}
		if wrapped == nil {
			return false, errors.New("contain probe check: the sandbox returned no command")
		}
		defer func() { _ = wrapped.Close() }()
		argv, extraFiles = wrapped.Argv, wrapped.ExtraFiles
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...) //nolint:gosec // the configured python on a fixed script, or its containment wrapper
	cmd.Dir = dir
	cmd.Env = setEnvVar(childenv.Inherit(), "PYTHONDONTWRITEBYTECODE", "1")
	cmd.ExtraFiles = extraFiles
	cmd.WaitDelay = driverWaitDelay
	proc.ConfigureGroup(cmd)
	tree, err := proctree.Start(cmd)
	if err != nil {
		return false, fmt.Errorf("start probe check: %w", err)
	}
	defer tree.Close()
	waitErr := cmd.Wait()
	tree.Kill()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return waitErr == nil, nil
}

// reliabilityResultHoldsToken reads result.txt without following a link or
// opening anything but a regular file, and no more of it than a token needs.
func reliabilityResultHoldsToken(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path) //nolint:gosec // G304: a regular file in the sandbox manvibench made
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	return err == nil && strings.Contains(string(raw), reliabilityProbeToken)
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
		errorStoppedTrials := 0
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
			if runErr != nil {
				_ = os.RemoveAll(epRoot)
				return nil, fmt.Errorf("tool_call_reliability probe (%s): %w", rd.name, runErr)
			}
			passed, checkErr := verifyReliabilityProbeRepo(ctx, cfg.BenchRoot, sandboxDir, privateTmpDir, allowUncontained)
			_ = os.RemoveAll(epRoot)
			if checkErr != nil {
				return nil, fmt.Errorf("tool_call_reliability probe (%s): %w", rd.name, checkErr)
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
			if !timedOut && (strings.HasSuffix(out.StopReason, "_error") || out.StopReason == "canceled") {
				// It did not finish its work, so its counts are of a broken run.
				errorStoppedTrials++
			}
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
		if errorStoppedTrials > 0 {
			summary.ErrorStoppedTrials = &errorStoppedTrials
		}
		results[rd.name] = summary
	}
	return results, nil
}
