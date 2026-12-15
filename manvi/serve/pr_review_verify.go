package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// Verification check statuses. A check that could not run is always PRCheckNotRun,
// never PRCheckPassed.
const (
	PRCheckPassed = "passed"
	PRCheckFailed = "failed"
	PRCheckNotRun = "not_run"

	PRCheckKindCoverage      = "coverage"
	PRCheckKindAffectedTests = "affected_tests"
	PRCheckKindRequiredCheck = "required_check"
	PRCheckKindTool          = "tool"

	defaultPRVerifyCheckTimeout = 2 * time.Minute
	maxPRVerifyOutputExcerpt    = 4096
)

// PRRequiredCheck defines one configured repository check command to run inside
// a bounded sandbox during PR review.
type PRRequiredCheck struct {
	Name       string   `json:"name"`
	Command    []string `json:"command"`
	WorkDir    string   `json:"work_dir,omitempty"`
	TimeoutSec int      `json:"timeout_sec,omitempty"`
}

// PRVerificationCheck is the structured result of one deterministic verification
// check (diff coverage, DevMap-selected affected tests, required repo check, or
// read-only tool availability).
type PRVerificationCheck struct {
	Name          string   `json:"name"`
	Kind          string   `json:"kind" contract:"enum=coverage|affected_tests|required_check|tool"`
	Status        string   `json:"status" contract:"enum=passed|failed|not_run"`
	Reason        string   `json:"reason,omitempty"`
	Targets       []string `json:"targets,omitempty"`
	OutputExcerpt string   `json:"output_excerpt,omitempty"`
	DurationMS    int64    `json:"duration_ms,omitempty"`
}

// PRReviewCoverage surfaces dcverify diff coverage execution status.
type PRReviewCoverage struct {
	Measured      bool   `json:"measured"`
	Status        string `json:"status" contract:"enum=passed|failed|not_run"`
	SkippedReason string `json:"skipped_reason,omitempty"`
	CoveragePath  string `json:"coverage_path,omitempty"`
}

// PRReviewVerification collects all deterministic verification checks run
// alongside the PR gate.
type PRReviewVerification struct {
	Checks []PRVerificationCheck `json:"checks"`
}

// PRVerifyCmdResult is the outcome of running one sandboxed verification command.
type PRVerifyCmdResult struct {
	ExitCode   int
	Output     string
	DurationMS int64
	TimedOut   bool
	Err        error
}

// PRVerifyCmdRunner executes a bounded sandboxed command inside dir.
type PRVerifyCmdRunner func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult

// defaultPRVerifyCmdRunner runs argv inside dir with a minimal allowlisted
// environment (no GitHub tokens, AWS keys, or LLM credentials) and a process
// group timeout bound.
func defaultPRVerifyCmdRunner(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult {
	if len(argv) == 0 {
		return PRVerifyCmdResult{ExitCode: -1, Err: errors.New("empty command")}
	}
	if timeout <= 0 {
		timeout = defaultPRVerifyCheckTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...) //nolint:gosec // bounded verification command in sandboxed env
	proc.ConfigureGroup(cmd)
	cmd.Dir = dir
	cmd.Env = prVerifyAllowlistedEnv()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err, timedOut := proc.RunBounded(runCtx, cmd.Run)
	dur := time.Since(start).Milliseconds()

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return PRVerifyCmdResult{
		ExitCode:   exitCode,
		Output:     truncateReviewText(buf.String(), maxPRVerifyOutputExcerpt),
		DurationMS: dur,
		TimedOut:   timedOut,
		Err:        err,
	}
}

// prVerifyAllowlistedEnv returns a minimal environment for sandboxed test and
// check execution, stripping provider keys and GitHub credentials.
func prVerifyAllowlistedEnv() []string {
	allowed := map[string]struct{}{
		"PATH": {}, "HOME": {}, "TMPDIR": {}, "TEMP": {}, "TMP": {},
		"LANG": {}, "LC_ALL": {}, "LC_CTYPE": {}, "TZ": {},
		"GOPATH": {}, "GOMODCACHE": {}, "GOCACHE": {}, "GOTOOLCHAIN": {}, "CGO_ENABLED": {},
		"CARGO_HOME": {}, "RUSTUP_HOME": {}, "RUST_TEST_THREADS": {}, "TOKIO_WORKER_THREADS": {},
	}
	base := childenv.Inherit()
	env := make([]string, 0, len(allowed))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, keep := allowed[k]; keep {
			env = append(env, entry)
		}
	}
	return env
}

