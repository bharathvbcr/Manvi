package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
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

// defaultPRVerifyCmdRunnerForRoot returns a PRVerifyCmdRunner that resolves
// argv[0] to an absolute path strictly outside root, wraps execution in Manvi's
// Tier 1 OS sandbox (read-only workspace, deny-all network egress, auto-discovered
// secret hides), strips credentials from the child environment, and bounds
// execution with a capped process-group timeout. Fails closed if containment is
// unavailable.
func defaultPRVerifyCmdRunnerForRoot(root string) PRVerifyCmdRunner {
	return func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult {
		if len(argv) == 0 {
			return PRVerifyCmdResult{ExitCode: -1, Err: errors.New("empty command")}
		}
		if timeout <= 0 {
			timeout = defaultPRVerifyCheckTimeout
		}
		if timeout > maxPRVerifyCheckTimeout {
			timeout = maxPRVerifyCheckTimeout
		}

		canonicalBin, binErr := resolveExternalVerifyBinary(root, argv[0])
		if binErr != nil {
			return PRVerifyCmdResult{ExitCode: -1, Err: binErr}
		}
		resolvedArgv := make([]string, len(argv))
		resolvedArgv[0] = canonicalBin
		copy(resolvedArgv[1:], argv[1:])

		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		egressPolicy := sandbox.EgressPolicy{
			Mode:       sandbox.EgressDenyAll,
			DenyRawIPs: true,
		}
		wsSpec := sandbox.WorkspaceSpec{
			WorktreeRoot:        root,
			ReadOnly:            true,
			AutoDiscoverSecrets: true,
			EgressMode:          sandbox.EgressDenyAll,
			EgressPolicy:        &egressPolicy,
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
		cmd.Env = sandbox.SanitizedSandboxEnv(prVerifyAllowlistedEnv())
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
	// Keep Python invocations compatible with the read-only OS sandbox by
	// suppressing __pycache__ writes inside the checkout.
	env = append(env, "PYTHONDONTWRITEBYTECODE=1")
	return env
}

// tsTestBucket groups DevMap-selected TypeScript/JavaScript test files under
// one package.json directory and its detected runner.
type tsTestBucket struct {
	Runner string   // "vitest", "jest", or "node"
	Files  []string // paths relative to package dir
}

// affectedTestPlan partitions DevMap-selected test paths by runner using
// dctestselect-compatible selection semantics.
//
// Drift guardrail: keep runner selection and command-flag rules aligned with
// DevCouncil/backend/go_orchestrator/cmd/dctestselect/selection.go:
//   - Go: nearest go.mod -> `go test -count=1 <pkgs...>`
//   - Rust: nearest Cargo.toml [package].name -> `cargo test --locked -p <crate>...`
//   - TypeScript/JS (.ts/.tsx/.mts/.cts/.js/.jsx/.mjs/.cjs, excluding .d.ts):
//     nearest package.json with runner priority vitest > jest > node --test:
//   - vitest: `npx --no-install vitest run <files...>`
//   - jest:   `npx --no-install jest --no-cache --runTestsByPath <files...>`
//   - node:   `node --test <files...>`
//   - Python (.py): nearest pyproject.toml or pytest.ini ->
//     `pytest -p no:cacheprovider <targets...>` with PYTHONDONTWRITEBYTECODE=1
//     (conftest.py maps to its containing directory).
//   - Swift (.swift): nearest Package.swift ->
//     `swift test --scratch-path <TMPDIR>/manvi-swift-scratch --filter <f1|f2>`
//     where Tests/<Target>/.../<Stem>.swift -> `<Target>.<Stem>` (else `<Stem>`).
//   - Any missing or unparseable manifest fails closed into Unsupported (not_run).
type affectedTestPlan struct {
	GoModules          map[string][]string      // moduleDir (rel to root) -> unique package dirs (e.g. "./pkg")
	RustCrates         map[string][]string      // workspaceDir (rel to root) -> unique crate names
	TypeScriptPackages map[string]*tsTestBucket // pkgDir (rel to root) -> runner + unique relative test files
	PythonRoots        map[string][]string      // rootDir (rel to root) -> unique relative test paths
	SwiftPackages      map[string][]string      // pkgDir (rel to root) -> unique swift test filters
	Unsupported        []string                 // test paths with no supported runner
	AllTestPaths       []string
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
		GoModules:          make(map[string][]string),
		RustCrates:         make(map[string][]string),
		TypeScriptPackages: make(map[string]*tsTestBucket),
		PythonRoots:        make(map[string][]string),
		SwiftPackages:      make(map[string][]string),
		AllTestPaths:       slices.Clone(testPaths),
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
		case isTypeScriptTestPath(rel):
			pkgDir, runner, relFile, ok := findTypeScriptPackageForTest(root, rel)
			if !ok {
				plan.Unsupported = append(plan.Unsupported, rel)
				continue
			}
			bucket := plan.TypeScriptPackages[pkgDir]
			if bucket == nil {
				bucket = &tsTestBucket{Runner: runner}
				plan.TypeScriptPackages[pkgDir] = bucket
			}
			if !slices.Contains(bucket.Files, relFile) {
				bucket.Files = append(bucket.Files, relFile)
			}
		case strings.HasSuffix(rel, ".py"):
			pyDir, target, ok := findPythonRootForTest(root, rel)
			if !ok {
				plan.Unsupported = append(plan.Unsupported, rel)
				continue
			}
			if !slices.Contains(plan.PythonRoots[pyDir], target) {
				plan.PythonRoots[pyDir] = append(plan.PythonRoots[pyDir], target)
			}
		case strings.HasSuffix(rel, ".swift"):
			pkgDir, filter, ok := findSwiftPackageForTest(root, rel)
			if !ok {
				plan.Unsupported = append(plan.Unsupported, rel)
				continue
			}
			if !slices.Contains(plan.SwiftPackages[pkgDir], filter) {
				plan.SwiftPackages[pkgDir] = append(plan.SwiftPackages[pkgDir], filter)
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
	for k := range plan.TypeScriptPackages {
		slices.Sort(plan.TypeScriptPackages[k].Files)
	}
	for k := range plan.PythonRoots {
		slices.Sort(plan.PythonRoots[k])
	}
	for k := range plan.SwiftPackages {
		slices.Sort(plan.SwiftPackages[k])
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

// parseCargoPackageName extracts [package].name from a Cargo.toml file,
// stripping inline TOML comments outside quotes.
func parseCargoPackageName(tomlText string) string {
	inPkg := false
	for _, rawLine := range strings.Split(tomlText, "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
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
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				return v[1 : len(v)-1]
			}
			return ""
		}
	}
	return ""
}

func stripTOMLComment(line string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && !escaped {
				escaped = true
				continue
			}
			if c == quote && !escaped {
				quote = 0
			}
			escaped = false
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return line[:i]
		}
	}
	return line
}

func isTypeScriptTestPath(rel string) bool {
	if strings.HasSuffix(rel, ".d.ts") || strings.HasSuffix(rel, ".d.mts") || strings.HasSuffix(rel, ".d.cts") {
		return false
	}
	for _, ext := range []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"} {
		if strings.HasSuffix(rel, ext) {
			return true
		}
	}
	return false
}

