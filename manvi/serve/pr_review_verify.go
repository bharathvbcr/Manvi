package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/testplan"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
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
	maxPRVerifyCheckTimeout     = 5 * time.Minute
	maxPRRequiredChecks         = 8
	maxPRRequiredCheckArgs      = 64
	maxPRRequiredCheckArgBytes  = 4096
	maxPRAffectedTestRuns       = 8
	maxPRAffectedTestPaths      = 64
	maxPRVerifyOutputExcerpt    = 4096
)

// prVerifyWrapExec is the OS containment hook used by the default verification
// command runner. Replaced only in unit tests.
var prVerifyWrapExec = sandbox.WrapExecCommand

// prVerifyProbeContainment probes the active OS containment backend. Replaced
// only in unit tests.
var prVerifyProbeContainment = sandbox.ProbeHostContainment

// PRRequiredCheck defines one configured repository check command to run inside
// an OS-contained sandbox during PR review when explicitly opted in.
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

	failures map[string]int // testFailures of the whole output, where the runner read it
}

// failureNames is what failed, read from the excerpt when the runner, such as an
// injected one, did not read the whole output.
func (r PRVerifyCmdResult) failureNames(argv []string) map[string]int {
	if r.failures != nil || len(argv) == 0 {
		return r.failures
	}
	return testFailures(strings.TrimSuffix(filepath.Base(argv[0]), ".exe"), r.Output)
}

// PRVerifyCmdRunner executes a bounded OS-contained command inside dir.
type PRVerifyCmdRunner func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult

// resolveExternalVerifyBinary resolves argv0 to a canonical absolute path
// strictly outside the untrusted checkout root and verifies it is an executable
// regular file. Relative paths into the checkout, checkout-local binaries, and
// symlinks resolving inside root are refused.
func resolveExternalVerifyBinary(root, argv0 string) (string, error) {
	raw := strings.TrimSpace(argv0)
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", errors.New("verification command executable is empty or invalid")
	}
	var candidate string
	if filepath.IsAbs(raw) {
		candidate = raw
	} else if strings.ContainsRune(raw, filepath.Separator) || strings.ContainsRune(raw, '/') {
		return "", fmt.Errorf("verification command %q must be a bare executable name on PATH or an absolute path outside the checkout", raw)
	} else {
		found, err := exec.LookPath(raw)
		if err != nil {
			return "", fmt.Errorf("resolve verification command %q on PATH: %w", raw, err)
		}
		abs, absErr := filepath.Abs(found)
		if absErr != nil {
			return "", fmt.Errorf("resolve absolute path for %q: %w", raw, absErr)
		}
		candidate = abs
	}
	canonical, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve symlinks for verification command %q: %w", candidate, err)
	}
	if !filepath.IsAbs(canonical) {
		return "", fmt.Errorf("verification command %q did not resolve to an absolute path", candidate)
	}
	within, err := pathWithin(root, canonical)
	if err != nil {
		return "", fmt.Errorf("validate verification command %q against checkout root: %w", canonical, err)
	}
	if within {
		return "", fmt.Errorf("refusing verification command %q inside untrusted checkout root", canonical)
	}
	info, statErr := os.Stat(canonical)
	if statErr != nil {
		return "", fmt.Errorf("stat verification command %q: %w", canonical, statErr)
	}
	if !execfile.Runnable(canonical, info) {
		return "", fmt.Errorf("verification command %q is not an executable file", canonical)
	}
	return canonical, nil
}

// resolveVerifyExecutable validates argv0 via resolveExternalVerifyBinary
// against every root, then preserves the symlink path (e.g. /path/to/cargo
// pointing to rustup) when it is an absolute path strictly outside all roots.
func resolveVerifyExecutable(argv0 string, roots ...string) (string, error) {
	if len(roots) == 0 {
		return "", errors.New("verification command root is empty")
	}
	var canonical string
	for _, r := range roots {
		bin, err := resolveExternalVerifyBinary(r, argv0)
		if err != nil {
			return "", err
		}
		if canonical == "" {
			canonical = bin
		}
	}
	raw := strings.TrimSpace(argv0)
	if filepath.IsAbs(raw) {
		if !insideEither(raw, roots...) {
			return raw, nil
		}
		return canonical, nil
	}
	if named, err := exec.LookPath(raw); err == nil {
		if abs, absErr := filepath.Abs(named); absErr == nil && filepath.IsAbs(abs) && !insideEither(abs, roots...) {
			return abs, nil
		}
	}
	return canonical, nil
}