// affectedTestPlan partitions DevMap-selected test paths by runner using
// dctestselect-compatible selection semantics.
type affectedTestPlan struct {
	GoModules    map[string][]string // moduleDir (rel to root) -> unique package dirs (e.g. "./pkg")
	RustCrates   map[string][]string // workspaceDir (rel to root) -> unique crate names
	Unsupported  []string            // test paths with no supported runner
	AllTestPaths []string
}

func collectAffectedTestPaths(blast *mapclient.Blast, slicesIn []PRDevMapSlice) []string {
	var paths []string
	add := func(p string) {
		p = filepath.ToSlash(strings.TrimSpace(p))
		p = strings.TrimPrefix(p, "./")
		if p == "" || checkPRReviewRepoPath(p) != nil {
			return
		}
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	if blast != nil {
		for _, t := range blast.Tests {
			add(t.Path)
		}
	}
	for _, s := range slicesIn {
		for _, t := range s.AffectedTests {
			add(t)
		}
	}
	slices.Sort(paths)
	return paths
}

func planAffectedTests(root string, testPaths []string) affectedTestPlan {
	plan := affectedTestPlan{
		GoModules:    make(map[string][]string),
		RustCrates:   make(map[string][]string),
		AllTestPaths: slices.Clone(testPaths),
	}
	for _, rel := range testPaths {
		switch {
		case strings.HasSuffix(rel, "_test.go"):
			modDir, pkgRel, ok := findGoModuleForTest(root, rel)
			if !ok {
				plan.Unsupported = append(plan.Unsupported, rel)
				continue
			}
			if !slices.Contains(plan.GoModules[modDir], pkgRel) {
				plan.GoModules[modDir] = append(plan.GoModules[modDir], pkgRel)
			}
		case strings.HasSuffix(rel, ".rs"):
			wsDir, crate, ok := findCargoCrateForTest(root, rel)
			if !ok {
				plan.Unsupported = append(plan.Unsupported, rel)
				continue
			}
			if !slices.Contains(plan.RustCrates[wsDir], crate) {
				plan.RustCrates[wsDir] = append(plan.RustCrates[wsDir], crate)
			}
		default:
			plan.Unsupported = append(plan.Unsupported, rel)
		}
	}
	for k := range plan.GoModules {
		slices.Sort(plan.GoModules[k])
	}
	for k := range plan.RustCrates {
		slices.Sort(plan.RustCrates[k])
	}
	slices.Sort(plan.Unsupported)
	return plan
}

// findGoModuleForTest walks upward from rel within root to find the nearest go.mod.
func findGoModuleForTest(root, rel string) (modDir string, pkgRel string, ok bool) {
	dir := filepath.ToSlash(filepath.Dir(rel))
	cur := dir
	for {
		candidate := filepath.Join(root, filepath.FromSlash(cur), "go.mod")
		if _, err := os.Stat(candidate); err == nil {
			relPkg, relErr := filepath.Rel(filepath.Join(root, filepath.FromSlash(cur)), filepath.Join(root, filepath.FromSlash(dir)))
			if relErr != nil {
				return "", "", false
			}
			relPkg = filepath.ToSlash(relPkg)
			if relPkg == "." {
				relPkg = "."
			} else if !strings.HasPrefix(relPkg, "./") {
				relPkg = "./" + relPkg
			}
			return cur, relPkg, true
		}
		if cur == "." || cur == "" {
			break
		}
		parent := filepath.ToSlash(filepath.Dir(cur))
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", "", false
}

// findCargoCrateForTest walks upward from rel within root to find Cargo.toml and
// extracts the package name.
func findCargoCrateForTest(root, rel string) (wsDir string, crateName string, ok bool) {
	cur := filepath.ToSlash(filepath.Dir(rel))
	for {
		tomlPath := filepath.Join(root, filepath.FromSlash(cur), "Cargo.toml")
		data, err := os.ReadFile(tomlPath) //nolint:gosec // bounded to repo root
		if err == nil {
			if name := parseCargoPackageName(string(data)); name != "" {
				return cur, name, true
			}
		}
		if cur == "." || cur == "" {
			break
		}
		parent := filepath.ToSlash(filepath.Dir(cur))
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", "", false
}

func parseCargoPackageName(tomlText string) string {
	inPkg := false
	for _, rawLine := range strings.Split(tomlText, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "[") {
			inPkg = line == "[package]"
			continue
		}
		if !inPkg {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "name" {
			v = strings.TrimSpace(v)
			v = strings.Trim(v, `"'`)
			return v
		}
	}
	return ""
}

// runPRVerificationChecks executes DevMap-selected affected tests and configured
// required repository checks inside bounded sandboxes, and records coverage and
// dcgrep availability checks. Unrun checks are always reported as not_run.
func (m *PRReviewModule) runPRVerificationChecks(
	ctx context.Context,
	root string,
	coverage PRReviewCoverage,
	blast *mapclient.Blast,
	slicesIn []PRDevMapSlice,
	params PRReviewParams,
	grepStatus, grepReason string,
) PRReviewVerification {
	runner := m.Deps.RunVerificationCmd
	if runner == nil {
		runner = defaultPRVerifyCmdRunner
	}

	var checks []PRVerificationCheck

	// 1. Coverage check record (only when coverage was requested or measured;
	// if coverage_path was supplied and failed to measure, or if coverage
	// measurement was skipped with a reason, record explicitly).
	covCheck := PRVerificationCheck{
		Name:   "dcverify:diff_coverage",
		Kind:   PRCheckKindCoverage,
		Status: coverage.Status,
		Reason: coverage.SkippedReason,
	}
	if coverage.CoveragePath != "" {
		covCheck.Targets = []string{coverage.CoveragePath}
	}
	checks = append(checks, covCheck)

	// 2. DevMap-selected affected tests.
	runAffected := params.RunAffectedTests == nil || *params.RunAffectedTests
	testPaths := collectAffectedTestPaths(blast, slicesIn)
	if runAffected && len(testPaths) > 0 {
		checks = append(checks, runAffectedTestsInDir(ctx, root, testPaths, runner)...)
	} else if !runAffected && len(testPaths) > 0 {
		checks = append(checks, PRVerificationCheck{
			Name:    "affected_tests",
			Kind:    PRCheckKindAffectedTests,
			Status:  PRCheckNotRun,
			Reason:  "affected test execution disabled by caller",
			Targets: testPaths,
		})
	}

	// 3. Configured required repository checks.
	for _, rc := range params.RequiredChecks {
		checks = append(checks, runOneRequiredCheck(ctx, root, rc, runner))
	}

	// 4. Record dcgrep tool unavailability when explicitly configured/expected
	// and unusable (never silently report passed).
	if grepStatus == PRCheckNotRun && (strings.TrimSpace(m.Deps.GrepBinary) != "" || strings.TrimSpace(os.Getenv("MANVI_GREP_BINARY")) != "") {
		checks = append(checks, PRVerificationCheck{
			Name:   "tool:dcgrep",
			Kind:   PRCheckKindTool,
			Status: PRCheckNotRun,
			Reason: grepReason,
		})
	}

	return PRReviewVerification{Checks: checks}
}

func runAffectedTestsInDir(ctx context.Context, root string, testPaths []string, runner PRVerifyCmdRunner) []PRVerificationCheck {
	plan := planAffectedTests(root, testPaths)
	var checks []PRVerificationCheck

	goModDirs := make([]string, 0, len(plan.GoModules))
	for d := range plan.GoModules {
		goModDirs = append(goModDirs, d)
	}
	slices.Sort(goModDirs)
	for _, modDir := range goModDirs {
		pkgs := plan.GoModules[modDir]
		workDir := filepath.Join(root, filepath.FromSlash(modDir))
		name := "affected_tests:go"
		if modDir != "." && modDir != "" {
			name += ":" + modDir
		}
		if _, err := exec.LookPath("go"); err != nil && runner == nil {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  "go toolchain not found on PATH",
				Targets: pkgs,
			})
			continue
		}
		argv := append([]string{"go", "test", "-count=1"}, pkgs...)
		res := runner(ctx, workDir, argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, pkgs, res))
	}

	rustDirs := make([]string, 0, len(plan.RustCrates))
	for d := range plan.RustCrates {
		rustDirs = append(rustDirs, d)
	}
	slices.Sort(rustDirs)
	for _, wsDir := range rustDirs {
		crates := plan.RustCrates[wsDir]
		workDir := filepath.Join(root, filepath.FromSlash(wsDir))
		name := "affected_tests:rust"
		if wsDir != "." && wsDir != "" {
			name += ":" + wsDir
		}
		argv := []string{"cargo", "test", "--locked"}
		for _, c := range crates {
			argv = append(argv, "-p", c)
		}
		res := runner(ctx, workDir, argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, crates, res))
	}

	if len(plan.Unsupported) > 0 {
		checks = append(checks, PRVerificationCheck{
			Name:    "affected_tests:unsupported",
			Kind:    PRCheckKindAffectedTests,
			Status:  PRCheckNotRun,
			Reason:  "no supported test runner for selected affected test paths",
			Targets: plan.Unsupported,
		})
	}
	return checks
}

