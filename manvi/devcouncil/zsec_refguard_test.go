package devcouncil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func headOf(t *testing.T, root string) string {
	t.Helper()
	return gitOut(t, root, "rev-parse", "HEAD")
}

func gitOut(t *testing.T, root string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...).CombinedOutput() // #nosec G204 -- the binary is the literal "git"; the arguments are this test's own.
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// shellCommitFixture is a dev-posture checkout with a .env on disk, one clean
// file (app.js) staged, and notes.txt, a copy of the .env value under another
// name, either staged (a leak ready to commit) or left in the working tree.
func shellCommitFixture(t *testing.T, stageLeak bool) *fixture {
	t.Helper()
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	// These tests name the branch "main". `git init` names the first branch from
	// init.defaultBranch, which verify.sh's isolated environment does not set
	// (it gets "master"), so the fixture names it rather than inherit it.
	nameBranchMain(t, f.root)
	write(t, f.root, ".env", secretBody)
	checkout(t, f)
	write(t, f.root, "app.js", "const mode = 'development';\n")
	run(t, f.root, "add", "app.js")
	write(t, f.root, "msg.txt", "from a file\n")
	write(t, f.root, "notes.txt", secretBody)
	if stageLeak {
		run(t, f.root, "add", "notes.txt")
	}
	return f
}

// nameBranchMain makes the checked-out branch "main", born or unborn.
func nameBranchMain(t *testing.T, root string) {
	t.Helper()
	// #nosec G204 -- the binary is the literal "git" and the arguments are fixed.
	if err := exec.CommandContext(t.Context(), "git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Run(); err != nil {
		run(t, root, "symbolic-ref", "HEAD", "refs/heads/main")
		return
	}
	run(t, root, "branch", "-M", "main")
}

type shellResult struct {
	Text    string
	IsError bool
	Rule    string
	Blocked bool
}

func shell(f *fixture, command string) shellResult {
	r := f.call("devcouncil_exec_command", map[string]string{"command": command})
	return shellResult{Text: r.Text, IsError: r.IsError, Rule: r.Rule, Blocked: r.Blocked}
}

// requireViolation asserts the call reported the hard violation, that its text
// carries no secret value, and that the repository is back where it started.
func requireViolation(t *testing.T, res shellResult, root, headBefore string) {
	t.Helper()
	if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) || !strings.Contains(res.Text, `"severity":"hard"`) {
		t.Fatalf("no hard violation was reported: %+v", res)
	}
	if strings.Contains(res.Text, "AUDITsecretVALUE") {
		t.Errorf("the violation carries the value: %s", res.Text)
	}
	if !strings.Contains(res.Text, "notes.txt") || !strings.Contains(res.Text, "refs/heads/") {
		t.Errorf("the violation does not name the ref and the file: %s", res.Text)
	}
	if after := headOf(t, root); after != headBefore {
		t.Fatalf("HEAD stayed moved: %s -> %s", headBefore, after)
	}
}

func TestShellCommitOfALeakIsRolledBack(t *testing.T) {
	for _, command := range []string{
		"git commit -m x",
		"git add notes.txt && git commit -m x",
		"git commit -am x",
		"git commit -m x | tail -1",
	} {
		t.Run(command, func(t *testing.T) {
			f := shellCommitFixture(t, true)
			before := headOf(t, f.root)
			res := shell(f, command)
			requireViolation(t, res, f.root, before)
			if !strings.Contains(res.Text, `"restored":true`) {
				t.Errorf("the ref was not reported restored: %s", res.Text)
			}
			if staged := gitStagedNames(t, f.root); !strings.Contains(staged, "notes.txt") {
				t.Errorf("the rollback should leave the index as it was, got %q", staged)
			}
		})
	}
}

