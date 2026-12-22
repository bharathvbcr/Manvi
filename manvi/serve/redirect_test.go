package serve

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// commandCheckIn is commandCheck with a root, so the redirect rung can run.
func commandCheckIn(t *testing.T, id, root, command string) Request {
	t.Helper()
	params, err := json.Marshal(CommandCheckParams{Command: command, Root: root})
	if err != nil {
		t.Fatal(err)
	}
	return Request{ID: id, Op: OpPolicyCheckCommand, Params: params}
}

// A command line writes files through its redirections, and under PostureHost
// every Soft denial is demoted — so a host asking about a command that is not
// on its allowlist and redirects into .env used to be told "allowed": the
// allowlist refusal demoted, the write to .env never looked at.
//
// The hard rules are the ones a host embeds this gate for. They have to hold on
// the files a command writes exactly as they hold on the files it names.
func TestHostPostureRefusesCommandsThatRedirectIntoASecret(t *testing.T) {
	root := t.TempDir()
	for _, command := range []string{
		`echo hi > .env`,
		`echo hi >> .env`,
		`echo hi >| .env`,
		`echo $(echo hi > .env)`,
		"echo `echo hi > .env`",
		`nope > .env`,
		`(echo hi > .env)`,
		`echo hi > secrets/token.txt`,
		`echo hi > deploy/id_rsa`,
		`echo hi > .git/config`,
	} {
		resp := roundTrip(t, hostOpts(), commandCheckIn(t, "1", root, command))[0]
		d := decodeDecision(t, resp)
		if !d.Blocked() {
			t.Errorf("%q: allowed, but it redirects into a path the hard rules protect (rule %q)",
				command, d.Rule)
			continue
		}
		if d.Severity != policy.Hard {
			t.Errorf("%q: refused only softly (%s/%s); a Soft refusal is demoted under this posture",
				command, d.Rule, d.Severity)
		}
	}
}

// A hard refusal that only says "the gate could not read this line" carries
// policy.unreadable_only once its redirections have been judged and passed, as
// gate.Gate's does. GitPulse softens on that marker and on nothing else; this
// plane returned before the redirect rung and never attached it, so a `cd` line
// was refused outright on every host.
//
// The marker is a guarantee that nothing else in the line was refused, so it
// must stay off a line whose redirect is refused, a line the ladder refuses for
// what it does, and a line whose redirect could not be judged at all.
func TestUnreadableRefusalCarriesTheMarkerOnlyWhenItsRedirectsPass(t *testing.T) {
	root := t.TempDir()
	marked := func(d policy.Decision) bool {
		for _, entry := range d.Degraded {
			if entry == policy.DegradedUnreadableOnly {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		command string
		rule    policy.RuleID
	}{
		{`cd sub && ls`, policy.RuleCommandDirectoryChange},
		{`cd sub && echo hi > notes.txt`, policy.RuleCommandDirectoryChange},
		{"cat <<EOF\nhi\nEOF", policy.RuleCommandHeredoc},
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckIn(t, "1", root, tc.command))[0])
		if !d.Blocked() || d.Severity != policy.Hard || d.Rule != tc.rule {
			t.Errorf("%q: want a hard %s refusal, got %s/%s/%s", tc.command, tc.rule, d.Action, d.Rule, d.Severity)
		}
		if !marked(d) {
			t.Errorf("%q: refused only as unreadable with its redirects judged, but carries no %s marker: %v",
				tc.command, policy.DegradedUnreadableOnly, d.Degraded)
		}
	}

	for _, command := range []string{
		`cd sub && echo hi > .env`,
		`cd sub && git push --force`,
		`git push --force`,
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckIn(t, "1", root, command))[0])
		if !d.Blocked() || d.Severity != policy.Hard {
			t.Errorf("%q: want a hard refusal, got %s/%s/%s", command, d.Action, d.Rule, d.Severity)
		}
		if marked(d) {
			t.Errorf("%q: something other than readability refused it (%s), yet it carries the %s marker",
				command, d.Rule, policy.DegradedUnreadableOnly)
		}
	}

	// No root: the redirect could not be judged, so the line is refused as it
	// always was, unmarked, rather than answered with an error it never got.
	d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheck(t, "1", `cd sub && echo hi > notes.txt`))[0])
	if !d.Blocked() || d.Rule != policy.RuleCommandDirectoryChange || marked(d) {
		t.Errorf("rootless cd line with a redirect: want an unmarked directory_change refusal, got %s/%s %v",
			d.Action, d.Rule, d.Degraded)
	}
}