type packageJSONManifest struct {
	Name            string            `json:"name"`
	Scripts         map[string]string `json:"scripts"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
}

// detectTypeScriptRunner inspects a package.json document and returns one of
// "vitest", "jest", or "node". Malformed JSON returns an error so callers fail
// closed.
func detectTypeScriptRunner(pkgJSON []byte) (string, error) {
	var m packageJSONManifest
	if err := json.Unmarshal(pkgJSON, &m); err != nil {
		return "", err
	}
	testScript := m.Scripts["test"]
	if _, ok := m.DevDependencies["vitest"]; ok || m.Dependencies["vitest"] != "" || scriptContainsToken(testScript, "vitest") {
		return "vitest", nil
	}
	if _, ok := m.DevDependencies["jest"]; ok || m.Dependencies["jest"] != "" || scriptContainsToken(testScript, "jest") {
		return "jest", nil
	}
	if scriptUsesNodeTest(testScript) {
		return "node", nil
	}
	return "", nil
}

func scriptContainsToken(script, token string) bool {
	for _, field := range strings.Fields(script) {
		trimmed := strings.Trim(field, `"'`)
		if trimmed == token || strings.HasSuffix(trimmed, "/"+token) {
			return true
		}
	}
	return false
}

func scriptUsesNodeTest(script string) bool {
	fields := strings.Fields(script)
	hasNode := false
	hasTestFlag := false
	for _, field := range fields {
		trimmed := strings.Trim(field, `"'`)
		if trimmed == "node" || strings.HasSuffix(trimmed, "/node") {
			hasNode = true
		}
		if trimmed == "--test" {
			hasTestFlag = true
		}
	}
	return hasNode && hasTestFlag
}