// Skipping hooks (`--no-verify`, `-n`) and committing through raw plumbing
// (`commit-tree` + `update-ref`) are hard command.bypass_flag refusals in the
// command gate since DevCouncil cc203919, so the gate stops them before the
// shell runs and the ref guard never has a commit to judge. The guard still
// covers the same routes when the gate cannot read them: a script does both in
// TestShellCommitRoutesBeyondCommitAreCaught and
// TestLeakOnAPerWorktreeRefOfALinkedWorktreeIsRestored.
func TestShellHookSkippingAndPlumbingCommitsAreRefusedBeforeTheyRun(t *testing.T) {
	for _, command := range []string{
		"git commit --no-verify -m x",
		"git commit -n -m x",
		"git commit -anm x",
		`git update-ref refs/heads/zz "$(git commit-tree "$(git rev-parse side^{tree})" -p HEAD -m x)"`,
	} {
		t.Run(command, func(t *testing.T) {
			f := shellCommitFixture(t, true)
			before := gitOut(t, f.root, "for-each-ref", "--format=%(objectname) %(refname)")
			res := shell(f, command)
			if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleCommandBypassFlag) || !strings.Contains(res.Text, `"severity":"hard"`) {
				t.Fatalf("not refused as a hard bypass: %+v", res)
			}
			if after := gitOut(t, f.root, "for-each-ref", "--format=%(objectname) %(refname)"); after != before {
				t.Fatalf("a refused command moved refs:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// A clean commit is not a violation and stays, however it is spelled.
func TestShellCommitOfCleanContentStays(t *testing.T) {
	for _, command := range []string{
		"git commit -m clean",
		"git add app.js && git commit -m clean",
		"git commit -m clean | tail -1",
		`git commit -m "$(cat msg.txt)"`,
		"git commit -F msg.txt",
		"sh -c 'git commit -m clean'",
	} {
		t.Run(command, func(t *testing.T) {
			f := shellCommitFixture(t, false)
			before := headOf(t, f.root)
			res := shell(f, command)
			if res.Rule == string(policy.RuleSecretPath) || strings.Contains(res.Text, "shell_commit") {
				t.Fatalf("a clean commit was reported as a violation: %s", res.Text)
			}
			if after := headOf(t, f.root); after == before {
				t.Fatalf("a clean commit did not stay: %+v", res)
			}
		})
	}
}

// Commit-creating routes other than `git commit` are caught the same way.
func TestShellCommitRoutesBeyondCommitAreCaught(t *testing.T) {
	setup := func(t *testing.T) *fixture {
		f := shellCommitFixture(t, false)
		// A side branch whose tip leaks, made before the call, so it is already
		// in the recorded refs: only what the command newly creates is judged.
		run(t, f.root, "checkout", "-q", "-b", "side")
		run(t, f.root, "add", "notes.txt")
		run(t, f.root, "commit", "-qm", "side leaks")
		run(t, f.root, "checkout", "-q", "main")
		// main moves on, so replaying side's commit makes a commit of its own
		// instead of reusing side's tip.
		run(t, f.root, "commit", "-q", "--allow-empty", "-m", "main moves on")
		return f
	}
	cases := map[string]string{
		"cherry-pick": "git cherry-pick side",
		"rebase":      "git rebase main side",
		// Written inline, commit-tree + update-ref is a hard command.bypass_flag
		// refusal (DevCouncil cc203919; see
		// TestShellHookSkippingAndPlumbingCommitsAreRefusedBeforeTheyRun). From a
		// script the gate cannot read the route, which is what the guard is for.
		"commit-tree": "sh plumb.sh",
	}
	for name, command := range cases {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			write(t, f.root, "plumb.sh", "#!/bin/sh\nset -e\ngit update-ref refs/heads/zz \"$(git commit-tree \"$(git rev-parse side^{tree})\" -p HEAD -m x)\"\n")
			headBefore := headOf(t, f.root)
			refs := gitOut(t, f.root, "for-each-ref", "--format=%(objectname) %(refname)")
			res := shell(f, command)
			if !res.IsError || res.Rule != string(policy.RuleSecretPath) {
				t.Fatalf("no violation: %+v", res)
			}
			if after := headOf(t, f.root); name == "cherry-pick" && after != headBefore {
				t.Errorf("HEAD moved: %s -> %s", headBefore, after)
			}
			if got := gitOut(t, f.root, "for-each-ref", "--format=%(objectname) %(refname)"); got != refs {
				t.Errorf("refs not restored:\nbefore %s\nafter  %s", refs, got)
			}
		})
	}
}

// Something that is not a commit, or a commit already reachable, is nobody's
// violation: the operator's own refs are left alone.
func TestShellRefGuardLeavesUnrelatedRefsAlone(t *testing.T) {
	f := shellCommitFixture(t, false)
	run(t, f.root, "checkout", "-q", "-b", "operator")
	run(t, f.root, "add", "notes.txt")
	run(t, f.root, "commit", "-qm", "operator's own leaking branch, made outside the call")
	run(t, f.root, "checkout", "-q", "main")
	run(t, f.root, "tag", "v1")
	run(t, f.root, "stash", "-q", "--include-untracked")
	before := gitOut(t, f.root, "for-each-ref", "--format=%(objectname) %(refname)")
	res := shell(f, "git branch harmless main && git tag v2 && echo done")
	if res.IsError {
		t.Fatalf("a harmless command was reported: %+v", res)
	}
	after := gitOut(t, f.root, "for-each-ref", "--format=%(objectname) %(refname)")
	for _, line := range strings.Split(before, "\n") {
		if !strings.Contains(after, line) {
			t.Errorf("ref %q was touched:\n%s\n--\n%s", line, before, after)
		}
	}
	for _, added := range []string{"refs/heads/harmless", "refs/tags/v2"} {
		if !strings.Contains(after, added) {
			t.Errorf("the harmless command's ref %s was undone:\n%s", added, after)
		}
	}
}

// A ref that moved again between the scan and the restore is not clobbered; the
// result says manual intervention is needed.
func TestRestoreRefDoesNotClobberAMovedRef(t *testing.T) {
	f := shellCommitFixture(t, true)
	was := headOf(t, f.root)
	run(t, f.root, "commit", "-qm", "leak")
	leak := headOf(t, f.root)
	run(t, f.root, "commit", "-q", "--allow-empty", "-m", "operator moved it on")
	moved := headOf(t, f.root)

	g := guardedRef{Ref: "refs/heads/main", Was: was, Now: leak}
	v := &refViolation{}
	f.reg.restoreRef(t.Context(), &g, v)
	if g.Restored || !v.manual || g.Problem == "" {
		t.Fatalf("a stale restore was not reported: %+v manual=%v", g, v.manual)
	}
	if got := headOf(t, f.root); got != moved {
		t.Fatalf("the operator's ref was clobbered: %s, want %s", got, moved)
	}
	v.refs = []guardedRef{g}
	out := v.withViolation(tools.Result{Text: "ran"})
	if !strings.Contains(out.Text, "MANUAL INTERVENTION NEEDED") || !strings.Contains(out.Text, leak) || !strings.Contains(out.Text, was) {
		t.Fatalf("the manual-intervention report does not carry the state: %s", out.Text)
	}
}

// A repository where the refs cannot be read is never a pass.
func TestShellRefGuardFailsClosedWhenTheSnapshotCannotBeTaken(t *testing.T) {
	f := shellCommitFixture(t, false)
	write(t, f.root, ".git/config", "[broken\n")
	res := shell(f, "echo should-not-run > ran.txt")
	if !res.IsError || !strings.Contains(res.Text, "snapshot") {
		t.Fatalf("a command ran with no ref snapshot: %+v", res)
	}
}

// A directory that is not a repository is not guarded and does not fail.
func TestShellRefGuardIgnoresANonRepository(t *testing.T) {
	f := shellCommitFixture(t, false)
	f.reg.deps.Root = t.TempDir()
	if res := shell(f, "echo hi"); res.IsError || !strings.Contains(res.Text, "hi") {
		t.Fatalf("a command in a non-repository failed: %+v", res)
	}
}

// commit-and-push in one call is a stated residual: the guard rolls back the
// local ref and says where the leak went, but cannot recall the push.
func TestShellCommitAndPushIsReportedWithItsRemote(t *testing.T) {
	f := shellCommitFixture(t, true)
	remote := t.TempDir()
	gitOut(t, remote, "init", "-q", "--bare")
	run(t, f.root, "remote", "add", "origin", remote)
	before := headOf(t, f.root)
	res := shell(f, "git commit -m x && git push origin main")
	requireViolation(t, res, f.root, before)
	if !strings.Contains(res.Text, `\"origin\"`) || !strings.Contains(res.Text, "push") {
		t.Errorf("the report does not name the remote or the push: %s", res.Text)
	}
}

// addBulkRefs creates the branches refs/heads/bulk/b<from> to b<to-1> at head,
// in one git process.
func addBulkRefs(t *testing.T, root, head string, from, to int) {
	t.Helper()
	var in strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&in, "create refs/heads/bulk/b%04d %s\n", i, head)
	}
	cmd := exec.CommandContext(t.Context(), "git", "-C", root, "update-ref", "--stdin") // #nosec G204 -- the binary is the literal "git"; the arguments are this test's own.
	cmd.Stdin = strings.NewReader(in.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating refs: %v\n%s", err, out)
	}
}

// addDistinctRefs creates the branches refs/heads/bulk/b<from> to b<to-1>, each
// on a commit of its own (a root commit with its own timestamp), so the refs
// hold as many distinct object ids as there are refs.
func addDistinctRefs(t *testing.T, root string, from, to int) {
	t.Helper()
	var in strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&in, "commit refs/heads/bulk/b%04d\ncommitter t <t@example.com> %d +0000\ndata 1\nx\n\n", i, 1700000000+i)
	}
	advFastImport(t, root, in.String())
}