// A root is optional on this surface, and its absence must not read like a
// check that ran and passed. Without one the redirect rung cannot resolve a
// path against a repository, so the request is refused rather than answered.
//
// This asserted a `command.redirect_targets.unchecked` marker on an otherwise
// normal decision until the rung was unified with gate.Gate's. A marker is only
// as good as the host's willingness to read it, and a host that ignored it
// received `echo hi > .env` as an ordinary allow; E_BAD_REQUEST cannot be
// overlooked, and it names the fix. The honesty requirement is unchanged — an
// unrunnable check must not report what a passing one does — and this is the
// stricter way of meeting it.
func TestCommandCheckWithoutARootIsRefusedRatherThanAnswered(t *testing.T) {
	resp := roundTrip(t, hostOpts(), commandCheck(t, "1", `echo hi > .env`))[0]
	if resp.OK {
		t.Fatalf("no root was given and the command redirects, so the outside-root rung "+
			"could not run; the request must be refused rather than answered: %s", resp.Result)
	}
	if resp.Error == nil || resp.Error.Code != "E_BAD_REQUEST" {
		t.Fatalf("want E_BAD_REQUEST naming the missing root, got %+v", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "root") {
		t.Fatalf("the refusal must name what is missing: %q", resp.Error.Message)
	}

	// With a root, the same command is judged rather than refused.
	resp = roundTrip(t, hostOpts(), commandCheckIn(t, "1", t.TempDir(), `echo hi > .env`))[0]
	d := decodeDecision(t, resp)
	if !d.Blocked() {
		t.Fatalf("with a root, a redirect into .env must be refused; got %+v", d)
	}

	// A command with no redirections needs no root, and must still be answered.
	// The refusal above is scoped to the case where a target actually had to be
	// resolved; widening it to every rootless command would refuse the ordinary
	// plain-command check this surface exists to serve.
	resp = roundTrip(t, hostOpts(), commandCheck(t, "1", `git status`))[0]
	if !resp.OK {
		t.Fatalf("`git status` redirects nowhere, so no root is needed; it must be answered, "+
			"not refused: %+v", resp.Error)
	}
	if d := decodeDecision(t, resp); d.Blocked() {
		t.Fatalf("`git status` redirects nowhere and must not pick up the redirect rung: %+v", d)
	}
}

// A command that writes nothing must not pick up the redirect rung's refusal,
// and a legitimate redirect inside the project must still pass.
func TestCommandCheckDoesNotRefuseOrdinaryRedirects(t *testing.T) {
	root := t.TempDir()
	for _, command := range []string{
		`git status`,
		`git diff > patch.diff`,
		`echo hi > out/report.txt`,
	} {
		resp := roundTrip(t, hostOpts(), commandCheckIn(t, "1", root, command))[0]
		d := decodeDecision(t, resp)
		if d.Blocked() {
			t.Errorf("%q: refused (%s: %s); nothing here touches a protected path",
				command, d.Rule, d.Reason)
		}
	}
}

// Server.checkCommand must pass p.Root and a sibling hard-rule evaluator into
// gate.EvaluateRedirectsOpsInRoot so mutating a registered sibling git worktree
// is refused in host posture rather than silently allowed.
func TestHostPostureRefusesSiblingWorktreeMutations(t *testing.T) {
	base := t.TempDir()
	mainRoot := filepath.Join(base, "main")
	siblingRoot := filepath.Join(base, "wt-sibling")
	if err := os.MkdirAll(mainRoot, 0o750); err != nil {
		t.Fatal(err)
	}

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, out)
		}
	}

	runGit(mainRoot, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRoot, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(mainRoot, "add", "README.md")
	runGit(mainRoot, "commit", "-m", "init")
	runGit(mainRoot, "worktree", "add", "-b", "feat", siblingRoot)

	siblingArg := filepath.ToSlash(siblingRoot)
	for _, tc := range []struct {
		cmd  string
		rule policy.RuleID
	}{
		{"git -C " + siblingArg + " reset --hard HEAD~1", policy.RuleCommandSubstitution},
		{"git -C ../wt-sibling reset --hard HEAD~1", policy.RuleCommandSubstitution},
		{"git -C ../wt-sibling checkout -- .env", policy.RuleSecretPath},
	} {
		resp := roundTrip(t, hostOpts(), commandCheckIn(t, "1", mainRoot, tc.cmd))[0]
		d := decodeDecision(t, resp)
		if !d.Blocked() || d.Severity != policy.Hard || d.Rule != tc.rule {
			t.Errorf("%q = %s/%s/%s (%s); want hard %s",
				tc.cmd, d.Action, d.Rule, d.Severity, d.Reason, tc.rule)
		}
	}

	// Read-only inspection of the sibling worktree stays allowed.
	resp := roundTrip(t, hostOpts(), commandCheckIn(t, "1", mainRoot, "git -C "+siblingArg+" status"))[0]
	if d := decodeDecision(t, resp); d.Blocked() {
		t.Errorf("read-only sibling git status was refused: %s/%s (%s)", d.Action, d.Rule, d.Reason)
	}
}