// classifyVerifyBuildNotReady detects when a verification command could not
// start or build because of missing offline dependencies, a read-only cache,
// or sandbox setup failure, returning a non-nil diagnostic error so the check
// is reported as PRCheckNotRun rather than PRCheckFailed.
func classifyVerifyBuildNotReady(program string, exitCode int, output string) error {
	if exitCode == 0 {
		return nil
	}
	// The text is partly the tested code's own, so each sign counts only where
	// the tool itself writes it, and never once a test has run: a failing test
	// that prints one must stay a failure. bwrap reports before it starts
	// anything, so its line is the first.
	if exitCode == 1 && strings.HasPrefix(output, "bwrap: ") {
		return fmt.Errorf("sandbox setup failed: %s", truncateReviewTail(output, 512))
	}
	pat := gatePatterns()
	switch program {
	case "go":
		if (pat.goNotReady.MatchString(output) || pat.goNoCache.MatchString(output)) && !strings.Contains(output, "--- FAIL") && !pat.goTestFailed.MatchString(output) {
			return errors.New("a module's dependencies or build cache are not available in the offline sandbox")
		}
	case "cargo":
		if exitCode == 101 && (pat.cargoNotReady.MatchString(output) || pat.cargoReadOnly.MatchString(output)) &&
			!strings.Contains(output, "test result: ") && !strings.Contains("\n"+output, "\nrunning ") {
			return errors.New("the dependencies are not installed or not locked, or the build directory is not writable in the offline sandbox")
		}
	}
	return nil
}

// validatePRRequiredCheckCommand refuses, before anything runs, a required
// check whose argv is empty, too long, or whose argv[0] does not resolve to
// an executable outside the checkout: a check names a program the operator
// installed, never one the pull request under review could have written.
// The runner resolves argv[0] again before it starts the check, so what runs
// is what was checked here or nothing.
func validatePRRequiredCheckCommand(root string, rc PRRequiredCheck) *Error {
	name := strings.TrimSpace(rc.Name)
	if len(rc.Command) == 0 || strings.TrimSpace(rc.Command[0]) == "" {
		return badRequest("required_check %q has no command", name)
	}
	if len(rc.Command) > maxPRRequiredCheckArgs {
		return badRequest("required_check %q command has %d arguments; at most %d are allowed", name, len(rc.Command), maxPRRequiredCheckArgs)
	}
	for _, arg := range rc.Command {
		if len(arg) > maxPRRequiredCheckArgBytes || strings.ContainsRune(arg, 0) {
			return badRequest("required_check %q has an argument longer than %d bytes or holding a NUL", name, maxPRRequiredCheckArgBytes)
		}
	}
	if _, err := resolveExternalVerifyBinary(root, rc.Command[0]); err != nil {
		return badRequest("required_check %q: %v", name, err)
	}
	return nil
}

