package devcouncil

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// These tests drive the lease-free check against a real repository, because the
// two things most likely to be wrong about it are what it refuses to look at
// and what it says when it could not look at anything.

// The fixture is the package's own: a real git repository, a real store and
// the real verifier binary. Standing up a second one here would have been a
// second answer to "what does a configured registry look like", and the first
// thing to drift.

// writeRepoFile puts a file in the fixture's repository.
func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withoutVerifier detaches the content gates, so a test can assert what the
// report says when they could not run.
func withoutVerifier(f *fixture) *fixture {
	f.reg.deps.VerifierBinary = ""
	return f
}

// An unmeasured diff is reported and does not block. The task-report verifier
// already holds that, and this is the board path that used to demote the same
// note into a degraded verdict.
func TestVerifyPathsUnmeasuredCoverageIsReportedAndDoesNotBlock(t *testing.T) {
	f := newFixture(t)
	f.reg.deps.CoverageFile = ""
	writeRepoFile(t, f.root, "a.go", "package a\n\nfunc A() {}\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"}, "", Baseline{})
	if got.Verdict != VerdictPassed {
		t.Fatalf("verdict = %q, want passed; unmeasured coverage is reported and does not block\ndegraded: %v\nfindings: %v",
			got.Verdict, got.Degraded, got.Findings)
	}
	if !got.Passed() {
		t.Fatal("Passed() is false for a passed verdict")
	}
	if !strings.Contains(strings.Join(got.Degraded, "\n"), "no coverage file was supplied") {
		t.Fatalf("the coverage note was dropped: %v", got.Degraded)
	}
}

// The headline property: with no verifier binary configured, the content gates
// did not run, and a report that says "passed" would be claiming they did.
func TestVerifyPathsWithoutTheVerifierIsDegradedNotPassed(t *testing.T) {
	f := withoutVerifier(newFixture(t))
	writeRepoFile(t, f.root, "a.go", "package a\n\nfunc A() {}\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"}, "", Baseline{})
	if got.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded — the gates did not run", got.Verdict)
	}
	if got.Passed() {
		t.Fatal("a degraded report reported itself as passed")
	}
	if len(got.Degraded) == 0 {
		t.Fatal("a degraded verdict named nothing that failed to run")
	}
}

// A verifier that is configured and cannot answer — missing on disk, timed out,
// refusing the input — is the environment's failure, not a defect in the
// change. It must read as degraded (nothing was checked), never as a finding:
// a finding sends the model back to repair something it cannot repair, and
// exits as "the code is wrong".
func TestVerifyPathsWithAConfiguredButBrokenVerifierIsDegradedNotFailed(t *testing.T) {
	f := newFixture(t)
	f.reg.deps.VerifierBinary = filepath.Join(t.TempDir(), "no-such-verifier")
	writeRepoFile(t, f.root, "a.go", "package a\n\nfunc A() {}\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"}, "", Baseline{})
	if got.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded; findings: %v degraded: %v", got.Verdict, got.Findings, got.Degraded)
	}
	if len(got.Findings) != 0 {
		t.Fatalf("an unreachable verifier produced findings against the change: %v", got.Findings)
	}
	if !strings.Contains(strings.Join(got.Degraded, "\n"), "did not run") {
		t.Fatalf("the degradation does not say the gates did not run: %v", got.Degraded)
	}
}

// Harness bookkeeping is excluded, and the exclusion is stated. A short
// examined list that does not say why is indistinguishable from a quiet turn.
func TestVerifyPathsExcludesHarnessStateAndSaysSo(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".devcouncil/artifacts/plan.md", "# plan\n")
	writeRepoFile(t, f.root, "a.go", "package a\n")

	got := f.reg.VerifyPaths(context.Background(),
		[]string{".devcouncil/artifacts/plan.md", "a.go"}, "", Baseline{})
	if len(got.Examined) != 1 || got.Examined[0] != "a.go" {
		t.Fatalf("examined = %v, want only the repository source", got.Examined)
	}
	var named bool
	for _, s := range got.Skipped {
		if strings.Contains(s, ".devcouncil/artifacts/plan.md") {
			named = true
		}
	}
	if !named {
		t.Fatalf("the exclusion was silent: %v", got.Skipped)
	}
}