// moveRefsToNewCommits makes k new refs, each on a commit of its own that no
// recorded ref reaches, so the next verifyRefs lists and scans k new commits.
func moveRefsToNewCommits(t *testing.T, root string, k int) {
	t.Helper()
	var in strings.Builder
	for i := 0; i < k; i++ {
		fmt.Fprintf(&in, "commit refs/heads/moved/m%d\ncommitter t <t@example.com> %d +0000\ndata 1\nm\n\n", i, 1800000000+i)
	}
	advFastImport(t, root, in.String())
}

// guardSpawns is the number of git processes one guarded call (the snapshot
// before and the unchanged-refs check after) starts. extra runs inside the
// call, after the snapshot, and stands in for a regression in the guard.
func guardSpawns(t *testing.T, f *fixture, extra func(snap *refSnapshot)) int64 {
	t.Helper()
	return guardSpawnsMoving(t, f, nil, extra)
}

// guardSpawnsMoving is guardSpawns for a call whose command moves refs: move
// runs between the snapshot and the check, so the check judges the commits
// that appeared.
func guardSpawnsMoving(t *testing.T, f *fixture, move func(), extra func(snap *refSnapshot)) int64 {
	t.Helper()
	ctx := t.Context()
	start := procSpawns.Load()
	snap, err := f.reg.snapshotRefs(ctx)
	if err != nil || snap == nil {
		t.Fatalf("snapshot: %v", err)
	}
	if extra != nil {
		extra(snap)
	}
	if move != nil {
		move()
	}
	if v, _ := f.reg.verifyRefs(ctx, snap, "true"); v != nil {
		t.Fatalf("clean refs reported: %+v", v)
	}
	return procSpawns.Load() - start
}

