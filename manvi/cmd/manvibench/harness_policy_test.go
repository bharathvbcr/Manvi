package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

// uncontainedMockDriver is an available harness that, like aider and pi,
// applies no OS containment of its own.
type uncontainedMockDriver struct {
	recordingMockDriver
}

func (m *uncontainedMockDriver) ManagesOwnSandbox() bool { return false }

func TestRunRefusesUncontainedHarnessWithoutOptOut(t *testing.T) {
	t.Setenv(uncontainedEnvKey, "")
	var ran []string
	drv := &uncontainedMockDriver{recordingMockDriver{name: "aider", available: true, mu: &sync.Mutex{}, log: &ran}}
	tmp := t.TempDir()
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:       repoBenchRoot(t),
		ResultsDir:      filepath.Join(tmp, "results"),
		WorkDir:         filepath.Join(tmp, "work"),
		Harnesses:       []string{"aider"},
		DriverOverrides: map[string]HarnessDriver{"aider": drv},
		Repeat:          1,
		Out:             &bytes.Buffer{},
		Notes:           &bytes.Buffer{},
	})
	if !errors.Is(err, errUncontainedHarnessRefused) {
		t.Fatalf("Run error = %v, want errUncontainedHarnessRefused", err)
	}
	if len(ran) != 0 {
		t.Fatalf("refused harness still ran episodes: %v", ran)
	}
}

func TestRefuseUncontainedHarnesses(t *testing.T) {
	generic := resolvedDriver{name: "pi", driver: &GenericCLIDriver{DriverName: "pi"}}
	inProcess := resolvedDriver{name: "manvi", driver: &ManviInProcessDriver{}}
	ownSandbox := resolvedDriver{name: "codex", driver: &CodexDriver{}}

	if err := refuseUncontainedHarnesses([]resolvedDriver{inProcess, ownSandbox, generic}, false); !errors.Is(err, errUncontainedHarnessRefused) {
		t.Fatalf("generic CLI without opt-out: err = %v, want errUncontainedHarnessRefused", err)
	}
	if err := refuseUncontainedHarnesses([]resolvedDriver{generic}, true); err != nil {
		t.Fatalf("generic CLI with --allow-uncontained: %v", err)
	}
	if err := refuseUncontainedHarnesses([]resolvedDriver{inProcess, ownSandbox}, false); err != nil {
		t.Fatalf("contained harnesses refused: %v", err)
	}
}

// containmentMockDriver records whether its episode was told to run uncontained.
type containmentMockDriver struct {
	recordingMockDriver
	optedOut *[]bool
}

func (m *containmentMockDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	*m.optedOut = append(*m.optedOut, req.AllowUncontained)
	return m.recordingMockDriver.RunEpisode(ctx, req)
}

// Admitting a peer that has no sandbox must not take Manvi's away.
func TestAllowUncontainedPeersKeepsManviContained(t *testing.T) {
	t.Setenv(uncontainedEnvKey, "")
	if !hasLiveOSBackend() {
		t.Skip("no OS containment backend on this host")
	}
	var ran []string
	var optedOut []bool
	mu := &sync.Mutex{}
	tmp := t.TempDir()
	notes := &bytes.Buffer{}
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:  repoBenchRoot(t),
		ResultsDir: filepath.Join(tmp, "results"),
		WorkDir:    filepath.Join(tmp, "work"),
		Tasks:      []string{"classfix"},
		Harnesses:  []string{"manvi", "aider"},
		DriverOverrides: map[string]HarnessDriver{
			"manvi": &containmentMockDriver{recordingMockDriver{name: "manvi", available: true, mu: mu, log: &ran}, &optedOut},
			"aider": &uncontainedMockDriver{recordingMockDriver{name: "aider", available: true, mu: mu, log: &ran}},
		},
		AllowUncontainedPeers: true,
		Repeat:                1,
		Out:                   &bytes.Buffer{},
		Notes:                 notes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ran, func(s string) bool { return strings.HasPrefix(s, "aider") }) {
		t.Fatalf("the admitted peer never ran: %v", ran)
	}
	if len(optedOut) == 0 || slices.Contains(optedOut, true) {
		t.Fatalf("manvi episodes ran with AllowUncontained = %v, want only false", optedOut)
	}
	if !strings.Contains(notes.String(), "containment self-probe ok") {
		t.Fatalf("the containment self-probe was skipped: %s", notes)
	}
}