// findTypeScriptPackageForTest walks upward from rel within root to find a
// package.json with a recognized test runner (vitest, jest, or node --test).
// An unparseable package.json fails closed immediately.
func findTypeScriptPackageForTest(root, rel string) (pkgDir, runner, relFile string, ok bool) {
	cur := filepath.ToSlash(filepath.Dir(rel))
	for {
		pkgPath := filepath.Join(root, filepath.FromSlash(cur), "package.json")
		data, err := os.ReadFile(pkgPath) //nolint:gosec // bounded to repo root
		if err == nil {
			detected, parseErr := detectTypeScriptRunner(data)
			if parseErr != nil {
				return "", "", "", false
			}
			if detected != "" {
				relPath, relErr := filepath.Rel(filepath.Join(root, filepath.FromSlash(cur)), filepath.Join(root, filepath.FromSlash(rel)))
				if relErr != nil {
					return "", "", "", false
				}
				return cur, detected, safeRelTestArg(filepath.ToSlash(relPath)), true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", "", false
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
	return "", "", "", false
}

// findPythonRootForTest walks upward from rel within root to find pyproject.toml
// or pytest.ini. Unparseable manifests fail closed.
func findPythonRootForTest(root, rel string) (rootDir, target string, ok bool) {
	cur := filepath.ToSlash(filepath.Dir(rel))
	for {
		dirAbs := filepath.Join(root, filepath.FromSlash(cur))
		if data, err := os.ReadFile(filepath.Join(dirAbs, "pyproject.toml")); err == nil { //nolint:gosec // bounded to repo root
			if !validateTOMLManifest(string(data)) {
				return "", "", false
			}
			return pythonTargetForRoot(root, cur, rel)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", false
		}
		if data, err := os.ReadFile(filepath.Join(dirAbs, "pytest.ini")); err == nil { //nolint:gosec // bounded to repo root
			if !validatePytestINI(string(data)) {
				return "", "", false
			}
			return pythonTargetForRoot(root, cur, rel)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", false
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

func pythonTargetForRoot(root, pyDir, rel string) (string, string, bool) {
	relPath, err := filepath.Rel(filepath.Join(root, filepath.FromSlash(pyDir)), filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", "", false
	}
	relPath = filepath.ToSlash(relPath)
	if strings.EqualFold(filepath.Base(relPath), "conftest.py") {
		dir := filepath.ToSlash(filepath.Dir(relPath))
		return pyDir, safeRelTestArg(dir), true
	}
	return pyDir, safeRelTestArg(relPath), true
}

func validateTOMLManifest(text string) bool {
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
		return false
	}
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return false
			}
			continue
		}
	}
	return true
}

func validatePytestINI(text string) bool {
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
		return false
	}
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && !strings.HasSuffix(line, "]") {
			return false
		}
	}
	return true
}