// removeVerifyTemp removes a run's temporary directory. A module cache under
// it holds read-only directories, which RemoveAll cannot empty.
func removeVerifyTemp(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // G302: a directory of this run's own needs its owner's search bit to be emptied
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

// defaultPRVerifyCmdRunnerForRoot returns a PRVerifyCmdRunner that validates
// argv[0] outside root (preserving symlink names such as cargo -> rustup),
// wraps execution in Manvi's Tier 1 OS sandbox (private in-memory copy with
// writable /tmp caches under bubblewrap, read-only host paths, deny-all
// network egress, auto-discovered secret hides), strips credentials from the
// child environment, and bounds execution with a capped process-group timeout.
// Fails closed if containment is unavailable. It runs affected tests: a test
// command that exits 0 without running a test has not run.
func defaultPRVerifyCmdRunnerForRoot(root string) PRVerifyCmdRunner {
	return containedVerifyRunner(root, verifyRunOptions{testsMustRun: true})
}

// requiredCheckRunnerForRoot is the same for the checks an operator named. Those
// may read what an earlier build left in an ignored directory, and their exit
// status is the answer: `cargo test --no-run` passes when it exits 0.
func requiredCheckRunnerForRoot(root string) PRVerifyCmdRunner {
	return containedVerifyRunner(root, verifyRunOptions{testsMustRun: affectedTestsGateOn(), showBuildOutputs: true})
}

// verifyRunOptions is how an affected test and a required check differ.
type verifyRunOptions struct {
	testsMustRun     bool // a test command that exits 0 having run no test is not run
	showBuildOutputs bool // the command sees the git-ignored build outputs of the checkout
}

func containedVerifyRunner(root string, opts verifyRunOptions) PRVerifyCmdRunner {
	if affectedTestsGateOn() {
		return privateCopyVerifyRunner(root, root, opts)
	}
	return func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult {
		if len(argv) == 0 {
			return PRVerifyCmdResult{ExitCode: -1, Err: errors.New("empty command")}
		}
		if prVerifyProbeContainment(ctx).Backend == sandbox.ContainmentBackendBwrap {
			return privateCopyVerifyRunner(root, root, opts)(ctx, dir, argv, timeout)
		}
		if timeout <= 0 {
			timeout = defaultPRVerifyCheckTimeout
		}
		if timeout > maxPRVerifyCheckTimeout {
			timeout = maxPRVerifyCheckTimeout
		}

		execBin, binErr := resolveVerifyExecutable(argv[0], root)
		if binErr != nil {
			return PRVerifyCmdResult{ExitCode: -1, Err: binErr}
		}
		resolvedArgv := make([]string, len(argv))
		resolvedArgv[0] = execBin
		copy(resolvedArgv[1:], argv[1:])

		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		egressPolicy := sandbox.EgressPolicy{
			Mode:       sandbox.EgressDenyAll,
			DenyRawIPs: true,
		}
		// The one place the command may write, and only this run uses it.
		runTmp, tmpErr := os.MkdirTemp("", "manvi-verify-*")
		if tmpErr != nil {
			return PRVerifyCmdResult{ExitCode: -1, Err: fmt.Errorf("create the verification command's temporary directory: %w", tmpErr)}
		}
		defer removeVerifyTemp(runTmp)
		if real, err := filepath.EvalSymlinks(runTmp); err == nil {
			runTmp = real
		}
		wsSpec := sandbox.WorkspaceSpec{
			WorktreeRoot: root,
			TmpDir:       runTmp,
			ReadOnly:     true,
			EgressMode:   sandbox.EgressDenyAll,
			EgressPolicy: &egressPolicy,
		}
		wrapped, wrapErr := prVerifyWrapExec(runCtx, wsSpec, resolvedArgv)
		if wrapErr != nil {
			return PRVerifyCmdResult{ExitCode: -1, Err: fmt.Errorf("OS containment unavailable for verification command: %w", wrapErr)}
		}
		defer func() { _ = wrapped.Close() }()
		if len(wrapped.Argv) == 0 {
			return PRVerifyCmdResult{ExitCode: -1, Err: errors.New("OS containment wrapper produced empty argv")}
		}

		start := time.Now()
		cmd := exec.CommandContext(runCtx, wrapped.Argv[0], wrapped.Argv[1:]...) //nolint:gosec // OS-contained verification command with validated external argv[0]
		if len(wrapped.ExtraFiles) > 0 {
			cmd.ExtraFiles = append(cmd.ExtraFiles, wrapped.ExtraFiles...)
		}
		proc.ConfigureGroup(cmd)
		cmd.Dir = dir
		cmd.Env = append(sandbox.SanitizedSandboxEnv(prVerifyAllowlistedEnv()), hostVerifyBuildEnv(runTmp)...)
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
		output := buf.String()
		program := strings.TrimSuffix(filepath.Base(argv[0]), ".exe")
		if notReadyErr := classifyVerifyBuildNotReady(program, exitCode, output); notReadyErr != nil {
			exitCode = -1
			err = notReadyErr
		} else if opts.testsMustRun && ranNoTest(program, argv, exitCode, output) {
			exitCode = -1
			err = errNoTestRan
		}
		return PRVerifyCmdResult{
			ExitCode:   exitCode,
			Output:     truncateReviewTail(output, maxPRVerifyOutputExcerpt),
			DurationMS: dur,
			TimedOut:   timedOut,
			Err:        err,
		}
	}
}

// prVerifyAllowlistedEnv returns a minimal environment for sandboxed test and
// check execution, stripping provider keys and GitHub credentials.
func prVerifyAllowlistedEnv() []string {
	allowed := map[string]struct{}{
		"PATH": {}, "HOME": {}, "TMPDIR": {}, "TEMP": {}, "TMP": {},
		"LANG": {}, "LC_ALL": {}, "LC_CTYPE": {}, "TZ": {}, "NO_COLOR": {}, "CI": {},
		"GOPATH": {}, "GOMODCACHE": {}, "GOCACHE": {}, "GOTOOLCHAIN": {}, "CGO_ENABLED": {},
		"CARGO_HOME": {}, "RUSTUP_HOME": {}, "RUST_TEST_THREADS": {}, "TOKIO_WORKER_THREADS": {},
		"NODE_PATH": {}, "NODE_OPTIONS": {}, "NPM_CONFIG_CACHE": {}, "NPM_CONFIG_OFFLINE": {},
		"PYTHONDONTWRITEBYTECODE": {}, "PYTHONPATH": {}, "VIRTUAL_ENV": {}, "PYTHONNOUSERSITE": {}, "PYTHONUNBUFFERED": {},
		"SWIFT_BUILD_PATH": {}, "SWIFTPM_CACHE_PATH": {}, "SWIFTPM_CONFIG_PATH": {},
	}
	// Without these, programs on Windows find neither the system nor, in rustc's
	// case, the installed linker. Elsewhere they are not set.
	for _, name := range []string{
		"SystemRoot", "SystemDrive", "windir", "COMSPEC", "PATHEXT", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
		"ProgramData", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432",
		"USERPROFILE", "APPDATA", "LOCALAPPDATA",
	} {
		allowed[childenv.Key(name)] = struct{}{}
	}
	base := childenv.Inherit()
	env := make([]string, 0, len(allowed)+1)
	hasNoBytecode := false
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, keep := allowed[childenv.Key(k)]; !keep { // Windows spells PATH "Path"
			continue
		}
		if childenv.Key(k) == "PYTHONDONTWRITEBYTECODE" {
			if strings.TrimSpace(v) == "" {
				continue
			}
			hasNoBytecode = true
		}
		env = append(env, entry)
	}
	if !hasNoBytecode {
		env = append(env, "PYTHONDONTWRITEBYTECODE=1")
	}
	return env
}