// The exclusion is by path component, not by string prefix. A file whose name
// merely starts with the same letters is ordinary source, and a filter that
// dropped it would quietly stop verifying real code.
func TestVerifyPathsDoesNotExcludeNeighboursOfTheHarnessDirectory(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".devcouncilish/a.go", "package a\n")

	got := f.reg.VerifyPaths(context.Background(), []string{".devcouncilish/a.go"}, "", Baseline{})
	if len(got.Examined) != 1 {
		t.Fatalf("examined = %v, want the neighbouring file to be checked", got.Examined)
	}
}

// A path list longer than the cap is truncated, and the truncation is reported
// per dropped path rather than left for the reader to infer from a count.
func TestVerifyPathsCapsThePathListAudibly(t *testing.T) {
	f := newFixture(t)
	var paths []string
	for i := range maxVerifiedPaths + 10 {
		rel := fmt.Sprintf("f%03d.go", i)
		writeRepoFile(t, f.root, rel, "package a\n")
		paths = append(paths, rel)
	}

	got := f.reg.VerifyPaths(context.Background(), paths, "", Baseline{})
	if len(got.Examined) != maxVerifiedPaths {
		t.Fatalf("examined %d paths, want the cap of %d", len(got.Examined), maxVerifiedPaths)
	}
	if len(got.Omitted) != 10 {
		t.Fatalf("omitted = %d, want the 10 paths over the cap named", len(got.Omitted))
	}
	// Named *and* counted against the verdict. Naming them in a field nothing
	// reads is how 128 examined paths out of 200 came back "passed".
	if got.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded: %d paths were never examined",
			got.Verdict, len(got.Omitted))
	}
}

// Handlers reported a change and git sees none. Not a pass: the gates read the
// diff, and an empty diff gives them nothing to judge.
func TestVerifyPathsTreatsAnEmptyDiffAsDegraded(t *testing.T) {
	f := newFixture(t)

	got := f.reg.VerifyPaths(context.Background(), []string{"seed.txt"}, "", Baseline{})
	if got.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded for an unchanged file", got.Verdict)
	}
}

// A path that shares a name with a git revision must be read as a path. Without
// the `--` separator git resolves it as a revision and the diff describes
// something else entirely.
func TestVerifyPathsIsNotConfusedByAPathThatLooksLikeARevision(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "HEAD", "not a revision\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"HEAD"}, "", Baseline{})
	// The verdict is degraded either way here (no verifier binary), so the
	// assertion is that the call completed against the path rather than
	// erroring out or reporting on the whole tree.
	if len(got.Examined) != 1 || got.Examined[0] != "HEAD" {
		t.Fatalf("examined = %v, want the file named HEAD", got.Examined)
	}
	for _, d := range got.Degraded {
		if strings.Contains(d, "could not be produced") {
			t.Fatalf("the scoped diff failed on a path that looks like a revision: %v", got.Degraded)
		}
	}
}

// The operator's command is the project's own definition of working, and a
// non-zero exit is a failure with the output attached.
func TestVerifyPathsFailsOnANonZeroVerificationCommand(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "a.go", "package a\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"},
		"echo 'build failed: undefined x' >&2; exit 2", Baseline{})
	if got.Verdict != VerdictFailed {
		t.Fatalf("verdict = %q, want failed", got.Verdict)
	}
	joined := strings.Join(got.Findings, "\n")
	if !strings.Contains(joined, "undefined x") {
		t.Fatalf("the command's output did not reach the findings: %v", got.Findings)
	}
}