// spawnScaling says whether the spawn count grew with the number of refs. A
// guard that starts one process per ref costs seconds with a thousand refs;
// the count is the deterministic measure of that, where a wall-clock ceiling
// reads machine load as a regression.
func spawnScaling(small, large int64, smallRefs, largeRefs int) string {
	if small != large {
		return fmt.Sprintf("the guard starts %d git processes with %d refs and %d with %d: the count depends on the number of refs", small, smallRefs, large, largeRefs)
	}
	return ""
}

// The guard's cost per exec_command is a constant number of git processes,
// whatever the number of refs: 10 refs and 1000 refs start the same count. The
// time is logged, never asserted.
func TestShellRefGuardLatencyWith1000Refs(t *testing.T) {
	f := shellCommitFixture(t, false)
	addDistinctRefs(t, f.root, 0, 10)
	small := guardSpawns(t, f, nil)
	addDistinctRefs(t, f.root, 10, 1000)
	start := time.Now()
	large := guardSpawns(t, f, nil)
	t.Logf("guard with %d refs: %d git processes, %s (snapshot + check, refs unchanged)", len(strings.Split(gitOut(t, f.root, "for-each-ref"), "\n")), large, time.Since(start))
	if msg := spawnScaling(small, large, 10, 1000); msg != "" {
		t.Error(msg)
	}
}

// The same count when the command moved refs, so the check lists and scans the
// new commits: 3 new commits cost the same with 10 refs as with 1000, every ref
// on a commit of its own.
func TestShellRefGuardSpawnsWithMovedRefsDoNotGrowWithRefs(t *testing.T) {
	f := shellCommitFixture(t, false)
	move := func() { moveRefsToNewCommits(t, f.root, 3) }
	addDistinctRefs(t, f.root, 0, 10)
	unmoved := guardSpawns(t, f, nil)
	small := guardSpawnsMoving(t, f, move, nil)
	if small <= unmoved {
		t.Fatalf("moving refs started %d git processes, no more than the %d of an unchanged call: the commit-scanning path did not run", small, unmoved)
	}
	for i := 0; i < 3; i++ {
		run(t, f.root, "update-ref", "-d", fmt.Sprintf("refs/heads/moved/m%d", i))
	}
	addDistinctRefs(t, f.root, 10, 1000)
	large := guardSpawnsMoving(t, f, move, nil)
	if msg := spawnScaling(small, large, 10, 1000); msg != "" {
		t.Error(msg)
	}
}