// affectedTestPlan partitions DevMap-selected test paths by runner using
// the shared DevCouncil dc/testplan planner.
type affectedTestPlan struct {
	GoModules    map[string][]string // moduleDir (rel to root) -> unique package dirs (e.g. "./pkg")
	RustCrates   map[string][]string // workspaceDir (rel to root) -> unique crate names
	Groups       []testplan.Group    // planned invocations across Go, Rust, TypeScript, Python, Swift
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
	return planAffectedTestsWithChanged(root, nil, testPaths)
}

func changedRustFiles(changed []string) []string {
	var rust []string
	for _, f := range changed {
		cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(f)))
		if cleaned == "" || cleaned == "." {
			continue
		}
		if testplan.DetectLanguage(cleaned) == testplan.LangRust {
			rust = append(rust, cleaned)
		}
	}
	return rust
}

// planAffectedTestsWithChanged plans affected test commands for the shipped
// review verification path. For non-Rust changes, behavior is identical to
// testplan.PlanTests(root, testPaths). When Rust files are changed, each
// changed Rust crate plus its transitive Cargo workspace dependents (matching
// dctestselect's crate-dependent widening) are scheduled while excluding
// crates outside the active Cargo workspace boundary.
func planAffectedTestsWithChanged(root string, changed, testPaths []string) affectedTestPlan {
	rustChanged := changedRustFiles(changed)
	if len(rustChanged) == 0 {
		shared := testplan.PlanTests(root, testPaths, testplan.Options{})
		plan := affectedTestPlan{
			GoModules:    make(map[string][]string),
			RustCrates:   make(map[string][]string),
			Groups:       shared.Groups,
			Unsupported:  shared.Unsupported,
			AllTestPaths: shared.AllTestPaths,
		}
		for _, g := range shared.Groups {
			switch g.Kind {
			case testplan.LangGo:
				plan.GoModules[g.WorkDir] = slices.Clone(g.Targets)
			case testplan.LangRust:
				plan.RustCrates[g.WorkDir] = slices.Clone(g.Targets)
			}
		}
		return plan
	}

	var nonRustTestPaths, rustTestPaths []string
	for _, p := range testPaths {
		cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(p)))
		if cleaned == "" || cleaned == "." {
			continue
		}
		if testplan.DetectLanguage(cleaned) == testplan.LangRust {
			rustTestPaths = append(rustTestPaths, cleaned)
		} else {
			nonRustTestPaths = append(nonRustTestPaths, p)
		}
	}

	shared := testplan.PlanTests(root, nonRustTestPaths, testplan.Options{})
	plan := affectedTestPlan{
		GoModules:    make(map[string][]string),
		RustCrates:   make(map[string][]string),
		Groups:       slices.Clone(shared.Groups),
		Unsupported:  slices.Clone(shared.Unsupported),
		AllTestPaths: slices.Clone(shared.AllTestPaths),
	}
	for _, g := range shared.Groups {
		if g.Kind == testplan.LangGo {
			plan.GoModules[g.WorkDir] = slices.Clone(g.Targets)
		}
	}

	crates := unitSet{}
	alone := map[string]bool{}
	workspaces := map[string]*cargoWorkspace{}
	getWorkspace := func(dir string) *cargoWorkspace {
		w := workspaces[dir]
		if w == nil {
			w = readCargoWorkspace(root, dir)
			workspaces[dir] = w
		}
		return w
	}

	for _, file := range rustChanged {
		dir, ok := cargoWorkspaceOf(root, file)
		if !ok {
			plan.Unsupported = append(plan.Unsupported, file)
			continue
		}
		w := getWorkspace(dir)
		home, isCrate := crateOf(root, file)
		name := w.names[home]
		switch {
		case isCrate && name != "" && w.complete:
			crates.add(dir, w.dependents(name)...)
		case isCrate && w.excludes(home):
			alone[home] = true
		default:
			crates.all(dir)
		}
	}

	for _, file := range rustTestPaths {
		dir, ok := cargoWorkspaceOf(root, file)
		if !ok {
			plan.Unsupported = append(plan.Unsupported, file)
			continue
		}
		w := getWorkspace(dir)
		home, isCrate := crateOf(root, file)
		name := w.names[home]
		switch {
		case isCrate && name != "":
			crates.add(dir, name)
		case isCrate && w.excludes(home):
			alone[home] = true
		default: // including a crate its workspace does not name, which cargo may refuse to test
			plan.Unsupported = append(plan.Unsupported, file)
		}
	}

	for _, dir := range sortedNames(crates) {
		argv, targets := cargoTest(root, dir), sortedNames(crates[dir])
		if crates[dir] == nil {
			argv, targets = append(argv, "--workspace"), []string{"--workspace"}
		}
		for _, c := range sortedNames(crates[dir]) {
			argv = append(argv, "-p", c)
		}
		plan.RustCrates[dir] = slices.Clone(targets)
		plan.Groups = append(plan.Groups, testplan.Group{
			Kind:    testplan.LangRust,
			Runner:  testplan.RunnerCargo,
			WorkDir: dir,
			Targets: targets,
			Argv:    argv,
		})
	}
	for _, dir := range sortedNames(alone) {
		plan.RustCrates[dir] = []string{"."}
		plan.Groups = append(plan.Groups, testplan.Group{
			Kind:    testplan.LangRust,
			Runner:  testplan.RunnerCargo,
			WorkDir: dir,
			Targets: []string{"."},
			Argv:    cargoTest(root, dir),
		})
	}
	return plan
}