// A command that cannot start is not the same fact as a build that is broken,
// and folding them teaches an operator to ignore the one that matters.
func TestVerifyPathsDegradesWhenTheCommandCannotRun(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "a.go", "package a\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"},
		"this-command-does-not-exist-anywhere", Baseline{})
	// `sh -c` reports a missing command as exit 127, which is a failure of the
	// command rather than of starting the shell — so this is a failed verdict
	// carrying the shell's own explanation, not a silent pass.
	if got.Verdict == VerdictPassed {
		t.Fatalf("a command that does not exist produced a pass: %+v", got)
	}
}

// A command that never finishes must not hang the turn, and what it proves is
// nothing.
func TestVerifyPathsBoundsTheVerificationCommand(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "a.go", "package a\n")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the same path a turn's cancellation takes
	got := f.reg.VerifyPaths(ctx, []string{"a.go"}, "sleep 60", Baseline{})
	if got.Verdict == VerdictPassed {
		t.Fatalf("a command that never completed produced a pass: %+v", got)
	}
}

// Every changed path filtered away is not a pass either: the turn reported
// changes and nothing here is evidence about any of them.
func TestVerifyPathsDegradesWhenEverythingWasFiltered(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".devcouncil/artifacts/plan.md", "# plan\n")

	got := f.reg.VerifyPaths(context.Background(), []string{".devcouncil/artifacts/plan.md"}, "", Baseline{})
	if got.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded", got.Verdict)
	}
}

// ExistingPaths has to tell a deleted file from an unreadable one: folding them
// drops a file silently out of every check downstream.
func TestExistingPathsSeparatesMissingFromUnreadable(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "there.go", "package a\n")

	present, missing := f.reg.ExistingPaths([]string{"there.go", "gone.go", "there.go"})
	if len(present) != 1 || present[0] != "there.go" {
		t.Fatalf("present = %v, want the one existing path, de-duplicated", present)
	}
	if len(missing) != 1 || missing[0] != "gone.go" {
		t.Fatalf("missing = %v, want the deleted path", missing)
	}
}

// Output handed to a model is bounded, cut on rune boundaries, and says that it
// was cut. A silently shortened build log reads as a complete one.
func TestTruncateOutputIsBoundedAndRuneSafe(t *testing.T) {
	long := strings.Repeat("日本語エラー", maxVerifyCommandOutputRunes)
	got := truncateOutput(long)
	if len([]rune(got)) > maxVerifyCommandOutputRunes+64 {
		t.Fatalf("truncated output is %d runes, past the cap", len([]rune(got)))
	}
	if !strings.Contains(got, "omitted") {
		t.Fatal("a shortened output did not say it was shortened")
	}
	if strings.ContainsRune(got, '�') {
		t.Fatal("truncation cut a rune in half")
	}
	// The tail is kept as well as the head: a compiler prints its summary last.
	if !strings.HasSuffix(got, "エラー") {
		t.Fatalf("the tail of the output was discarded: %q", got[len(got)-40:])
	}
}

func TestTruncateOutputLeavesShortOutputAlone(t *testing.T) {
	if got := truncateOutput("all good"); got != "all good" {
		t.Fatalf("truncateOutput mangled short output: %q", got)
	}
}

// A file the turn created is untracked, and `git diff HEAD` says nothing about
// an untracked file. This is the most ordinary thing an agent does, and before
// the untracked pass existed it produced an empty diff — so the gates read
// nothing, every new file came back unverified, and the report looked exactly
// like a check that had run.
func TestVerifyPathsSeesANewlyCreatedFile(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "brand_new.go", "package a\n\nfunc New() int { return 1 }\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"brand_new.go"}, "", Baseline{})
	for _, d := range got.Degraded {
		if strings.Contains(d, "empty diff") {
			t.Fatalf("a newly created file produced an empty diff: %+v", got)
		}
	}
}