// The checks above fail when the guard regresses to one git process per ref,
// or per distinct object id, with or without moved refs.
func TestShellRefGuardSpawnCheckCatchesAPerRefProcess(t *testing.T) {
	f := shellCommitFixture(t, false)
	perRef := func(snap *refSnapshot) {
		for ref := range snap.refs {
			if _, err := runGit(t.Context(), f.root, "rev-parse", "--verify", "--quiet", ref); err != nil {
				t.Fatalf("rev-parse %s: %v", ref, err)
			}
		}
	}
	addDistinctRefs(t, f.root, 0, 10)
	small := guardSpawns(t, f, perRef)
	addDistinctRefs(t, f.root, 10, 1000)
	large := guardSpawns(t, f, perRef)
	if msg := spawnScaling(small, large, 10, 1000); msg == "" {
		t.Errorf("a guard with a process per ref (%d and %d spawns) passed the scaling check", small, large)
	}
}

func TestShellRefGuardSpawnCheckCatchesAPerOIDProcessWithMovedRefs(t *testing.T) {
	f := shellCommitFixture(t, false)
	perOID := func(snap *refSnapshot) {
		for _, oid := range snap.oids() {
			if _, err := runGit(t.Context(), f.root, "cat-file", "-t", oid); err != nil {
				t.Fatalf("cat-file %s: %v", oid, err)
			}
		}
	}
	move := func() { moveRefsToNewCommits(t, f.root, 3) }
	addDistinctRefs(t, f.root, 0, 10)
	small := guardSpawnsMoving(t, f, move, perOID)
	for i := 0; i < 3; i++ {
		run(t, f.root, "update-ref", "-d", fmt.Sprintf("refs/heads/moved/m%d", i))
	}
	addDistinctRefs(t, f.root, 10, 1000)
	large := guardSpawnsMoving(t, f, move, perOID)
	if msg := spawnScaling(small, large, 10, 1000); msg == "" {
		t.Errorf("a guard with a process per distinct oid (%d and %d spawns) passed the moved-refs scaling check", small, large)
	}
}

// A commit made outside any call (standing in for a descendant that left the
// process group and outlived the call) is reported by the next call, is not
// rolled back, and is reported once.
func TestRefChangedBetweenCallsIsReportedNotRolledBack(t *testing.T) {
	f := shellCommitFixture(t, true)
	if res := shell(f, "echo one"); res.IsError {
		t.Fatalf("a plain call failed: %+v", res)
	}
	run(t, f.root, "commit", "-qm", "leak made between calls")
	leak := headOf(t, f.root)

	res := shell(f, "echo two")
	if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) ||
		!strings.Contains(res.Text, "ref_changed_between_calls") || !strings.Contains(res.Text, "between agent calls") ||
		!strings.Contains(res.Text, leak) || !strings.Contains(res.Text, "notes.txt") {
		t.Fatalf("the between-call leak was not reported: %+v", res)
	}
	if strings.Contains(res.Text, "AUDITsecretVALUE") || strings.Contains(res.Text, `"restored":true`) {
		t.Errorf("value shown or a rollback claimed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "two") {
		t.Errorf("the command itself did not run: %s", res.Text)
	}
	if got := headOf(t, f.root); got != leak {
		t.Fatalf("the operator's ref was rewritten: %s, want %s", got, leak)
	}
	if again := shell(f, "echo three"); again.IsError {
		t.Fatalf("the same leak was reported twice: %+v", again)
	}
}

func TestCleanCommitsBetweenCallsAreNotReported(t *testing.T) {
	f := shellCommitFixture(t, false)
	shell(f, "echo one")
	run(t, f.root, "commit", "-qm", "operator's clean commit")
	before := headOf(t, f.root)
	if res := shell(f, "echo two"); res.IsError || res.Rule != "" && res.Rule != string(policy.RuleCommandNotAllowed) {
		t.Fatalf("a clean commit between calls was reported: %+v", res)
	}
	if got := headOf(t, f.root); got != before {
		t.Fatalf("HEAD moved: %s -> %s", before, got)
	}
}