func runOneRequiredCheck(ctx context.Context, root string, rc PRRequiredCheck, runner PRVerifyCmdRunner) PRVerificationCheck {
	name := strings.TrimSpace(rc.Name)
	if name == "" {
		name = "required_check"
	}
	if len(rc.Command) == 0 || strings.TrimSpace(rc.Command[0]) == "" {
		return PRVerificationCheck{
			Name:   name,
			Kind:   PRCheckKindRequiredCheck,
			Status: PRCheckNotRun,
			Reason: "required check has no command configured",
		}
	}
	workDir := root
	if strings.TrimSpace(rc.WorkDir) != "" {
		if err := checkPRReviewRepoPath(rc.WorkDir); err != nil {
			return PRVerificationCheck{
				Name:   name,
				Kind:   PRCheckKindRequiredCheck,
				Status: PRCheckNotRun,
				Reason: fmt.Sprintf("invalid required check work_dir %q: %v", rc.WorkDir, err),
			}
		}
		workDir = filepath.Join(root, filepath.FromSlash(rc.WorkDir))
	}
	timeout := defaultPRVerifyCheckTimeout
	if rc.TimeoutSec > 0 {
		timeout = time.Duration(rc.TimeoutSec) * time.Second
	}
	res := runner(ctx, workDir, rc.Command, timeout)
	return verifyCmdResultToCheck(name, PRCheckKindRequiredCheck, rc.Command, res)
}