// parseCargoPackageName extracts [package].name from a Cargo.toml file,
// delegating to the shared DevCouncil dc/testplan implementation.
func parseCargoPackageName(tomlText string) string {
	return testplan.ParseCargoPackageName(tomlText)
}

// runPRVerificationChecks executes opt-in DevMap-selected affected tests and
// configured required repository checks inside OS-contained sandboxes, and
// records requested coverage and dcgrep availability checks. Unrun requested
// checks are always reported as not_run.
func (m *PRReviewModule) runPRVerificationChecks(
	ctx context.Context,
	root string,
	coverage PRReviewCoverage,
	blast *mapclient.Blast,
	slicesIn []PRDevMapSlice,
	params PRReviewParams,
	grepStatus, grepReason string,
	changed ...string,
) PRReviewVerification {
	execAllowed := m.Deps.AllowVerificationExec || m.Deps.RunVerificationCmd != nil
	runner, checkRunner := m.Deps.RunVerificationCmd, m.Deps.RunVerificationCmd
	if runner == nil {
		runner, checkRunner = defaultPRVerifyCmdRunnerForRoot(root), requiredCheckRunnerForRoot(root)
	}

	var checks []PRVerificationCheck

	// 1. Coverage check record: only raise verdict-affecting checks when
	// coverage was explicitly requested (CoveragePath != "") or measured.
	// When omitted, res.Coverage still reports Measured: false / not_run
	// without poisoning clean verdicts on optional-coverage runs.
	if strings.TrimSpace(params.CoveragePath) != "" || coverage.Measured {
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
	}

	// 2. Opt-in, default-off DevMap-selected affected tests.
	runAffected := params.RunAffectedTests != nil && *params.RunAffectedTests
	testPaths := collectAffectedTestPaths(blast, slicesIn)
	rustChanged := changedRustFiles(changed)
	if runAffected {
		if affectedTestsGateOn() && execAllowed && len(changed) > 0 {
			baseline := gitBaselineCheck(root, params.BaseSHA, params.HeadSHA, m.Deps.RunVerificationCmd)
			checks = append(checks, runAffectedTestsGate(ctx, root, changed, testPaths, false, runner, baseline)...)
		} else if len(testPaths) == 0 && len(rustChanged) == 0 {
			checks = append(checks, PRVerificationCheck{
				Name:   "affected_tests",
				Kind:   PRCheckKindAffectedTests,
				Status: PRCheckNotRun,
				Reason: affectedTestsZeroPathsReason(blast),
			})
		} else if !execAllowed {
			targets := testPaths
			if len(targets) == 0 {
				targets = rustChanged
			}
			checks = append(checks, PRVerificationCheck{
				Name:    "affected_tests",
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  "repository verification command execution is disabled by default; opt in via AllowVerificationExec",
				Targets: targets,
			})
		} else {
			checks = append(checks, runAffectedTestsInDirWithChanged(ctx, root, changed, testPaths, runner)...)
		}
	}

	// 3. Opt-in configured required repository checks (bounded by maxPRRequiredChecks).
	for i, rc := range params.RequiredChecks {
		if i >= maxPRRequiredChecks {
			checks = append(checks, PRVerificationCheck{
				Name:   "required_checks:cap",
				Kind:   PRCheckKindRequiredCheck,
				Status: PRCheckNotRun,
				Reason: fmt.Sprintf("required_checks count (%d) exceeds cap (%d)", len(params.RequiredChecks), maxPRRequiredChecks),
			})
			break
		}
		if !execAllowed {
			name := strings.TrimSpace(rc.Name)
			if name == "" {
				name = "required_check"
			}
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindRequiredCheck,
				Status:  PRCheckNotRun,
				Reason:  "repository verification command execution is disabled by default; opt in via AllowVerificationExec",
				Targets: rc.Command,
			})
			continue
		}
		checks = append(checks, runOneRequiredCheck(ctx, root, rc, checkRunner))
	}

	// 4. Record dcgrep tool unavailability when explicitly configured/expected
	// and unusable (never silently report passed).
	if grepStatus == PRCheckNotRun && (strings.TrimSpace(m.Deps.GrepBinary) != "" || m.Deps.GrepRefused != "" || strings.TrimSpace(os.Getenv("MANVI_GREP_BINARY")) != "") {
		checks = append(checks, PRVerificationCheck{
			Name:   "tool:dcgrep",
			Kind:   PRCheckKindTool,
			Status: PRCheckNotRun,
			Reason: grepReason,
		})
	}

	return PRReviewVerification{Checks: checks}
}