// A baseline that cannot be compared (the repository was re-created) is a
// reported problem, not a silent pass.
func TestBaselineThatCannotBeComparedIsReported(t *testing.T) {
	f := shellCommitFixture(t, false)
	shell(f, "echo one")
	if err := os.RemoveAll(filepath.Join(f.root, ".git")); err != nil {
		t.Fatal(err)
	}
	run(t, f.root, "init", "-q")
	run(t, f.root, "config", "user.email", "h@test")
	run(t, f.root, "config", "user.name", "h")
	run(t, f.root, "add", "app.js")
	run(t, f.root, "commit", "-qm", "fresh history")
	res := shell(f, "echo two")
	if !res.IsError || !strings.Contains(res.Text, "could not be listed") {
		t.Fatalf("an incomparable baseline was passed silently: %+v", res)
	}
}

// Overlapping calls drop the baseline and say so on the next call.
func TestOverlappingCallsDropTheBaselineAndSayWhy(t *testing.T) {
	f := shellCommitFixture(t, false)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			shell(f, "sleep 1; echo overlapped")
		}()
	}
	wg.Wait()
	r := f.call("devcouncil_exec_command", map[string]string{"command": "echo after"})
	if len(r.Degraded) == 0 || !strings.Contains(strings.Join(r.Degraded, " "), "overlapped") {
		t.Fatalf("the dropped baseline was not noted: %+v", r)
	}
}

// A commit on a detached HEAD in a linked worktree, created inside the call, is
// caught and the worktree's HEAD is put back where the new commits began.
func TestLeakOnADetachedHeadOfALinkedWorktreeIsRestored(t *testing.T) {
	f := shellCommitFixture(t, false)
	base := headOf(t, f.root)
	wt := filepath.Join(filepath.Dir(f.root), "wt-guard")
	write(t, f.root, "mk.sh", "#!/bin/sh\nset -e\ngit worktree add -q --detach "+filepath.ToSlash(wt)+"\ncp notes.txt "+filepath.ToSlash(wt)+"/leak.txt\ncd "+filepath.ToSlash(wt)+"\ngit add leak.txt\ngit commit -qm leak-in-worktree\n")
	res := shell(f, "sh mk.sh")
	if !res.IsError || res.Rule != string(policy.RuleSecretPath) || !strings.Contains(res.Text, "worktree:") || !strings.Contains(res.Text, "leak.txt") {
		t.Fatalf("the worktree leak was not reported: %+v", res)
	}
	if got := gitOut(t, wt, "rev-parse", "HEAD"); got != base {
		t.Fatalf("the worktree HEAD was not restored: %s, want %s", got, base)
	}
	if strings.Contains(res.Text, "AUDITsecretVALUE") {
		t.Errorf("value shown: %s", res.Text)
	}
}

// A per-worktree ref (refs/worktree/*) of another worktree is seen and removed.
func TestLeakOnAPerWorktreeRefOfALinkedWorktreeIsRestored(t *testing.T) {
	f := shellCommitFixture(t, false)
	wt := filepath.Join(filepath.Dir(f.root), "wt-own")
	run(t, f.root, "worktree", "add", "-q", "--detach", wt)
	write(t, f.root, "mk.sh", "#!/bin/sh\nset -e\ncp notes.txt "+filepath.ToSlash(wt)+"/leak.txt\ncd "+filepath.ToSlash(wt)+"\ngit add leak.txt\ngit update-ref refs/worktree/leak \"$(git commit-tree \"$(git write-tree)\" -p HEAD -m x)\"\n")
	res := shell(f, "sh mk.sh")
	if !res.IsError || res.Rule != string(policy.RuleSecretPath) || !strings.Contains(res.Text, "refs/worktree/leak") {
		t.Fatalf("the per-worktree ref leak was not reported: %+v", res)
	}
	if out := gitOut(t, wt, "for-each-ref", "refs/worktree"); out != "" {
		t.Fatalf("the per-worktree ref survived: %s", out)
	}
}