// The untracked pass must stay scoped to this turn's paths. An operator's own
// new files are none of the check's business, and rendering them would put work
// the turn did not do in front of the gates — and blame the turn for it.
func TestVerifyPathsIgnoresUnrelatedUntrackedFiles(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "mine.go", "package a\n\nfunc Mine() {}\n")
	writeRepoFile(t, f.root, "operator_wip.go", "package a\n\nfunc WIP() {}\n")

	got := f.reg.VerifyPaths(context.Background(), []string{"mine.go"}, "", Baseline{})
	if len(got.Examined) != 1 || got.Examined[0] != "mine.go" {
		t.Fatalf("examined = %v, want only this turn's file", got.Examined)
	}
	for _, finding := range got.Findings {
		if strings.Contains(finding, "operator_wip.go") {
			t.Fatalf("the check reported on a file the turn never touched: %v", got.Findings)
		}
	}
}

// A failure must never be downgraded to a degradation on the way out. The two
// mean opposite things to an operator: one says the work is wrong, the other
// says nobody looked.
func TestVerifyPathsNeverDowngradesAFailure(t *testing.T) {
	f := withoutVerifier(newFixture(t))
	writeRepoFile(t, f.root, "a.go", "package a\n")

	// The command fails; the content gates cannot run. Both are true, and the
	// verdict has to be the one that says the work is broken.
	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"}, "exit 1", Baseline{})
	if got.Verdict != VerdictFailed {
		t.Fatalf("verdict = %q, want failed — a degradation erased a real failure", got.Verdict)
	}
	if len(got.Degraded) == 0 {
		t.Fatal("the failure swallowed the degradation; both are facts about this turn")
	}
}

// The path set the check is handed comes from tool handlers, which are driven
// by a model, which is driven by whatever it read. So the set is untrusted
// input and these are the shapes that would hurt.

// A traversal must never reach the check. The gate refuses these on the write
// path, but the check has to hold on its own: a path outside the repository is
// not in a repository diff, and handing it to git would either error or,
// worse, resolve somewhere.
func TestVerifyPathsRefusesTraversalAndAbsolutePaths(t *testing.T) {
	f := newFixture(t)
	hostile := []string{
		"../../../etc/passwd",
		"/etc/passwd",
		"a/../../outside.go",
		"..",
	}
	got := f.reg.VerifyPaths(context.Background(), hostile, "", Baseline{})
	for _, e := range got.Examined {
		for _, h := range hostile {
			if e == h {
				t.Fatalf("the check examined %q, which is outside the repository", e)
			}
		}
		if strings.HasPrefix(e, "..") || strings.HasPrefix(e, "/") {
			t.Fatalf("the check examined %q", e)
		}
	}
	if got.Verdict == VerdictPassed {
		t.Fatalf("a set of unusable paths produced a pass: %+v", got)
	}
	if len(got.Omitted) == 0 {
		t.Fatal("paths were dropped without a word")
	}
}

// A path carrying a newline would split a diff header if it were ever rendered
// into one. It must be handled as a path, not as two.
func TestVerifyPathsHandlesHostileFilenames(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{
		"weird name with spaces.go",
		"unicode_日本語.go",
		"dash-leading.go",
		"--not-a-flag.go",
	} {
		writeRepoFile(t, f.root, name, "package a\n")
	}
	got := f.reg.VerifyPaths(context.Background(), []string{
		"weird name with spaces.go", "unicode_日本語.go", "dash-leading.go", "--not-a-flag.go",
	}, "", Baseline{})
	// The assertion is that the call completed and attributed each path to
	// itself rather than erroring or reporting on the tree.
	if len(got.Examined) != 4 {
		t.Fatalf("examined = %v, want all four", got.Examined)
	}
	for _, d := range got.Degraded {
		if strings.Contains(d, "could not be produced") {
			t.Fatalf("a hostile filename broke the diff: %v", got.Degraded)
		}
	}
}

