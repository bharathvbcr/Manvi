//go:build gatereplay

// The Go half of bench/affected_tests_gate: it hands one committed change to
// Manvi's own gate functions and prints the verdicts. Built only with the
// gatereplay tag, never by the ordinary suite.
package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// Without bubblewrap the sandbox re-executes this binary as its helper.
func init() {
	if len(os.Args) > 1 && os.Args[1] == sandbox.InternalSandboxExecSubcommand {
		fmt.Fprintln(os.Stderr, sandbox.RunLandlockExec(os.Args[2:]))
		os.Exit(126)
	}
}

type replayResult struct {
	Exit     int   `json:"exit"`
	TimedOut bool  `json:"timed_out"`
	MS       int64 `json:"ms"`
}

type replayJob struct {
	Dir      string                  `json:"dir"`      // the changed checkout
	FixDir   string                  `json:"fix_dir"`  // where the auto-fix is verified; Dir when empty
	BaseDir  string                  `json:"base_dir"` // the pinned checkout devmap previews against
	Clean    bool                    `json:"clean"`    // nothing is changed: skip the diff check, which refuses an empty diff
	Changed  []string                `json:"changed"`
	Blast    json.RawMessage         `json:"blast"`
	Mode     string                  `json:"mode"` // plan | open | sandboxed
	Results  map[string]replayResult `json:"results"`
	Verifier string                  `json:"verifier"`
	Devmap   string                  `json:"devmap"`
}

type replayCommand struct {
	Dir       string   `json:"dir"`
	Argv      []string `json:"argv"`
	TimeoutMS int64    `json:"timeout_ms"`
	Exit      int      `json:"exit"`
	MS        int64    `json:"ms"`
	Output    string   `json:"output,omitempty"`
}

type replayAnswer struct {
	Backend     string                `json:"backend,omitempty"`
	Paths       []string              `json:"paths"`
	Complete    bool                  `json:"blast_complete"`
	Commands    []replayCommand       `json:"commands"`
	TestsAsked  []replayCommand       `json:"tests_commands"` // what each arm asked for
	FixAsked    []replayCommand       `json:"fix_commands"`
	Checks      []PRVerificationCheck `json:"checks"`
	FixVerified bool                  `json:"fix_verified"`
	FixSummary  string                `json:"fix_summary"`
	FixError    string                `json:"fix_error"`
	ServeOK     bool                  `json:"serve_verified"`
	ServeError  string                `json:"serve_error"`
	DefVerified bool                  `json:"default_verified"`
	DefError    string                `json:"default_error"`
	Dcverify    string                `json:"dcverify"`
	DcverifyWhy []string              `json:"dcverify_why"`
}

type cleanTree struct{ devcouncil.PathChecker }

func (cleanTree) ExistingPaths(p []string) ([]string, []string) { return p, nil }
func (cleanTree) VerifyPaths(context.Context, []string, string, devcouncil.Baseline) devcouncil.PathReport {
	return devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}
}