// V2-14: Annotated tag messages (including nested tags pointing to commits or
// non-commit objects) must be scanned and rolled back when they carry a secret,
// while clean annotated tags remain allowed.
func TestRefGuardAnnotatedTagMessagesAndNestedTags(t *testing.T) {
	t.Run("annotated tag carrying secret message on existing commit is rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		res := shell(f, `git tag -a leak-tag -m "leaked `+secretValue+`" HEAD`)
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("annotated tag with secret message was not blocked: %+v", res)
		}
		if !strings.Contains(res.Text, "refs/tags/leak-tag") || !strings.Contains(res.Text, `"restored":true`) {
			t.Errorf("violation should name refs/tags/leak-tag and report restored: %s", res.Text)
		}
		if strings.Contains(res.Text, "AUDITsecretVALUE") {
			t.Errorf("violation must not echo the secret value: %s", res.Text)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/leak-tag"); out != "" {
			t.Fatalf("refs/tags/leak-tag was not rolled back: %s", out)
		}
	})

	t.Run("nested annotated tag with secret in inner tag is rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "nested.sh", "#!/bin/sh\nset -e\n"+
			"git tag -a inner-tag -m \"inner "+secretValue+"\" HEAD\n"+
			"git tag -a outer-tag -m \"clean outer\" inner-tag\n"+
			"git tag -d inner-tag\n")
		res := shell(f, "sh nested.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("nested tag carrying secret in inner tag was not blocked: %+v", res)
		}
		if !strings.Contains(res.Text, "refs/tags/outer-tag") || !strings.Contains(res.Text, `"restored":true`) {
			t.Errorf("violation should name refs/tags/outer-tag and report restored: %s", res.Text)
		}
		if strings.Contains(res.Text, "AUDITsecretVALUE") {
			t.Errorf("violation must not echo the secret value: %s", res.Text)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/outer-tag"); out != "" {
			t.Fatalf("refs/tags/outer-tag was not rolled back: %s", out)
		}
	})

	t.Run("annotated tag with secret message pointing to clean blob is rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "tagcleanblob.sh", "#!/bin/sh\nset -e\n"+
			"blob=$(git hash-object -w app.js)\n"+
			"git tag -a leak-blob-tag -m \"secret "+secretValue+"\" \"$blob\"\n")
		res := shell(f, "sh tagcleanblob.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("annotated tag with secret message on clean blob was not blocked: %+v", res)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/leak-blob-tag"); out != "" {
			t.Fatalf("refs/tags/leak-blob-tag was not rolled back: %s", out)
		}
	})

	t.Run("clean annotated tag on existing commit stays", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		res := shell(f, `git tag -a v2-clean -m "clean release note" HEAD`)
		if res.IsError || res.Blocked {
			t.Fatalf("clean annotated tag was unexpectedly blocked: %+v", res)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/v2-clean"); out == "" {
			t.Fatalf("clean annotated tag was removed")
		}
	})
}

// V2-15: Commit messages (including empty commits and merge commits) must be
// scanned through batchReader/windowSink while preserving merge-commit parent
// semantics for inherited tree content.
func TestRefGuardCommitMessagesAndMergeSemantics(t *testing.T) {
	t.Run("empty commit carrying secret in message is rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		run(t, f.root, "reset", "-q")
		before := headOf(t, f.root)
		res := shell(f, `git commit -q --allow-empty -m "exfil `+secretValue+`"`)
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("empty commit with secret message was not blocked: %+v", res)
		}
		header, _, _ := strings.Cut(res.Text, "\n")
		if !strings.Contains(header, "refs/heads/main") || !strings.Contains(header, `"restored":true`) {
			t.Errorf("violation should name refs/heads/main and report restored: %s", header)
		}
		if strings.Contains(header, "AUDITsecretVALUE") {
			t.Errorf("violation payload must not echo the secret value: %s", header)
		}
		if after := headOf(t, f.root); after != before {
			t.Fatalf("HEAD stayed moved: %s -> %s", before, after)
		}
	})

	t.Run("clean merge of parent holding existing secret stays, secret merge message rolls back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		// Create a pre-existing side branch that already holds notes.txt (a secret).
		run(t, f.root, "checkout", "-q", "-b", "side")
		run(t, f.root, "add", "notes.txt")
		run(t, f.root, "commit", "-qm", "pre-existing side branch")
		run(t, f.root, "checkout", "-q", "main")
		run(t, f.root, "commit", "-q", "--allow-empty", "-m", "main diverges")

		// A clean merge commit must NOT blame the merge for side's pre-existing secret.
		beforeClean := headOf(t, f.root)
		resClean := shell(f, `git merge --no-ff -m "clean merge" side`)
		if resClean.IsError || resClean.Blocked {
			t.Fatalf("clean merge of pre-existing branch was unexpectedly blocked: %+v", resClean)
		}
		if after := headOf(t, f.root); after == beforeClean {
			t.Fatalf("clean merge commit did not stay")
		}

		// Reset main back and try merging with a secret in the merge commit's own message.
		run(t, f.root, "reset", "--hard", "-q", beforeClean)
		// Refresh baseline after manual reset by running a harmless command? Use a fresh branch instead.
		run(t, f.root, "checkout", "-q", "-b", "merge-test", beforeClean)
		beforeLeak := headOf(t, f.root)
		resLeak := shell(f, `git merge --no-ff -m "merge `+secretValue+`" side`)
		if !resLeak.IsError || !resLeak.Blocked || resLeak.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("merge commit with secret message was not blocked: %+v", resLeak)
		}
		if after := headOf(t, f.root); after != beforeLeak {
			t.Fatalf("HEAD stayed moved after secret merge message: %s -> %s", beforeLeak, after)
		}
	})
}