func TestOpencodeFailsClosedWhenBinaryLacksVersionOrFlags(t *testing.T) {
	drv, err := ResolveDriver("opencode", DriverFactoryConfig{Binaries: map[string]string{"opencode": "/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	probe := drv.Probe(context.Background())
	if probe.Available {
		t.Fatalf("opencode probe = %+v, want unavailable", probe)
	}
	if strings.TrimSpace(probe.Reason) == "" {
		t.Fatalf("opencode reason is empty, want a diagnostic probe failure reason")
	}
	if _, err := drv.RunEpisode(context.Background(), EpisodeRequest{}); err == nil {
		t.Fatal("opencode RunEpisode ran despite failing capability probe")
	}
}

func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := execfiletest.WriteFile(p, []byte("#!/bin/sh\n"+body)); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbeRecordsVersionAndFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}
	ok := writeScript(t, "aider", "[ \"$1\" = --version ] && { echo 'aider 0.86.1'; exit 0; }\nexit 2\n")
	probe := probeBinary(context.Background(), ok, "aider")
	if !probe.Available || probe.Version != "aider 0.86.1" || !filepath.IsAbs(probe.Binary) {
		t.Fatalf("probe = %+v, want available with version and absolute binary", probe)
	}

	failing := writeScript(t, "aider", "exit 3\n")
	if probe := probeBinary(context.Background(), failing, "aider"); probe.Available {
		t.Fatalf("probe of a binary whose --version fails = %+v, want unavailable", probe)
	}
	silent := writeScript(t, "aider", "exit 0\n")
	if probe := probeBinary(context.Background(), silent, "aider"); probe.Available {
		t.Fatalf("probe of a binary that prints no version = %+v, want unavailable", probe)
	}
	if probe := probeBinary(context.Background(), filepath.Join(t.TempDir(), "missing"), "aider"); probe.Available {
		t.Fatalf("probe of a missing binary = %+v, want unavailable", probe)
	}
}

func TestStampHarnessVersion(t *testing.T) {
	base := map[string]any{"max_steps": 10}
	got := stampHarnessVersion(base, resolvedDriver{name: "pi", probe: DriverProbe{Version: "pi 1.2.3"}})
	if got["harness"] != "pi" || got["harness_version"] != "pi 1.2.3" {
		t.Fatalf("stamped protocol = %v", got)
	}
	if _, leaked := base["harness_version"]; leaked {
		t.Fatal("stampHarnessVersion mutated the shared protocol block")
	}
	if same := stampHarnessVersion(base, resolvedDriver{name: "manvi"}); len(same) != 1 {
		t.Fatalf("in-process protocol changed: %v", same)
	}
}

// TestStampHarnessVersionStrictOnlyOnInProcessManvi: a --strict-tool-decoding
// head-to-head constrains the in-process manvi arm only; every external
// harness runs unconstrained and must be stamped so, or compare.py would
// refuse to pool it with the unconstrained cell it really is.
func TestStampHarnessVersionStrictOnlyOnInProcessManvi(t *testing.T) {
	base := map[string]any{"max_steps": 10, "strict_tool_decoding": true}
	if got := stampHarnessVersion(base, resolvedDriver{name: "manvi"}); got["strict_tool_decoding"] != true {
		t.Fatalf("in-process manvi arm strict_tool_decoding = %v, want true", got["strict_tool_decoding"])
	}
	for _, rd := range []resolvedDriver{
		{name: "manvi-cli"},
		{name: "pi", probe: DriverProbe{Version: "pi 1.2.3"}},
		{name: "claude"},
	} {
		got := stampHarnessVersion(base, rd)
		if got["strict_tool_decoding"] != false {
			t.Errorf("%s arm strict_tool_decoding = %v, want false", rd.name, got["strict_tool_decoding"])
		}
	}
	if base["strict_tool_decoding"] != true {
		t.Fatal("stampHarnessVersion mutated the shared protocol block")
	}
}

func TestOnlyNamedHarnessesRun(t *testing.T) {
	if runtime.GOOS != "windows" {
		// A competitor CLI on PATH must not be pulled into the run.
		bin := t.TempDir()
		for _, name := range []string{"aider", "pi", "claude", "codex"} {
			if err := execfiletest.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho 1.0\n")); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if got := normalizeRequestedHarnesses(nil, false); !slices.Equal(got, []string{"manvi"}) {
		t.Fatalf("no --harnesses = %v, want [manvi]", got)
	}
	if got := normalizeRequestedHarnesses([]string{" Pi ", "pi"}, false); !slices.Equal(got, []string{"pi"}) {
		t.Fatalf("--harnesses pi = %v, want [pi]", got)
	}
	if got := normalizeRequestedHarnesses([]string{"manvi"}, true); !slices.Equal(got, []string{"manvi", "manvi-cli"}) {
		t.Fatalf("--harnesses manvi --manvi-cli = %v, want [manvi manvi-cli]", got)
	}
}

func writeRepoManifest(t *testing.T, repoDir, commit string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "manifest.json")
	raw, err := json.Marshal(TaskManifest{Tasks: []TaskMeta{{
		Name:          "pinned-calc",
		Timeout:       30,
		Prompt:        "Fix calc.py",
		Repo:          &RepoSpec{URL: repoDir, Commit: commit},
		VerifyCommand: []string{"python3", "test_calc.py"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRepoTasksNeedNetworkCloneAndUncontainedGrading(t *testing.T) {
	t.Setenv(uncontainedEnvKey, "")
	repoDir, commit1, _ := createTestGitRepo(t)
	manifest := writeRepoManifest(t, repoDir, commit1)

	run := func(allowClone, allowUncontained bool) ([]string, error) {
		var ran []string
		tmp := t.TempDir()
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:         repoBenchRoot(t),
			ManifestPath:      manifest,
			ResultsDir:        filepath.Join(tmp, "results"),
			WorkDir:           filepath.Join(tmp, "work"),
			Harnesses:         []string{"codex"},
			DriverOverrides:   map[string]HarnessDriver{"codex": &recordingMockDriver{name: "codex", available: true, mu: &sync.Mutex{}, log: &ran}},
			Repeat:            1,
			AllowNetworkClone: allowClone,
			AllowUncontained:  allowUncontained,
			Out:               &bytes.Buffer{},
			Notes:             &bytes.Buffer{},
		})
		return ran, err
	}

	if ran, err := run(false, true); !errors.Is(err, errNetworkCloneRefused) || len(ran) != 0 {
		t.Fatalf("no --allow-network-clone: err = %v ran = %v, want errNetworkCloneRefused before any episode", err, ran)
	}
	if ran, err := run(true, false); !errors.Is(err, errUncontainedHarnessRefused) || len(ran) != 0 {
		t.Fatalf("verify_command without --allow-uncontained: err = %v ran = %v, want refusal before any episode", err, ran)
	}
}

func TestTasksDirRefusesRepoTasks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "remote-task")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	meta := `{"name":"remote-task","prompt":"x","repo":{"url":"https://example.invalid/r.git","commit":"0123456789abcdef0123456789abcdef01234567"}}`
	if err := os.WriteFile(filepath.Join(dir, "task.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOneTask(dir); err == nil || !strings.Contains(err.Error(), "--manifest") {
		t.Fatalf("loadOneTask with a repo = %v, want a refusal naming --manifest", err)
	}
}

func TestRepoCommitMustBeAFullSHA(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	if err := validateRepoSpec("t", &RepoSpec{URL: "https://example.invalid/r.git", Commit: full}); err != nil {
		t.Fatalf("full SHA-1 refused: %v", err)
	}
	if err := validateRepoSpec("t", &RepoSpec{URL: "https://example.invalid/r.git", Commit: full + strings.Repeat("a", 24)}); err != nil {
		t.Fatalf("full SHA-256 refused: %v", err)
	}
	for _, short := range []string{full[:7], full[:12], full[:39]} {
		if err := validateRepoSpec("t", &RepoSpec{URL: "https://example.invalid/r.git", Commit: short}); err == nil {
			t.Errorf("abbreviated commit %q accepted", short)
		}
	}
}

func TestDevMapOnRunsOnlyTheInProcessHarness(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake devmap binary is a POSIX shell script")
	}
	bin, sha := writeFakeDevMapBin(t, t.TempDir())
	var ran []string
	tmp := t.TempDir()
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        repoBenchRoot(t),
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Harnesses:        []string{"codex"},
		DriverOverrides:  map[string]HarnessDriver{"codex": &recordingMockDriver{name: "codex", available: true, mu: &sync.Mutex{}, log: &ran}},
		DevMapMode:       DevMapModeOn,
		DevMapBin:        bin,
		DevMapSHA256:     sha,
		AllowUncontained: true,
		Repeat:           1,
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "only the in-process manvi harness") {
		t.Fatalf("Run with --devmap-mode=on and codex = %v, want a refusal", err)
	}
	if len(ran) != 0 {
		t.Fatalf("codex ran under --devmap-mode=on: %v", ran)
	}
}

// TestEndOfTurnGateRunsOnlyTheInProcessHarness pins the refusal: the sensor is
// attached inside ManviInProcessDriver, so an external harness under
// --end-of-turn-check would publish rows labelled gated that no gate examined.
func TestEndOfTurnGateRunsOnlyTheInProcessHarness(t *testing.T) {
	var ran []string
	tmp := t.TempDir()
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        repoBenchRoot(t),
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Harnesses:        []string{"codex"},
		DriverOverrides:  map[string]HarnessDriver{"codex": &recordingMockDriver{name: "codex", available: true, mu: &sync.Mutex{}, log: &ran}},
		EndOfTurnCheck:   true,
		AllowUncontained: true,
		Repeat:           1,
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "arm only the in-process manvi harness") {
		t.Fatalf("Run with --end-of-turn-check and codex = %v, want a refusal", err)
	}
	if len(ran) != 0 {
		t.Fatalf("codex ran under --end-of-turn-check: %v", ran)
	}
}

// TestStampCredentialForwardingOnlyOnManviCLI: the stamp names whether
// forwarding was on and which variable names were forwarded, on the manvi-cli
// arm only; other arms, and every arm with the flag off, keep the defaults.
func TestStampCredentialForwardingOnlyOnManviCLI(t *testing.T) {
	base := map[string]any{"provider_credentials_forwarded": false, "forwarded_env_names": nil}
	names := []string{"ANTHROPIC_API_KEY", "MANVI_MODEL"}
	got := stampCredentialForwarding(base, resolvedDriver{name: "manvi-cli"}, true, names)
	if got["provider_credentials_forwarded"] != true || !slices.Equal(got["forwarded_env_names"].([]string), names) {
		t.Fatalf("manvi-cli stamp = %v", got)
	}
	if base["provider_credentials_forwarded"] != false || base["forwarded_env_names"] != nil {
		t.Fatal("stampCredentialForwarding mutated the shared protocol block")
	}
	for _, rd := range []resolvedDriver{{name: "manvi"}, {name: "aider"}, {name: "pi"}} {
		if got := stampCredentialForwarding(base, rd, true, names); got["provider_credentials_forwarded"] != false || got["forwarded_env_names"] != nil {
			t.Errorf("%s arm stamped forwarding: %v", rd.name, got)
		}
	}
	if got := stampCredentialForwarding(base, resolvedDriver{name: "manvi-cli"}, false, nil); got["provider_credentials_forwarded"] != false {
		t.Fatalf("flag off stamped forwarding: %v", got)
	}
}

// TestForwardProviderCredentialsRefusedWithoutManviCLI: the flag widens what
// one child receives, so a run with no manvi-cli arm refuses it rather than
// recording a setting nothing applied.
func TestForwardProviderCredentialsRefusedWithoutManviCLI(t *testing.T) {
	tmp := t.TempDir()
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:                  repoBenchRoot(t),
		ResultsDir:                 filepath.Join(tmp, "results"),
		WorkDir:                    filepath.Join(tmp, "work"),
		Provider:                   "replay",
		ReplayDir:                  filepath.Join(repoBenchRoot(t), "ci", "replay"),
		Model:                      "replay-ci-model",
		ConfigName:                 "manvi",
		Tasks:                      []string{"binsearch"},
		Repeat:                     1,
		MaxSteps:                   10,
		Timeout:                    time.Minute,
		AllowUncontained:           !hasLiveOSBackend(),
		ForwardProviderCredentials: true,
		Out:                        &bytes.Buffer{},
		Notes:                      &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "--forward-provider-credentials") {
		t.Fatalf("Run err = %v, want a --forward-provider-credentials refusal", err)
	}
}