func TestAffectedTestsGateReplay(t *testing.T) {
	setAffectedTestsGateForTest(t, os.Getenv("MANVI_EXP_AFFECTED_TESTS_GATE") == "1")
	raw, err := os.ReadFile(os.Getenv("ATG_JOB"))
	if err != nil {
		t.Fatal(err)
	}
	var job replayJob
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	blast, _, err := parsePRBlast(job.Blast)
	if err != nil {
		t.Fatalf("blast: %v", err)
	}

	var ans replayAnswer
	// One execution per distinct command: the auto-fix path asks for the same
	// ones as the affected-tests check.
	seen := map[string]PRVerifyCmdResult{}
	inner := defaultPRVerifyCmdRunnerForRoot(job.Dir)
	if job.Mode == "sandboxed" {
		ans.Backend = string(sandbox.ProbeHostContainment(ctx).Backend)
	}
	asked := &ans.TestsAsked
	runner := func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult {
		*asked = append(*asked, replayCommand{Dir: dir, Argv: argv})
		key := dir + "\x00" + strings.Join(argv, "\x00")
		if r, ok := seen[key]; ok {
			return r
		}
		var r PRVerifyCmdResult
		switch job.Mode {
		case "plan":
		case "open":
			got, ok := job.Results[key]
			if !ok {
				t.Fatalf("no recorded result for %q", argv)
			}
			r = PRVerifyCmdResult{ExitCode: got.Exit, DurationMS: got.MS, TimedOut: got.TimedOut || got.MS > timeout.Milliseconds()}
			if got.Exit != 0 {
				r.Err = fmt.Errorf("exit status %d", got.Exit)
			}
		case "sandboxed":
			r = inner(ctx, dir, argv, timeout)
		default:
			t.Fatalf("mode %q", job.Mode)
		}
		seen[key] = r
		ans.Commands = append(ans.Commands, replayCommand{Dir: dir, Argv: argv, TimeoutMS: timeout.Milliseconds(), Exit: r.ExitCode, MS: r.DurationMS, Output: r.Output})
		return r
	}

	pool := NewWarmDevmapPool(job.Devmap)
	defer func() { _ = pool.Close() }()
	m := &PRReviewModule{Deps: PRReviewDeps{
		VerifierBinary: job.Verifier, AllowVerificationExec: true, RunVerificationCmd: runner,
		Devmap: func(ctx context.Context, root string) DevmapClient { return pool.ForRoot(ctx, root) },
	}}
	on := true
	ans.Complete = blast.Complete
	ans.Paths = collectAffectedTestPaths(blast, nil)
	v := m.runPRVerificationChecks(ctx, job.Dir, PRReviewCoverage{}, blast, nil, PRReviewParams{RunAffectedTests: &on}, "", "", job.Changed...)
	ans.Checks = slices.Clone(v.Checks)

	note := func(err error) string {
		if err == nil {
			return ""
		}
		return err.Error()
	}
	asked = &ans.FixAsked
	fixDir := job.Dir
	if job.FixDir != "" {
		fixDir = job.FixDir
		inner = defaultPRVerifyCmdRunnerForRoot(fixDir)
		if affectedTestsGateOn() { // the fix is shown at the reviewed checkout's path
			inner = affectedTestsGateRunner(fixDir, job.BaseDir)
			if os.Getenv("PYTHONPATH") != "" {
				t.Setenv("PYTHONPATH", job.BaseDir+"/src")
			}
		}
	}
	if job.Clean {
		m.Deps.NewVerifier = func(string, string, string) (devcouncil.PathChecker, error) { return cleanTree{}, nil }
	}
	ans.FixSummary, err = m.verifyAutoFixWorktreeWithDevmap(ctx, job.BaseDir, fixDir, job.Changed, ans.Paths, nil)
	ans.FixVerified, ans.FixError = err == nil, note(err)
	if affectedTestsGateOn() { // these two arms are about the shipped gate
		writeReplayAnswer(t, ans)
		return
	}
	asked = new([]replayCommand)
	// `manvi serve` is the only shipped caller that can auto-fix, and it never
	// opts in to running repository commands.
	shipped := &PRReviewModule{Deps: PRReviewDeps{VerifierBinary: job.Verifier, Devmap: m.Deps.Devmap}}
	_, err = shipped.verifyAutoFixWorktreeWithDevmap(ctx, job.BaseDir, job.Dir, job.Changed, ans.Paths, nil)
	ans.ServeOK, ans.ServeError = err == nil, note(err)
	_, err = m.verifyAutoFixWorktreeWithDevmap(ctx, job.BaseDir, job.Dir, job.Changed, nil, nil)
	ans.DefVerified, ans.DefError = err == nil, note(err)
	checker, err := devcouncil.NewPathVerifier(job.Dir, job.Verifier, "")
	if err != nil {
		t.Fatal(err)
	}
	rep := devcouncil.VerifyPresent(ctx, checker, job.Changed, "", devcouncil.Baseline{})
	ans.Dcverify = string(rep.Verdict)
	ans.DcverifyWhy = append(append([]string{}, rep.Degraded...), rep.Omitted...)

	writeReplayAnswer(t, ans)
}

func writeReplayAnswer(t *testing.T, ans replayAnswer) {
	t.Helper()
	out, err := json.Marshal(ans)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("ATG_ANSWER"), out, 0o600); err != nil {
		t.Fatal(err)
	}
}