// findSwiftPackageForTest walks upward from rel within root to find Package.swift
// and derives a swift test --filter target from the test path.
func findSwiftPackageForTest(root, rel string) (pkgDir, filter string, ok bool) {
	cur := filepath.ToSlash(filepath.Dir(rel))
	for {
		manifestPath := filepath.Join(root, filepath.FromSlash(cur), "Package.swift")
		data, err := os.ReadFile(manifestPath) //nolint:gosec // bounded to repo root
		if err == nil {
			if !validateSwiftPackageManifest(string(data)) {
				return "", "", false
			}
			relPath, relErr := filepath.Rel(filepath.Join(root, filepath.FromSlash(cur)), filepath.Join(root, filepath.FromSlash(rel)))
			if relErr != nil {
				return "", "", false
			}
			f := swiftTestFilterForRel(filepath.ToSlash(relPath))
			if f == "" {
				return "", "", false
			}
			return cur, f, true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", false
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

func validateSwiftPackageManifest(text string) bool {
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
		return false
	}
	return strings.Contains(text, "Package(")
}

func swiftTestFilterForRel(relFile string) string {
	base := filepath.Base(relFile)
	stem := strings.TrimSuffix(base, ".swift")
	if stem == "" || strings.HasPrefix(stem, "-") {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(relFile), "/")
	if len(parts) >= 3 && parts[0] == "Tests" && parts[1] != "" && !strings.HasPrefix(parts[1], "-") {
		return parts[1] + "." + stem
	}
	return stem
}

func safeRelTestArg(rel string) string {
	if strings.HasPrefix(rel, "-") {
		return "./" + rel
	}
	return rel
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
) PRReviewVerification {
	execAllowed := m.Deps.AllowVerificationExec || m.Deps.RunVerificationCmd != nil
	runner := m.Deps.RunVerificationCmd
	if runner == nil {
		runner = defaultPRVerifyCmdRunnerForRoot(root)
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
	if runAffected {
		if len(testPaths) == 0 {
			checks = append(checks, PRVerificationCheck{
				Name:   "affected_tests",
				Kind:   PRCheckKindAffectedTests,
				Status: PRCheckNotRun,
				Reason: affectedTestsZeroPathsReason(blast),
			})
		} else if !execAllowed {
			checks = append(checks, PRVerificationCheck{
				Name:    "affected_tests",
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  "repository verification command execution is disabled by default; opt in via AllowVerificationExec",
				Targets: testPaths,
			})
		} else {
			checks = append(checks, runAffectedTestsInDir(ctx, root, testPaths, runner)...)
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

func runAffectedTestsInDir(ctx context.Context, root string, testPaths []string, runner PRVerifyCmdRunner) []PRVerificationCheck {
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

	plan := planAffectedTests(root, testPaths)
	runsExecuted := 0

	goModDirs := make([]string, 0, len(plan.GoModules))
	for d := range plan.GoModules {
		goModDirs = append(goModDirs, d)
	}
	slices.Sort(goModDirs)
	for _, modDir := range goModDirs {
		pkgs := plan.GoModules[modDir]
		name := "affected_tests:go"
		if modDir != "." && modDir != "" {
			name += ":" + modDir
		}
		if runsExecuted >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns),
				Targets: pkgs,
			})
			continue
		}
		runsExecuted++
		workDir := filepath.Join(root, filepath.FromSlash(modDir))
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
		name := "affected_tests:rust"
		if wsDir != "." && wsDir != "" {
			name += ":" + wsDir
		}
		if runsExecuted >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns),
				Targets: crates,
			})
			continue
		}
		runsExecuted++
		workDir := filepath.Join(root, filepath.FromSlash(wsDir))
		argv := []string{"cargo", "test", "--locked"}
		for _, c := range crates {
			argv = append(argv, "-p", c)
		}
		res := runner(ctx, workDir, argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, crates, res))
	}

	tsDirs := make([]string, 0, len(plan.TypeScriptPackages))
	for d := range plan.TypeScriptPackages {
		tsDirs = append(tsDirs, d)
	}
	slices.Sort(tsDirs)
	for _, pkgDir := range tsDirs {
		bucket := plan.TypeScriptPackages[pkgDir]
		name := "affected_tests:typescript"
		if pkgDir != "." && pkgDir != "" {
			name += ":" + pkgDir
		}
		if runsExecuted >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns),
				Targets: bucket.Files,
			})
			continue
		}
		var argv []string
		switch bucket.Runner {
		case "vitest":
			argv = append([]string{"npx", "--no-install", "vitest", "run"}, bucket.Files...)
		case "jest":
			argv = append([]string{"npx", "--no-install", "jest", "--no-cache", "--runTestsByPath"}, bucket.Files...)
		case "node":
			argv = append([]string{"node", "--test"}, bucket.Files...)
		default:
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("unsupported TypeScript test runner %q", bucket.Runner),
				Targets: bucket.Files,
			})
			continue
		}
		runsExecuted++
		workDir := filepath.Join(root, filepath.FromSlash(pkgDir))
		res := runner(ctx, workDir, argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, bucket.Files, res))
	}

	pyDirs := make([]string, 0, len(plan.PythonRoots))
	for d := range plan.PythonRoots {
		pyDirs = append(pyDirs, d)
	}
	slices.Sort(pyDirs)
	for _, pyDir := range pyDirs {
		targets := plan.PythonRoots[pyDir]
		name := "affected_tests:python"
		if pyDir != "." && pyDir != "" {
			name += ":" + pyDir
		}
		if runsExecuted >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns),
				Targets: targets,
			})
			continue
		}
		runsExecuted++
		workDir := filepath.Join(root, filepath.FromSlash(pyDir))
		argv := append([]string{"pytest", "-p", "no:cacheprovider"}, targets...)
		res := runner(ctx, workDir, argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, targets, res))
	}

	swiftDirs := make([]string, 0, len(plan.SwiftPackages))
	for d := range plan.SwiftPackages {
		swiftDirs = append(swiftDirs, d)
	}
	slices.Sort(swiftDirs)
	for _, pkgDir := range swiftDirs {
		filters := plan.SwiftPackages[pkgDir]
		name := "affected_tests:swift"
		if pkgDir != "." && pkgDir != "" {
			name += ":" + pkgDir
		}
		if runsExecuted >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{
				Name:    name,
				Kind:    PRCheckKindAffectedTests,
				Status:  PRCheckNotRun,
				Reason:  fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns),
				Targets: filters,
			})
			continue
		}
		runsExecuted++
		workDir := filepath.Join(root, filepath.FromSlash(pkgDir))
		scratchPath := filepath.Join(os.TempDir(), "manvi-swift-scratch")
		argv := []string{"swift", "test", "--scratch-path", scratchPath, "--filter", strings.Join(filters, "|")}
		res := runner(ctx, workDir, argv, defaultPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, filters, res))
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
			fmt.Fprintf(b, "  output:\n```\n%s\n```\n", truncateReviewText(c.OutputExcerpt, 1024))
		}
	}
}
