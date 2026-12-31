package devcouncil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry/cmdclassify"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// fakeForge writes a forge-route whose `attach JOB --offset N` runs attach with
// $offset and $n (the attach count, from 1) set, and returns a registry that
// uses it with the path of its log of argument lines.
func fakeForge(t *testing.T, attach string) (*Registry, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	state := t.TempDir()
	calls := filepath.Join(state, "calls")
	bin := filepath.Join(state, "forge-route")
	script := `#!/usr/bin/env bash
printf '%s\n' "$*" >> '` + calls + `'
case "$1" in
cancel) exit 0;;
attach)
  offset="$4"
  n=$(grep -c '^attach ' '` + calls + `')
  ` + attach + `
  ;;
esac
echo 'forge-route: offloaded to forge job job-7' >&2
echo job-7
`
	if err := execfiletest.WriteFile(bin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	orig := forgeAttachRetryDelay
	forgeAttachRetryDelay = time.Microsecond
	t.Cleanup(func() { forgeAttachRetryDelay = orig })
	return &Registry{deps: Deps{Root: t.TempDir(), ForgeRouteBin: bin}}, calls
}

func forgeCalls(t *testing.T, path, verb string) []string {
	t.Helper()
	raw, err := readStubFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.Lines(string(raw)) {
		if strings.HasPrefix(line, verb) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func offloadCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestForgeAttachStreamsLiveAndKeepsHeadAndTailAcrossReattach(t *testing.T) {
	// 900000 bytes, a drop, and then the rest: the second attach starts past
	// what the 1 MiB capture can hold in full by its end.
	reg, calls := fakeForge(t, `if [ "$n" = 1 ]; then
    echo HEAD_LINE
    head -c 899990 /dev/zero | tr '\0' a
    exit 255
  fi
  head -c 600000 /dev/zero | tr '\0' b
  echo; echo TAIL_LINE
  echo 'forge-sched: job-7 failed: exit status 4' >&2
  exit 4`)
	sink := &liveSignalWriter{}
	reg.deps.ForgeOffloadOutput = sink

	got := reg.tryForgeOffloadDetailed(offloadCtx(t), "go test ./...", "", nil)
	if !got.offloaded || got.exitCode != 4 || got.runErr != nil || got.timedOut || got.jobID != "job-7" {
		t.Fatalf("outcome = offloaded=%v code=%d err=%v timedOut=%v job=%q", got.offloaded, got.exitCode, got.runErr, got.timedOut, got.jobID)
	}
	for _, want := range []string{"HEAD_LINE", "TAIL_LINE", "job-7 failed: exit status 4"} {
		if !strings.Contains(got.outText, want) {
			t.Errorf("output lost %q", want)
		}
		if !strings.Contains(sink.String(), want) {
			t.Errorf("live output lost %q", want)
		}
	}
	if n := strings.Count(got.outText, "[output truncated:"); n != 1 {
		t.Errorf("%d truncation notes, want 1", n)
	}
	attaches := forgeCalls(t, calls, "attach")
	if len(attaches) != 2 || attaches[1] != "attach job-7 --offset 900000" {
		t.Errorf("attach calls = %q", attaches)
	}
	if c := forgeCalls(t, calls, "cancel"); len(c) != 0 {
		t.Errorf("a job that ended by itself was cancelled: %q", c)
	}
}

func TestForgeAttachRetriesAreCountedFromTheLastProgress(t *testing.T) {
	t.Run("a job that keeps moving outlives any number of drops", func(t *testing.T) {
		reg, calls := fakeForge(t, `[ "$n" -gt 20 ] && exit 0; printf x; exit 255`)
		got := reg.tryForgeOffloadDetailed(offloadCtx(t), "go test ./...", "", nil)
		if got.exitCode != 0 || got.runErr != nil || got.outText != strings.Repeat("x", 20) {
			t.Fatalf("outcome = code=%d err=%v out=%q", got.exitCode, got.runErr, got.outText)
		}
		if n := len(forgeCalls(t, calls, "attach")); n != 21 {
			t.Errorf("%d attaches, want 21", n)
		}
	})
	t.Run("a job that cannot be reached is given up on and cancelled", func(t *testing.T) {
		reg, calls := fakeForge(t, `echo 'ssh: no route to host' >&2; exit 255`)
		got := reg.tryForgeOffloadDetailed(offloadCtx(t), "go test ./...", "", nil)
		if !got.offloaded || got.exitCode != 255 || !strings.Contains(got.outText, "no route to host") {
			t.Fatalf("outcome = %+v", got)
		}
		if got.runErr == nil || !strings.Contains(got.runErr.Error(), "lost contact with Forge job job-7 (exit 255)") {
			t.Errorf("runErr = %v, want it to say that the job's result is unknown", got.runErr)
		}
		if n := len(forgeCalls(t, calls, "attach")); n != forgeAttachMaxRetries+1 {
			t.Errorf("%d attaches, want %d", n, forgeAttachMaxRetries+1)
		}
		if c := forgeCalls(t, calls, "cancel"); len(c) != 1 || c[0] != "cancel job-7" {
			t.Errorf("cancel calls = %q, want one for job-7", c)
		}
	})
}

// Losing Forge is not the code failing: whichever call loses it, the verification
// has no result, and it must not send anyone to fix code that was never tested.
func TestVerifyCommandDegradesWhenForgeIsLost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	verify := func(t *testing.T, reg *Registry) (PathReport, string) {
		t.Helper()
		report := PathReport{Verdict: VerdictPassed}
		reg.runVerifyCommand(offloadCtx(t), "go test ./...", &report)
		return report, strings.Join(report.Degraded, "\n")
	}
	lost := func(t *testing.T, reg *Registry, want ...string) {
		t.Helper()
		report, degraded := verify(t, reg)
		if report.Verdict != VerdictDegraded || len(report.Findings) != 0 || report.GateFindings["verify_command"] != 0 {
			t.Fatalf("report = %+v, want degraded with no finding", report)
		}
		for _, w := range want {
			if !strings.Contains(degraded, w) {
				t.Errorf("degraded = %q, want %q", degraded, w)
			}
		}
	}
	for _, exit := range []string{"255", "69"} {
		t.Run("attach exits "+exit, func(t *testing.T) {
			reg, _ := fakeForge(t, "echo 'ssh: no route to host' >&2; exit "+exit)
			lost(t, reg, "lost contact with Forge job job-7", "no route to host")
		})
		t.Run("the foreground run exits "+exit, func(t *testing.T) {
			reg, _ := fakeForge(t, "")
			if err := writeForegroundForgeRoute(reg.deps.ForgeRouteBin, []byte("#!/bin/sh\necho 'ssh: gone' >&2\nexit "+exit+"\n")); err != nil {
				t.Fatal(err)
			}
			lost(t, reg, "lost contact with Forge job", "ssh: gone")
		})
	}
	for _, exit := range []string{"255", "69", "1"} {
		t.Run("the submit exits "+exit, func(t *testing.T) {
			reg, _ := fakeForge(t, "")
			if err := execfiletest.WriteFile(reg.deps.ForgeRouteBin, []byte("#!/bin/sh\necho 'ssh: gone' >&2\nexit "+exit+"\n")); err != nil {
				t.Fatal(err)
			}
			lost(t, reg, "could not submit the job (exit "+exit+")", "ssh: gone")
		})
	}
	t.Run("a job that fails is still a failure", func(t *testing.T) {
		reg, _ := fakeForge(t, "echo FAIL; exit 1")
		if report, _ := verify(t, reg); report.Verdict != VerdictFailed || report.GateFindings["verify_command"] != 1 {
			t.Fatalf("report = %+v, want failed", report)
		}
	})
}

// After `;` the next part runs whatever the last one's status was, so a lost
// first part would otherwise end in the second one's exit 0.
func TestSplitCommandStopsAtAPhaseForgeLost(t *testing.T) {
	reg, _ := fakeForge(t, "exit 255")
	marker := filepath.Join(t.TempDir(), "ran")
	phases := []cmdclassify.Phase{
		{Command: "go test ./...", Route: cmdclassify.RouteForge},
		{Command: "touch '" + marker + "'", Route: cmdclassify.RouteLocal, Operator: ";"},
	}
	var notes []string
	ctx := offloadCtx(t)
	got := reg.execSplitCommand(ctx, ctx, phases, unifiedExecOpts{
		localTimeout: time.Minute, offloadTimeout: time.Minute, advisory: &execAdvisory{},
	}, &notes)
	if got.runErr == nil || len(got.phases) != 1 || got.phases[0].Error == "" {
		t.Errorf("outcome = %+v, want it to stop at the lost phase", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the local phase ran after the lost one")
	}
}

// The gates and the critic run on the same deadline after the command, so an
// offload that hangs may not use all of it.
func TestVerifyCommandOffloadLeavesTimeForTheOtherChecks(t *testing.T) {
	reg, calls := fakeForge(t, "exec sleep 60")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	report := PathReport{Verdict: VerdictPassed}
	reg.runVerifyCommand(ctx, "go test ./...", &report)
	if err := ctx.Err(); err != nil {
		t.Fatalf("the offload used up its caller's whole deadline: %v", err)
	}
	degraded := strings.Join(report.Degraded, "\n")
	if report.Verdict != VerdictDegraded || !regexp.MustCompile(`did not finish within [1-9]s`).MatchString(degraded) {
		t.Errorf("verdict = %q degraded = %q, want the timeout that applied, under 10s", report.Verdict, degraded)
	}
	if c := forgeCalls(t, calls, "cancel"); len(c) != 1 {
		t.Errorf("cancel calls = %q, want one", c)
	}
}

// A submit that exits 0 without naming a job says nothing about how the command
// went, so it must read as neither a success nor a reason to run it again.
func TestForgeSubmitWithoutAJobIDIsNotASuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	bin := filepath.Join(t.TempDir(), "forge-route")
	if err := execfiletest.WriteFile(bin, []byte("#!/bin/sh\necho 'job queued, see dashboard'\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	res := runExecTool(t, newAdvisoryExecRegistry(t, bin, nil), "go test ./...")
	if !res.IsError || !strings.Contains(res.Text, "no job ID") {
		t.Fatalf("IsError=%v text=%q, want an error naming the missing job ID", res.IsError, res.Text)
	}
	if res.ExecPlacement == nil || res.ExecPlacement.Placement != "forge" {
		t.Errorf("placement = %+v, want forge: the command was not rerun here", res.ExecPlacement)
	}
}

func TestForgeRouteWithoutAFlagWeNeedFallsBackToLocal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	for flag, artifacts := range map[string]*artifactRequest{"priority": nil, "artifact-dir": {patterns: []string{"dist/app"}}} {
		bin := filepath.Join(t.TempDir(), "forge-route")
		if err := execfiletest.WriteFile(bin, []byte("#!/bin/sh\necho 'flag provided but not defined: -"+flag+"' >&2\nexit 2\n")); err != nil {
			t.Fatal(err)
		}
		reg := &Registry{deps: Deps{Root: t.TempDir(), ForgeRouteBin: bin}}
		got := reg.tryForgeOffloadDetailed(offloadCtx(t), "go test ./...", "", artifacts)
		if got.offloaded || !strings.Contains(got.fallbackReason, "-"+flag) {
			t.Errorf("%s: offloaded=%v fallback=%q, want a local fallback naming the flag", flag, got.offloaded, got.fallbackReason)
		}
	}
}

// Cancelling the turn is not forge-route failing to launch: a fallback there
// would start the same command again on the Mac.
func TestForgeCancelledForegroundRunDoesNotFallBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	bin := filepath.Join(t.TempDir(), "forge-route")
	started := filepath.Join(t.TempDir(), "started")
	if err := writeForegroundForgeRoute(bin, []byte("#!/bin/sh\ntouch '"+started+"'\nexec sleep 30\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := &Registry{deps: Deps{Root: t.TempDir(), ForgeRouteBin: bin}}
	ctx, cancel := context.WithCancel(offloadCtx(t))
	go func() {
		defer cancel()
		for range 500 {
			if _, err := os.Stat(started); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	got := reg.tryForgeOffloadDetailed(ctx, "go test ./...", "", nil)
	if !got.offloaded || !errors.Is(got.runErr, context.Canceled) || got.fallbackReason != "" {
		t.Fatalf("outcome = %+v, want the cancellation itself", got)
	}
}

func TestExecCommandRefusesArtifactsOutsideTheRepositoryAndInGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	marker := filepath.Join(t.TempDir(), "ran")
	bin := filepath.Join(t.TempDir(), "forge-route")
	if err := execfiletest.WriteFile(bin, []byte("#!/bin/sh\ntouch '"+marker+"'\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	for _, pattern := range []string{"../escape", "dist/../../x", "/etc/passwd", `..\\x`, "C:/x", ".", ".git/hooks/pre-commit", ".env"} {
		reg := newAdvisoryExecRegistry(t, bin, nil)
		res := reg.execCommand(t.Context(), tools.Call{
			ID: "a", Name: "devcouncil_exec_command",
			Arguments: mustJSON(t, map[string]any{"command": "go test ./...", "artifacts": []string{pattern}}),
		})
		if !res.IsError && !res.Blocked {
			t.Errorf("artifact %q was accepted: %q", pattern, res.Text)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("forge-route ran with artifact %q", pattern)
		}
	}
}

// unsafeSink is a writer with no lock of its own: the race detector, and a torn
// count without it, report two streams writing to it at once.
type unsafeSink struct{ n int }

func (s *unsafeSink) Write(p []byte) (int, error) { s.n += len(p); return len(p), nil }

func TestRunProcLiveOutputTakesOneChunkAtATimeFromBothStreams(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	dir, sink := t.TempDir(), &unsafeSink{}
	res := runProc(t.Context(), procSpec{
		argv: []string{"sh", "-c", `(i=0; while [ $i -lt 500 ]; do echo err; i=$((i+1)); done) >&2 & i=0; while [ $i -lt 500 ]; do echo out; i=$((i+1)); done; wait`},
		dir:  dir, env: childenv.Inherit(), timeout: 30 * time.Second,
		stdoutLimit: 1 << 20, stderrLimit: 1 << 20, onOutput: sink,
	})
	if res.err != nil || sink.n != 4000 {
		t.Fatalf("err=%v, sink got %d bytes, want 4000", res.err, sink.n)
	}
}

func TestLiveOutputIsSilentOnceStopped(t *testing.T) {
	sink := &unsafeSink{}
	live := &liveOutput{w: sink}
	_, _ = live.Write([]byte("ab"))
	live.stop()
	if n, err := live.Write([]byte("cd")); n != 2 || err != nil || sink.n != 2 {
		t.Fatalf("write after stop = (%d, %v), sink got %d bytes, want 2", n, err, sink.n)
	}
}