// Duplicates in the input are one file to check, and must not consume the cap.
func TestVerifyPathsDeduplicatesItsInput(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, "one.go", "package a\n")

	paths := make([]string, 0, 50)
	for range 50 {
		paths = append(paths, "one.go")
	}
	got := f.reg.VerifyPaths(context.Background(), paths, "", Baseline{})
	if len(got.Examined) != 1 {
		t.Fatalf("examined = %v, want one entry for one file", got.Examined)
	}
}

// The empty set is not a pass. A caller that lost its path list must not be
// told everything is fine.
func TestVerifyPathsOnNothingIsNotAPass(t *testing.T) {
	f := newFixture(t)
	got := f.reg.VerifyPaths(context.Background(), nil, "", Baseline{})
	if got.Verdict == VerdictPassed {
		t.Fatalf("verifying nothing produced a pass: %+v", got)
	}
}

// A verification command must not be able to hold a turn open indefinitely.
// The bound is the harness's, not the command's.
func TestVerifyCommandTimeoutIsBounded(t *testing.T) {
	if verifyCommandTimeout <= 0 {
		t.Fatal("the verification command has no timeout, so a hanging check hangs the turn")
	}
	if verifyCommandTimeout > 10*time.Minute {
		t.Fatalf("the verification command may run for %s at the end of every mutating turn",
			verifyCommandTimeout)
	}
}

func TestRunVerifyCommandDegradesCleanlyWhenContainmentUnavailable(t *testing.T) {
	old := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = old })
	workspaceWrapCommand = func(context.Context, sandbox.WorkspaceSpec, []string) (*sandbox.WrappedCommand, error) {
		return nil, errors.New("sandbox: /usr/bin/bwrap is missing")
	}

	f := newFixture(t)
	f.reg.deps.ExecContainment = ContainmentWorkspace
	writeRepoFile(t, f.root, "a.go", "package a\n")
	marker := filepath.Join(f.root, "should-not-exist.txt")

	got := f.reg.VerifyPaths(context.Background(), []string{"a.go"},
		"echo ran > "+marker+"; exit 0", Baseline{})
	if got.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded; findings=%v degraded=%v", got.Verdict, got.Findings, got.Degraded)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verify command executed despite containment failure (stat err: %v)", err)
	}
	joined := strings.Join(got.Degraded, "\n")
	if !strings.Contains(joined, "workspace containment") || !strings.Contains(joined, "not run") {
		t.Fatalf("expected containment error in report.Degraded, got: %v", got.Degraded)
	}
}

func TestRunVerifyCommandRoutesThroughContainedShellArgvWithAllowlist(t *testing.T) {
	old := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = old })
	var captured sandbox.WorkspaceSpec
	workspaceWrapCommand = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		captured = spec
		// Return argv as-is to verify routing and secret filtering without requiring
		// host bwrap/sandbox-exec in restricted environments.
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}

	f := newFixture(t)
	realRoot, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, f.root, "a.go", "package a\n")
	writeRepoFile(t, f.root, ".env", "SECRET="+fakeToken+"\n")
	writeRepoFile(t, f.root, "testdata/.env", "FIXTURE=ok\n")
	f.reg.deps.ExecContainment = ContainmentWorkspace
	f.reg.deps.ExecContainmentAllowPaths = []string{"testdata/.env"}

	report := PathReport{Verdict: VerdictPassed}
	f.reg.runVerifyCommand(context.Background(), "cat testdata/.env >/dev/null", &report)
	if report.Verdict != VerdictPassed {
		t.Fatalf("verdict = %q, want passed; degraded=%v findings=%v", report.Verdict, report.Degraded, report.Findings)
	}
	wantSecrets := []string{filepath.Join(realRoot, ".env"), filepath.Join(realRoot, ".git", "config")}
	gotSecrets := slices.Sorted(slices.Values(captured.RepoSecretFiles))
	if !slices.Equal(gotSecrets, wantSecrets) {
		t.Fatalf("captured.RepoSecretFiles = %v, want %v (allowlisted testdata/.env excluded)", gotSecrets, wantSecrets)
	}

	// Out-of-root allowlist entry must degrade and not execute the command.
	f.reg.deps.ExecContainmentAllowPaths = []string{"../outside/.env"}
	marker := filepath.Join(f.root, "escape-ran.txt")
	badReport := PathReport{Verdict: VerdictPassed}
	f.reg.runVerifyCommand(context.Background(), "echo ran > "+marker, &badReport)
	if badReport.Verdict != VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded for invalid allowlist", badReport.Verdict)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verify command ran despite invalid allowlist (stat err: %v)", err)
	}
}