func verifyCmdResultToCheck(name, kind string, targets []string, res PRVerifyCmdResult) PRVerificationCheck {
	chk := PRVerificationCheck{
		Name:          name,
		Kind:          kind,
		Targets:       targets,
		OutputExcerpt: res.Output,
		DurationMS:    res.DurationMS,
	}
	switch {
	case res.TimedOut:
		chk.Status = PRCheckNotRun
		chk.Reason = "check timed out before completing"
	case res.Err == nil && res.ExitCode == 0:
		chk.Status = PRCheckPassed
	case errors.Is(res.Err, exec.ErrNotFound) || errors.Is(res.Err, os.ErrNotExist) || res.ExitCode < 0:
		chk.Status = PRCheckNotRun
		if res.Err != nil {
			chk.Reason = res.Err.Error()
		} else {
			chk.Reason = "check could not be executed"
		}
	default:
		chk.Status = PRCheckFailed
		chk.Reason = fmt.Sprintf("exited with status %d", res.ExitCode)
	}
	return chk
}

// writePRVerificationSection renders coverage, affected tests, and required
// check evidence for the reviewer prompt.
func writePRVerificationSection(b *strings.Builder, cov PRReviewCoverage, v PRReviewVerification) {
	b.WriteString("\n--- Verification evidence (deterministic; cite this evidence where relevant) ---\n")
	if cov.Measured {
		fmt.Fprintf(b, "Diff coverage: measured (%s)\n", cov.Status)
	} else {
		reason := cov.SkippedReason
		if reason == "" {
			reason = "coverage artifact unavailable"
		}
		fmt.Fprintf(b, "Diff coverage: not_run (%s)\n", reason)
	}
	for _, c := range v.Checks {
		if c.Kind == PRCheckKindCoverage {
			continue
		}
		fmt.Fprintf(b, "- [%s] %s (%s)", c.Status, promptText(c.Name), c.Kind)
		if c.Reason != "" {
			fmt.Fprintf(b, ": %s", promptText(c.Reason))
		}
		if len(c.Targets) > 0 {
			fmt.Fprintf(b, " targets=[%s]", promptList(c.Targets))
		}
		b.WriteString("\n")
		if c.Status == PRCheckFailed && strings.TrimSpace(c.OutputExcerpt) != "" {
			fmt.Fprintf(b, "  output:\n```\n%s\n```\n", truncateReviewText(c.OutputExcerpt, 1024))
		}
	}
}