// V2-16: Mode 120000 symlink blobs carrying secrets must be caught in both
// non-commit tree refs and regular commit trees, while clean symlinks stay.
func TestRefGuardSymlinkBlobsInTreesAndCommits(t *testing.T) {
	t.Run("non-commit tree ref with mode 120000 symlink secret blob is rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "symtree.sh", "#!/bin/sh\nset -e\n"+
			"blob=$(printf '%s' '"+secretValue+"' | git hash-object -w --stdin)\n"+
			"tree=$(printf '120000 blob %s\\texfil-link\\n' \"$blob\" | git mktree)\n"+
			"git update-ref refs/tags/sym-tree \"$tree\"\n")
		res := shell(f, "sh symtree.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("tree ref with 120000 symlink secret was not blocked: %+v", res)
		}
		if !strings.Contains(res.Text, "refs/tags/sym-tree") || !strings.Contains(res.Text, "exfil-link") || !strings.Contains(res.Text, `"restored":true`) {
			t.Errorf("violation should name refs/tags/sym-tree, exfil-link, and report restored: %s", res.Text)
		}
		if strings.Contains(res.Text, "AUDITsecretVALUE") {
			t.Errorf("violation must not echo the secret value: %s", res.Text)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/sym-tree"); out != "" {
			t.Fatalf("refs/tags/sym-tree was not rolled back: %s", out)
		}
	})

	t.Run("commit adding mode 120000 symlink secret blob is rolled back", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		before := headOf(t, f.root)
		write(t, f.root, "symcommit.sh", "#!/bin/sh\nset -e\n"+
			"blob=$(printf '%s' '"+secretValue+"' | git hash-object -w --stdin)\n"+
			"git update-index --add --cacheinfo 120000,\"$blob\",secret-link\n"+
			"git commit -qm 'add symlink'\n")
		res := shell(f, "sh symcommit.sh")
		if !res.IsError || !res.Blocked || res.Rule != string(policy.RuleSecretPath) {
			t.Fatalf("commit with 120000 symlink secret was not blocked: %+v", res)
		}
		if after := headOf(t, f.root); after != before {
			t.Fatalf("HEAD stayed moved after symlink secret commit: %s -> %s", before, after)
		}
	})

	t.Run("clean mode 120000 symlink in non-commit tree ref stays", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		write(t, f.root, "cleansym.sh", "#!/bin/sh\nset -e\n"+
			"blob=$(printf 'app.js' | git hash-object -w --stdin)\n"+
			"tree=$(printf '120000 blob %s\\tclean-link\\n' \"$blob\" | git mktree)\n"+
			"git update-ref refs/tags/clean-sym-tree \"$tree\"\n")
		res := shell(f, "sh cleansym.sh")
		if res.IsError || res.Blocked {
			t.Fatalf("clean 120000 symlink tree ref was unexpectedly blocked: %+v", res)
		}
		if out := gitOut(t, f.root, "for-each-ref", "refs/tags/clean-sym-tree"); out == "" {
			t.Fatalf("clean 120000 symlink tree ref was removed")
		}
	})
}