func startVerifyStubBroker(t *testing.T, handler func(macLeaseRequest) macLeaseResponse) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "manvi-verify-broker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "lease.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req macLeaseRequest
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				resp := handler(req)
				out, _ := json.Marshal(resp)
				_, _ = c.Write(append(out, '\n'))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return sock
}

func TestVerifyPathsOffloadsHeavyAndSplitUnderBlockedBroker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket and shell script stubs require unix")
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "")
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	t.Run("heavy_command_offloads_pass_and_fail_despite_refusing_broker", func(t *testing.T) {
		root := t.TempDir()
		logFile := filepath.Join(t.TempDir(), "forge-route.log")
		passBin := filepath.Join(t.TempDir(), "forge-route-pass")
		if err := writeForegroundForgeRoute(passBin, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\necho offloaded-ok\nexit 0\n", logFile))); err != nil {
			t.Fatal(err)
		}
		failBin := filepath.Join(t.TempDir(), "forge-route-fail")
		if err := writeForegroundForgeRoute(failBin, []byte("#!/bin/sh\necho offloaded-test-failure\nexit 7\n")); err != nil {
			t.Fatal(err)
		}

		var (
			mu            sync.Mutex
			brokerAcqSeen int
		)
		sock := startVerifyStubBroker(t, func(req macLeaseRequest) macLeaseResponse {
			mu.Lock()
			defer mu.Unlock()
			if req.Op == "acquire" {
				brokerAcqSeen++
				return macLeaseResponse{V: 1, OK: false, Code: 75, Error: "severe pressure: 0 slots available"}
			}
			return macLeaseResponse{V: 1, OK: true}
		})

		regPass := &Registry{deps: Deps{
			Root:            root,
			ForgeRouteBin:   passBin,
			LeaseBrokerSock: sock,
			ExecContainment: ContainmentOff,
		}}
		gotPass := regPass.VerifyPaths(context.Background(), nil, "go test ./...", Baseline{})
		if gotPass.Verdict != VerdictPassed {
			t.Fatalf("heavy offload pass verdict = %q, want passed; degraded=%v findings=%v", gotPass.Verdict, gotPass.Degraded, gotPass.Findings)
		}
		logged, err := os.ReadFile(logFile) //nolint:gosec // test reads temp log file created by t.TempDir()
		if err != nil || !strings.Contains(string(logged), "go test ./...") {
			t.Fatalf("expected forge-route stub to receive 'go test ./...', got %q (err=%v)", string(logged), err)
		}

		regFail := &Registry{deps: Deps{
			Root:            root,
			ForgeRouteBin:   failBin,
			LeaseBrokerSock: sock,
			ExecContainment: ContainmentOff,
		}}
		gotFail := regFail.VerifyPaths(context.Background(), nil, "go test ./...", Baseline{})
		if gotFail.Verdict != VerdictFailed {
			t.Fatalf("heavy offload fail verdict = %q, want failed; degraded=%v findings=%v", gotFail.Verdict, gotFail.Degraded, gotFail.Findings)
		}
		if gotFail.GateFindings["verify_command"] != 1 {
			t.Fatalf("GateFindings[verify_command] = %d, want 1", gotFail.GateFindings["verify_command"])
		}
		if !strings.Contains(strings.Join(gotFail.Findings, "\n"), "offloaded-test-failure") {
			t.Fatalf("expected offloaded failure output in Findings, got %v", gotFail.Findings)
		}

		mu.Lock()
		defer mu.Unlock()
		if brokerAcqSeen != 0 {
			t.Fatalf("expected 0 broker acquire calls when heavy command offloaded, got %d", brokerAcqSeen)
		}
	})

	t.Run("route_split_offloads_heavy_phase_and_runs_local_phase", func(t *testing.T) {
		root := t.TempDir()
		passBin := filepath.Join(t.TempDir(), "forge-route-split-pass")
		if err := writeForegroundForgeRoute(passBin, []byte("#!/bin/sh\necho forge-phase-ok\nexit 0\n")); err != nil {
			t.Fatal(err)
		}
		failBin := filepath.Join(t.TempDir(), "forge-route-split-fail")
		if err := writeForegroundForgeRoute(failBin, []byte("#!/bin/sh\necho forge-phase-failed\nexit 9\n")); err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			heavySeen int
			lightReqs []macLeaseRequest
		)
		// Simulate Severe/heavy-blocked broker that refuses heavy leases while
		// still allowing the light local tail phase.
		sock := startVerifyStubBroker(t, func(req macLeaseRequest) macLeaseResponse {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "acquire":
				if req.Class == "heavy" {
					heavySeen++
					return macLeaseResponse{V: 1, OK: false, Code: 75, Error: "severe pressure: 0 heavy slots"}
				}
				lightReqs = append(lightReqs, req)
				return macLeaseResponse{V: 1, OK: true, Lease: &macLeaseGrant{ID: "lease-light-1", Class: req.Class}}
			case "release":
				return macLeaseResponse{V: 1, OK: true, Released: true}
			default:
				return macLeaseResponse{V: 1, OK: true}
			}
		})

		localMarker := filepath.Join(root, "split-local-ran.txt")
		regPass := &Registry{deps: Deps{
			Root:            root,
			ForgeRouteBin:   passBin,
			LeaseBrokerSock: sock,
			ExecContainment: ContainmentOff,
		}}
		gotPass := regPass.VerifyPaths(context.Background(), nil, fmt.Sprintf("cargo test --workspace && echo ok > %s", localMarker), Baseline{})
		if gotPass.Verdict != VerdictPassed {
			t.Fatalf("RouteSplit pass verdict = %q, want passed; degraded=%v findings=%v", gotPass.Verdict, gotPass.Degraded, gotPass.Findings)
		}
		if _, err := os.Stat(localMarker); err != nil {
			t.Fatalf("expected local tail phase to run after offloaded forge phase: %v", err)
		}

		// When the offloaded forge phase fails, && short-circuits and never hits the broker.
		shortMarker := filepath.Join(root, "should-not-run.txt")
		regFail := &Registry{deps: Deps{
			Root:            root,
			ForgeRouteBin:   failBin,
			LeaseBrokerSock: sock,
			ExecContainment: ContainmentOff,
		}}
		gotFail := regFail.VerifyPaths(context.Background(), nil, fmt.Sprintf("cargo test --workspace && echo no > %s", shortMarker), Baseline{})
		if gotFail.Verdict != VerdictFailed {
			t.Fatalf("RouteSplit fail verdict = %q, want failed; degraded=%v findings=%v", gotFail.Verdict, gotFail.Degraded, gotFail.Findings)
		}
		if _, err := os.Stat(shortMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("local tail phase ran despite failed forge phase (stat err=%v)", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if heavySeen != 0 {
			t.Fatalf("expected 0 heavy broker acquires for RouteSplit command, got %d", heavySeen)
		}
		if len(lightReqs) != 1 || lightReqs[0].Priority != "gate" || lightReqs[0].Holder != "manvi:verify" {
			t.Fatalf("expected 1 light gate lease for manvi:verify, got %+v", lightReqs)
		}
	})
}