// affectedTestsZeroPathsReason returns a distinct, privacy-safe reason when
// run_affected_tests was requested and zero test paths were discovered.
func affectedTestsZeroPathsReason(blast *mapclient.Blast) string {
	if blast == nil {
		return "devmap blast unavailable; no affected test paths could be discovered"
	}
	if !blast.Complete || len(blast.Unavailable) > 0 || len(blast.Unattributed) > 0 {
		return fmt.Sprintf(
			"devmap blast incomplete (complete=%t, unavailable=%d, unattributed=%d); zero affected test paths discovered",
			blast.Complete, len(blast.Unavailable), len(blast.Unattributed),
		)
	}
	return "devmap blast complete; zero affected test paths discovered"
}

// autoFixTestsUnavailable says why no affected test can vouch for an auto-fix,
// or returns "" when testPaths can. Most blasts are incomplete, because the walk
// stops at its depth cap, so an incomplete one that names tests is enough. One
// that did not read the change is not, whatever tests the caller added.
func autoFixTestsUnavailable(blast *mapclient.Blast, testPaths []string) string {
	if blast != nil && slices.ContainsFunc(blast.Unavailable, func(u mapclient.BlastUnavailable) bool { return u.Kind == "change_unreadable" }) {
		return "no affected test can verify a fix: devmap could not read the change"
	}
	if len(testPaths) == 0 {
		return "no affected test can verify a fix: " + affectedTestsZeroPathsReason(blast)
	}
	return ""
}