func TestVerifyPathsExit78FallbackToLocalGateLeaseAndInvalidTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket and shell script stubs require unix")
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	t.Run("exit_78_falls_back_to_local_gate_lease_inside_containedShellArgv", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "")

		oldWrap := workspaceWrapCommand
		t.Cleanup(func() { workspaceWrapCommand = oldWrap })
		var wrappedCalls int
		workspaceWrapCommand = func(_ context.Context, _ sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
			wrappedCalls++
			return &sandbox.WrappedCommand{Argv: argv}, nil
		}

		root := t.TempDir()
		fallbackBin := filepath.Join(t.TempDir(), "forge-route-78")
		if err := writeForegroundForgeRoute(fallbackBin, []byte("#!/bin/sh\necho calm mac\nexit 78\n")); err != nil {
			t.Fatal(err)
		}

		var (
			mu          sync.Mutex
			acquiredReq macLeaseRequest
			released    bool
		)
		sock := startVerifyStubBroker(t, func(req macLeaseRequest) macLeaseResponse {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "acquire":
				acquiredReq = req
				return macLeaseResponse{V: 1, OK: true, Lease: &macLeaseGrant{ID: "lease-fb-1", Class: req.Class}}
			case "release":
				released = true
				return macLeaseResponse{V: 1, OK: true, Released: true}
			default:
				return macLeaseResponse{V: 1, OK: true}
			}
		})

		// Use a command classified as heavy/offloadable that succeeds locally (verify.sh).
		verifyScript := filepath.Join(root, "verify.sh")
		if err := execfiletest.WriteFile(verifyScript, []byte("#!/bin/sh\nexit 0\n")); err != nil {
			t.Fatal(err)
		}

		reg := &Registry{deps: Deps{
			Root:            root,
			ForgeRouteBin:   fallbackBin,
			LeaseBrokerSock: sock,
			ExecContainment: ContainmentWorkspace,
		}}
		got := reg.VerifyPaths(context.Background(), nil, "./verify.sh", Baseline{})
		if got.Verdict != VerdictPassed {
			t.Fatalf("exit 78 fallback verdict = %q, want passed; degraded=%v findings=%v", got.Verdict, got.Degraded, got.Findings)
		}
		if wrappedCalls != 1 {
			t.Fatalf("containedShellArgv workspace wrapper calls = %d, want 1", wrappedCalls)
		}

		mu.Lock()
		defer mu.Unlock()
		if acquiredReq.Priority != "gate" || acquiredReq.Holder != "manvi:verify" || acquiredReq.Class != "heavy" {
			t.Fatalf("fallback lease request = %+v, want priority=gate holder=manvi:verify class=heavy", acquiredReq)
		}
		if !released {
			t.Fatal("expected fallback lease to be released after local execution")
		}
	})

	t.Run("invalid_offload_timeout_marks_verdict_degraded", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD_TIMEOUT", "not-a-duration")
		root := t.TempDir()
		stubBin := filepath.Join(t.TempDir(), "forge-route")
		if err := writeForegroundForgeRoute(stubBin, []byte("#!/bin/sh\nexit 0\n")); err != nil {
			t.Fatal(err)
		}
		reg := &Registry{deps: Deps{
			Root:            root,
			ForgeRouteBin:   stubBin,
			ExecContainment: ContainmentOff,
		}}
		got := reg.VerifyPaths(context.Background(), nil, "go test ./...", Baseline{})
		if got.Verdict != VerdictDegraded {
			t.Fatalf("invalid MANVI_FORGE_OFFLOAD_TIMEOUT verdict = %q, want degraded; degraded=%v findings=%v", got.Verdict, got.Degraded, got.Findings)
		}
		if !strings.Contains(strings.Join(got.Degraded, "\n"), "MANVI_FORGE_OFFLOAD_TIMEOUT") {
			t.Fatalf("expected MANVI_FORGE_OFFLOAD_TIMEOUT reason in Degraded, got %v", got.Degraded)
		}
	})
}