func runAffectedTestsInDir(ctx context.Context, root string, testPaths []string, runner PRVerifyCmdRunner) []PRVerificationCheck {
	return runAffectedTestsInDirWithChanged(ctx, root, nil, testPaths, runner)
}

func runAffectedTestsInDirWithChanged(ctx context.Context, root string, changed, testPaths []string, runner PRVerifyCmdRunner) []PRVerificationCheck {
	var checks []PRVerificationCheck
	if len(testPaths) > maxPRAffectedTestPaths {
		checks = append(checks, PRVerificationCheck{
			Name:   "affected_tests:cap",
			Kind:   PRCheckKindAffectedTests,
			Status: PRCheckNotRun,
			Reason: fmt.Sprintf("affected test path count (%d) exceeds cap (%d)", len(testPaths), maxPRAffectedTestPaths),
		})
		testPaths = testPaths[:maxPRAffectedTestPaths]
	}

	plan := planAffectedTestsWithChanged(root, changed, testPaths)
	runsExecuted := 0

	for _, g := range plan.Groups {
		name := "affected_tests:" + g.Kind
		if g.WorkDir != "." && g.WorkDir != "" {
			name += ":" + g.WorkDir
		}
		if runsExecuted >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns),
				Targets: g.Targets,
			})
			continue
		}
		runsExecuted++
		workDir := filepath.Join(root, filepath.FromSlash(g.WorkDir))
		res := runner(ctx, workDir, g.Argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, g.Targets, res))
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
	trimmedWorkDir := strings.TrimSpace(rc.WorkDir)
	if trimmedWorkDir != "" && trimmedWorkDir != "." {
		if err := checkPRReviewRepoPath(trimmedWorkDir); err != nil {
			return PRVerificationCheck{
				Name:   name,
				Kind:   PRCheckKindRequiredCheck,
				Status: PRCheckNotRun,
				Reason: fmt.Sprintf("invalid required check work_dir %q: %v", rc.WorkDir, err),
			}
		}
		workDir = filepath.Join(root, filepath.FromSlash(trimmedWorkDir))
	}
	timeout := defaultPRVerifyCheckTimeout
	if rc.TimeoutSec > 0 {
		timeout = min(time.Duration(rc.TimeoutSec)*time.Second, maxPRVerifyCheckTimeout)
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

// formatAutoFixCheckError formats a failed or unrun verification check error
// for auto-fix results, retaining trailing failure lines so failing test names
// remain visible in SkippedReason.
func formatAutoFixCheckError(tc PRVerificationCheck) error {
	base := fmt.Sprintf("affected test check %s %s: %s", tc.Name, tc.Status, tc.Reason)
	if tc.Status == PRCheckFailed && strings.TrimSpace(tc.OutputExcerpt) != "" {
		return fmt.Errorf("%s\n%s", base, truncateReviewTail(tc.OutputExcerpt, 1024))
	}
	return errors.New(base)
}

// scrubPRVerification scrubs verification check outputs (including
// OutputExcerpt) fail-closed through the shared dc/redact structured scrubber.
func scrubPRVerification(ctx context.Context, v *PRReviewVerification, scrubber *dcredact.Scrubber) error {
	if v == nil || len(v.Checks) == 0 {
		return nil
	}
	return scrubber.ScrubStructured(ctx, v, dcredact.StructuredOptions{})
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
			fmt.Fprintf(b, "  output:\n```\n%s\n```\n", truncateReviewTail(c.OutputExcerpt, 1024))
		}
	}
}
