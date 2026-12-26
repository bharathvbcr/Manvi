package serve

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

const (
	hostTestOID  = "0123456789abcdef0123456789abcdef01234567"
	hostTestOID2 = "89abcdef0123456789abcdef0123456789abcdef"
)

// hostLine renders argv the way Waylode's render_command does.
func hostLine(argv []string) string {
	words := make([]string, len(argv))
	for i, word := range argv {
		if word != "" && !strings.ContainsAny(word, " \t\n'\"\\$`!*?[]{}()<>|&;#~:=") {
			words[i] = word
			continue
		}
		words[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
	}
	return strings.Join(words, " ")
}

func judgeCommand(t *testing.T, opts Options, p CommandCheckParams) policy.Decision {
	t.Helper()
	return decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, p))[0])
}

func marked(root string, argv ...string) CommandCheckParams {
	argv = append([]string{"git"}, argv...)
	return CommandCheckParams{Command: hostLine(argv), Root: root, HostArgv: argv}
}

func unmarked(p CommandCheckParams) CommandCheckParams {
	p.HostArgv = nil
	return p
}

// A command the host built is allowed as a host action. The same line without
// the marker is refused outright, as it was before there was a marker.
func TestAHostCommandIsAllowedOnlyWhenMarked(t *testing.T) {
	root := t.TempDir()
	wild := "c*.txt"
	if runtime.GOOS == "windows" {
		wild = "c[1].txt" // no Windows file name can hold a *, so the gate refuses one
	}
	host := Options{HardRules: true, Posture: PostureHost}
	for _, argv := range [][]string{
		{"worktree", "add", "-b", "feat/x", filepath.Join(filepath.Dir(root), "wt")},
		{"worktree", "remove", "--force", filepath.Join(root, ".gitpulse", "worktrees", "a")},
		{"worktree", "remove", filepath.Join(root, ".gitpulse", "worktrees", "a")},
		{"worktree", "remove", "--", filepath.Join(filepath.Dir(root), "repo.pr-7")},
		{"update-ref", "refs/heads/pr/7", hostTestOID, strings.Repeat("0", 40)},
		{"update-ref", "-d", "refs/gitpulse/pr-heads/7-4242-0"},
		{"update-ref", "refs/waylode/retired/race-1/cand-2/1", hostTestOID, strings.Repeat("0", 40)},
		{"update-ref", "refs/waylode/handoffs/ho-1", hostTestOID, strings.Repeat("0", 40)},
		{"merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", hostTestOID, hostTestOID2},
		{"commit-tree", hostTestOID, "-p", hostTestOID, "-m", "It's $(done)"},
		{"update-ref", "refs/heads/main", hostTestOID, hostTestOID2},
		{"stash", "push", "-m", "wip", "--", ":(literal)a b.txt"},
		{"config", "--local", "user.name", "Ann O'Neil"},
		{"push", "--force-with-lease", "--force-if-includes", "origin", "feature"},
		{"push", "origin", "--delete", "feature"},
		{"restore", "--source", hostTestOID, "--", ":(literal)a.txt"},
		{"restore", "--source", hostTestOID + "^", "--", ":(literal)docs/[a] *.md"},
		{"restore", "--", ":(literal)docs/[a] *.md"},
		{"checkout", "--ours", "--", ":(literal)a b.txt", ":(literal)" + wild},
		{"checkout", "--theirs", "--", ":(literal)a.txt"},
		{"rm", "-f", "--", ":(literal)a.txt"},
		{"clean", "-f", "-d", "-q", "--", ":(literal)a.txt"},
		{"read-tree", "--reset", "-u", "refs/gitpulse/turns/k/1"},
		{"read-tree", "-m", "-u", hostTestOID, hostTestOID2},
		{"stash", "apply", "--index", hostTestOID},
		{"update-ref", "--stdin"},
		{"replay", "--ref-action=print", "--onto", hostTestOID, hostTestOID2 + "..refs/heads/feat/x"},
		{"am", "--abort"},
		{"am", "--continue"},
		{"am", "--skip"},
		{"update-ref", "--no-deref", "-d", "refs/stash", hostTestOID},
		{"stash", "store", "-m", "On main: it's $(half) done", hostTestOID},
		{"stash", "push", "--staged", "-m", "--all: it's $(half) done"},
	} {
		p := marked(root, argv...)
		d := judgeCommand(t, host, p)
		if d.Action != policy.Allow || !strings.HasPrefix(d.Demoted, "host action: ") || !strings.HasPrefix(d.Reason, "Host command (") {
			t.Errorf("%s: marked: %+v", p.Command, d)
		}
		if d := judgeCommand(t, host, unmarked(p)); d.Action != policy.Deny || d.Severity != policy.Hard {
			t.Errorf("%s: unmarked: %+v", p.Command, d)
		}
	}
}

// A marked request that fits no shape, or whose argv is not its line, gets the
// answer the line gets with no marker: same action, rule, severity and reason.
func TestAMarkerThatDoesNotFitChangesNothing(t *testing.T) {
	root := t.TempDir()
	host := Options{HardRules: true, Posture: PostureHost}
	for _, p := range []CommandCheckParams{
		marked(root, "stash", "clear"),
		marked(root, "stash", "clear", "stash@{0}"),
		marked(root, "update-ref", "--no-deref", "-d", "refs/stash"),
		marked(root, "update-ref", "-d", "refs/stash", hostTestOID),
		marked(root, "update-ref", "--no-deref", "-d", "refs/stash", strings.Repeat("0", 40)),
		marked(root, "update-ref", "--no-deref", "-d", "refs/stash", hostTestOID[:12]),
		marked(root, "update-ref", "-d", "refs/heads/feature", hostTestOID),
		marked(root, "-c", "core.hooksPath=/dev/null", "update-ref", "--no-deref", "-d", "refs/stash", hostTestOID),
		marked(root, "stash", "clear", "--"),
		marked(root, "-c", "core.hooksPath=/dev/null", "stash", "clear"),
		marked(root, "stash", "push", "--staged"),
		marked(root, "stash", "push", "-m", "x", "--staged"),
		marked(root, "stash", "push", "--staged", "-u", "-m", "x"),
		marked(root, "stash", "push", "--staged", "--keep-index", "-m", "x"),
		marked(root, "stash", "push", "--staged", "-m", "x", "--", ":(literal)a.txt"),
		marked(root, "stash", "push", "--staged", "-m", "x", "--pathspec-from-file=x"),
		marked(root, "-c", "core.hooksPath=/dev/null", "stash", "push", "--staged", "-m", "x"),
		marked(root, "stash", "store", hostTestOID),
		marked(root, "stash", "store", "-q", "-m", "x", hostTestOID),
		marked(root, "stash", "store", hostTestOID, "-m", "x"),
		marked(root, "stash", "store", "-m", "x", hostTestOID, hostTestOID2),
		marked(root, "stash", "store", "-m", "x", hostTestOID[:12]),
		marked(root, "stash", "store", "-m", "x", "stash@{0}"),
		marked(root, "stash", "store", "-m", "x", "main"),
		marked(root, "-c", "core.hooksPath=/dev/null", "stash", "store", "-m", "x", hostTestOID),
		marked(root, "worktree", "move", "--force", "/tmp/x", "/tmp/y"),
		marked(root, "worktree", "move", "/tmp/x"),
		marked(root, "worktree", "move", "x", "y"),
		marked(root, "worktree", "repair", "--relative-paths"),
		marked(root, "worktree", "repair", "."),
		marked(root, "replay", "--onto", hostTestOID, hostTestOID2+"..refs/heads/feat/x"),
		marked(root, "replay", "--ref-action=print", "--contained", "--onto", hostTestOID, hostTestOID2+"..refs/heads/feat/x"),
		marked(root, "am", "--quit"),
		marked(root, "am", "--continue", "patch.mbox"),
		marked(root, "update-ref", "refs/tags/v1", hostTestOID),
		marked(root, "push", "--force", "origin", "feature"),
		marked(root, "push", "--force-with-lease", "--force-if-includes", "origin", "main"),
		marked(root, "push", "origin", "--delete", "master"),
		marked(root, "worktree", "add", "--force", "/tmp/x"),
		marked(root, "config", "--local", "core.hooksPath", "/dev/null"),
		marked(root, "-c", "core.hooksPath=/dev/null", "stash", "create"),
		marked(root, "status"),
		{Command: "git stash clear", Root: root, HostArgv: []string{"git", "stash", "create"}},
		{Command: "git stash create; rm -rf /", Root: root, HostArgv: []string{"git", "stash", "create"}},
		{Command: "git stash create > .env", Root: root, HostArgv: []string{"git", "stash", "create"}},
		{Command: "GIT_DIR=/x git stash create", Root: root, HostArgv: []string{"git", "stash", "create"}},
		{Command: "GIT_DIR=/x git stash clear", Root: root, HostArgv: []string{"git", "stash", "clear"}},
		{Command: "GIT_COMMON_DIR=/x git worktree repair", Root: root, HostArgv: []string{"git", "worktree", "repair"}},
		{Command: "git stash clear; git stash clear", Root: root, HostArgv: []string{"git", "stash", "clear"}},
		{Command: "git stash clear", HostArgv: []string{"git", "stash", "clear"}},
		{Command: "git update-ref --no-deref -d refs/stash " + hostTestOID, HostArgv: []string{"git", "update-ref", "--no-deref", "-d", "refs/stash", hostTestOID}},
		{Command: "git update-ref --no-deref -d refs/stash " + hostTestOID, Root: root, HostArgv: []string{"git", "update-ref", "--no-deref", "-d", "refs/stash", hostTestOID2}},
		{Command: "GIT_DIR=/x git update-ref --no-deref -d refs/stash " + hostTestOID, Root: root, HostArgv: []string{"git", "update-ref", "--no-deref", "-d", "refs/stash", hostTestOID}},
		{Command: "GIT_DIR=/x git stash push --staged -m x", Root: root, HostArgv: []string{"git", "stash", "push", "--staged", "-m", "x"}},
		{Command: "git stash push --staged -m x", Root: root, HostArgv: []string{"git", "stash", "push", "--staged", "-m", "y"}},
		{Command: "GIT_DIR=/x git stash store -m x " + hostTestOID, Root: root, HostArgv: []string{"git", "stash", "store", "-m", "x", hostTestOID}},
		{Command: "git stash store -m x " + hostTestOID, Root: root, HostArgv: []string{"git", "stash", "store", "-m", "x", hostTestOID2}},
		{Command: "sh -c 'git stash create'", Root: root, HostArgv: []string{"git", "stash", "create"}},
		{Command: "git stash create", Root: root, HostArgv: []string{"git stash create"}},
		{Command: "git stash create", HostArgv: []string{"git", "stash", "create"}},
	} {
		got, want := judgeCommand(t, host, p), judgeCommand(t, host, unmarked(p))
		if got.Action != want.Action || got.Rule != want.Rule || got.Severity != want.Severity ||
			got.Reason != want.Reason || got.Demoted != want.Demoted {
			t.Errorf("%s: marked %+v, unmarked %+v", p.Command, got, want)
		}
	}
}

// A worktree is moved and repaired in a real repository, since what is on disk
// decides. The line without the marker is refused whatever is there.
func TestAHostMovesAndRepairsOnlyItsOwnWorktrees(t *testing.T) {
	host := Options{HardRules: true, Posture: PostureHost}
	repository := func() (root, linked string) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root, linked = filepath.Join(base, "repo"), filepath.Join(base, "linked")
		for _, args := range [][]string{
			{"init", "-q", "-b", "main", root},
			{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "x"},
			{"-C", root, "worktree", "add", "-q", "--detach", linked},
		} {
			if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %q: %v: %s", args, err, out)
			}
		}
		return root, linked
	}
	root, linked := repository()
	stranger, strangers := repository()
	base := filepath.Dir(root)
	free, there := filepath.Join(base, "moved"), filepath.Join(base, "there")
	if err := os.Mkdir(there, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		argv    []string
		allowed bool
	}{
		{[]string{"worktree", "move", linked, free}, true},
		{[]string{"worktree", "repair"}, true},
		{[]string{"worktree", "repair", linked}, true},
		{[]string{"worktree", "move", root, free}, false},
		{[]string{"worktree", "move", strangers, free}, false},
		{[]string{"worktree", "move", linked, there}, false},
		{[]string{"worktree", "move", linked, filepath.Join(root, ".git", "x")}, false},
		{[]string{"worktree", "move", linked, filepath.Join(root, ".devcouncil", "x")}, false},
		{[]string{"worktree", "repair", strangers}, false},
		{[]string{"worktree", "repair", stranger}, false},
		{[]string{"worktree", "repair", linked, strangers}, false},
	} {
		p := marked(root, tt.argv...)
		d := judgeCommand(t, host, p)
		if !strings.HasPrefix(d.Reason, "Host command (") || d.Blocked() == tt.allowed || d.Blocked() && d.Severity != policy.Hard {
			t.Errorf("%s: marked: %+v, want allowed=%v", p.Command, d, tt.allowed)
		}
		if d := judgeCommand(t, host, unmarked(p)); d.Action != policy.Deny || d.Severity != policy.Hard {
			t.Errorf("%s: unmarked: %+v", p.Command, d)
		}
	}
}

func TestAHostCommandKeepsEveryOtherRule(t *testing.T) {
	root := t.TempDir()
	host := Options{HardRules: true, Posture: PostureHost}
	with := func(p CommandCheckParams, change func(*CommandCheckParams)) CommandCheckParams {
		change(&p)
		return p
	}
	stash := marked(root, "stash", "create")
	tests := []struct {
		name string
		opts Options
		p    CommandCheckParams
		rule policy.RuleID
	}{
		{"credential", host, marked(root, "stash", "push", "--", ":(literal).env"), policy.RuleSecretPath},
		{"restricted", host, marked(root, "clean", "-f", "-d", "-q", "--", ":(literal).git"), policy.RuleRestrictedPath},
		{"outside the root", host, marked(root, "rm", "-f", "--", ":(literal)../x"), policy.RuleOutsideRoot},
		{"worktree over the store", host, marked(root, "worktree", "add", filepath.Join(root, ".devcouncil", "x")), policy.RuleRestrictedPath},
		{"forbidden by the task", host, with(marked(root, "rm", "-f", "--", ":(literal)locked/a"), func(p *CommandCheckParams) {
			p.Scope = &HostScope{TaskID: "t", ForbiddenChanges: []string{"locked/**"}}
		}), policy.RuleForbiddenChange},
		{"outside the plan", host, with(marked(root, "rm", "-f", "--", ":(literal)other/a"), func(p *CommandCheckParams) {
			p.Scope = &HostScope{TaskID: "t", PlannedFiles: []string{"src/**"}}
		}), policy.RuleUnplannedScope},
		{"allowlist enforced", host, with(stash, func(p *CommandCheckParams) { p.EnforceAllowlist = true }), policy.RuleCommandNotAllowed},
		{"no lease", Options{HardRules: true, Posture: PostureDevCouncil}, stash, policy.RuleCommandNoLease},
		{"secret gate", host, with(stash, func(p *CommandCheckParams) { p.SecretGate = &SecretGateReport{Status: "blocked"} }), policy.RuleSecretPath},
		{"pinned push", host, with(marked(root, "push", "origin", "--delete", "feature"), func(p *CommandCheckParams) {
			p.AllowedPushBranch = "other"
		}), RuleBranchPinnedPush},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if d := judgeCommand(t, tt.opts, tt.p); d.Action != policy.Deny || d.Rule != tt.rule {
				t.Errorf("got %+v, want a refusal by %s", d, tt.rule)
			}
		})
	}
}

// The literal prefix is stripped before a path is judged, and no other magic is
// a shape: with or without the marker, one bad path refuses the whole line.
func TestAMarkedPathspecIsJudgedByItsRealPath(t *testing.T) {
	root := t.TempDir()
	host := Options{HardRules: true, Posture: PostureHost}
	many := make([]string, 200)
	for i := range many {
		many[i] = fmt.Sprintf(":(literal)src/%d *.rs é 名", i)
	}
	rm := []string{"rm", "-f", "--"}
	if d := judgeCommand(t, host, marked(root, append(slices.Clone(rm), many...)...)); d.Action != policy.Allow {
		t.Errorf("many good paths: %+v", d)
	}
	for _, bad := range []string{":(literal).env", ":(literal)keys/id_rsa", ":(literal).git/config",
		":(glob)src/**", ":(top)src", ":(literal,icase)src", ":/", ":!src", "../x", ".env"} {
		for _, argv := range [][]string{
			append(slices.Clone(rm), bad),
			slices.Concat(rm, many, []string{bad, ":(literal)z"}),
			{"clean", "-f", "-d", "-q", "--", bad},
			{"restore", "--source", hostTestOID, "--", bad},
		} {
			if d := judgeCommand(t, host, marked(root, argv...)); d.Action != policy.Deny || d.Severity != policy.Hard {
				t.Errorf("%s with %q: %+v", argv[0], bad, d)
			}
		}
	}
}

// Staging, plain removal and a ref-to-ref fetch are lines the host runs that
// need no marker: the ordinary rules leave them to the posture.
func TestTheHostsPlainLinesNeedNoMarker(t *testing.T) {
	root := t.TempDir()
	host := Options{HardRules: true, Posture: PostureHost}
	names := []string{"src/a b.rs", "docs/*.md", "nöté/名前.txt", "it's"}
	literal := make([]string, 0, len(names)+124)
	for _, name := range names {
		literal = append(literal, ":(literal)"+name)
	}
	for i := range 124 {
		names = append(names, fmt.Sprintf("src/file %d.rs", i))
		literal = append(literal, fmt.Sprintf(":(literal)src/file %d.rs", i))
	}
	for _, argv := range [][]string{
		slices.Concat([]string{"add", "--"}, literal),
		slices.Concat([]string{"add", "--"}, names),
		slices.Concat([]string{"rm", "-f", "--"}, names[:64]),
		{"fetch", "origin", "refs/heads/main:refs/heads/main"},
		{"fetch", "origin", "refs/heads/feat/x:refs/heads/feat/local"},
		{"fetch", "origin", "refs/heads/feat/x:refs/heads/main"},
		{"fetch", "origin", "refs/heads/feat/x:refs/heads/master"},
	} {
		p := marked(root, argv...)
		if d := judgeCommand(t, host, unmarked(p)); d.Action != policy.Allow || d.Rule != policy.RuleCommandNotAllowed {
			t.Errorf("%.100s: %+v", p.Command, d)
		}
		if d := judgeCommand(t, host, p); d.Action != policy.Allow || strings.HasPrefix(d.Demoted, "host action") {
			t.Errorf("%.100s: a marker nobody needed changed the answer: %+v", p.Command, d)
		}
	}
	if d := judgeCommand(t, host, unmarked(marked(root, "rm", "-f", "--", "a", ".env"))); d.Rule != policy.RuleSecretPath {
		t.Errorf("a credential among plain paths: %+v", d)
	}
}

// Every shape that takes a list of paths takes a long one. The words of a host
// command are bounded by the request, not by how many files the gate names.
func TestAHostCommandMayNameManyPaths(t *testing.T) {
	root := t.TempDir()
	host := Options{HardRules: true, Posture: PostureHost}
	for _, shape := range [][]string{
		{"checkout", "--ours", "--"},
		{"checkout", "--theirs", "--"},
		{"rm", "-f", "--"},
		{"rm", "-r", "-q", "--"},
		{"stash", "push", "--"},
		{"stash", "push", "-u", "-m", "wip", "--"},
		{"sparse-checkout", "set", "--cone", "--"},
	} {
		for _, count := range []int{64, 65, 128} {
			argv := slices.Clone(shape)
			for i := range count {
				name := fmt.Sprintf("src/%d", i)
				if shape[0] != "sparse-checkout" {
					name = ":(literal)" + name + " *.rs"
				}
				argv = append(argv, name)
			}
			if d := judgeCommand(t, host, marked(root, argv...)); d.Action != policy.Allow || !strings.HasPrefix(d.Demoted, "host action: ") {
				t.Errorf("%v with %d paths: %+v", shape, count, d)
			}
			argv[len(argv)-1] = strings.Replace(argv[len(argv)-1], fmt.Sprintf("src/%d", count-1), ".env", 1)
			if shape[0] != "sparse-checkout" {
				argv[len(argv)-1] = ":(literal).env"
			}
			if d := judgeCommand(t, host, marked(root, argv...)); d.Action != policy.Deny || d.Rule != policy.RuleSecretPath {
				t.Errorf("%v with %d paths and a credential last: %+v", shape, count, d)
			}
		}
	}
}

// The gate names at most 64 files a plain command writes, and refuses a line
// with more. A host that needs a longer one spells its paths :(literal), which
// a shape judges one by one.
func TestAPlainRemovalOfMoreFilesThanTheGateNamesIsRefused(t *testing.T) {
	root := t.TempDir()
	host := Options{HardRules: true, Posture: PostureHost}
	plain, literal := []string{"rm", "-f", "--"}, []string{"rm", "-f", "--"}
	for i := range 65 {
		plain = append(plain, fmt.Sprintf("src/%d.rs", i))
		literal = append(literal, fmt.Sprintf(":(literal)src/%d.rs", i))
	}
	if d := judgeCommand(t, host, marked(root, plain...)); d.Action != policy.Deny || d.Rule != policy.RuleCommandSubstitution {
		t.Errorf("65 plain files: %+v", d)
	}
	if d := judgeCommand(t, host, marked(root, literal...)); d.Action != policy.Allow {
		t.Errorf("65 literal files: %+v", d)
	}
}

// An org bundle's allowed_commands and forbidden_changes bind a host command as
// they bind any other: listed it passes, unlisted it does not.
func TestAHostCommandMeetsTheOrgBundle(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	bundle := `{"execution_policy":{"id":"ent","name":"Ent","version":"1.0.0",` +
		`"allowed_commands":["git stash create","git rm *"],"forbidden_changes":["infra/**"]}}`
	sum, sig := signPolicyBundleForTest(t, priv, "sp", 1, bundle)
	apply, err := json.Marshal(PolicyBundleVerifyAndApplyParams{SpaceID: "sp", Version: 1, SignerDeviceID: "d",
		PinnedPublicKeyB64: base64.StdEncoding.EncodeToString(pub), SignatureB64: sig, SHA256: sum, BundleJSON: bundle})
	if err != nil {
		t.Fatal(err)
	}
	responses := roundTrip(t, Options{HardRules: true, Posture: PostureHost},
		Request{ID: "0", Op: OpPolicyBundleVerifyAndApply, Params: apply},
		commandCheckWith(t, marked(root, "stash", "create")),
		commandCheckWith(t, marked(root, "stash", "pop", "stash@{0}")),
		commandCheckWith(t, marked(root, "rm", "-f", "--", ":(literal)infra/a.tf")),
	)
	if !responses[0].OK {
		t.Fatalf("bundle: %+v", responses[0].Error)
	}
	if d := decodeDecision(t, responses[1]); d.Action != policy.Allow {
		t.Errorf("a listed host command: %+v", d)
	}
	if d := decodeDecision(t, responses[2]); d.Action != policy.Deny {
		t.Errorf("an unlisted host command: %+v", d)
	}
	if d := decodeDecision(t, responses[3]); d.Action != policy.Deny || d.Rule != policy.RuleOrgForbiddenChange {
		t.Errorf("a path the bundle forbids: %+v", d)
	}
}

// A bundle that forbids the directory landings are tested in stops the checkout
// there, however it spells the directory and whichever checkout asks.
func TestTheOrgBundleOutranksTheVerifyCheckout(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, linked := filepath.Join(base, "repo"), filepath.Join(base, "linked")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", root},
		{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", root, "worktree", "add", "-q", "--detach", linked},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil { // #nosec G204 -- fixed git binary, arguments from this test
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
	}
	add := []string{"worktree", "add", "--detach",
		filepath.Join(root, ".git", "gitpulse", "verify-scratch", "worktree"), hostTestOID}
	for _, tt := range []struct {
		forbidden string
		refused   bool
	}{
		{"infra/**", false},
		{"**/.git/**", true},
		{".git/gitpulse/**", true},
		{filepath.ToSlash(root) + "/.git/**", true},
		{filepath.ToSlash(base) + "/**", true},
	} {
		list, err := json.Marshal([]string{tt.forbidden})
		if err != nil {
			t.Fatal(err)
		}
		bundle := `{"execution_policy":{"id":"ent","name":"Ent","version":"1.0.0","forbidden_changes":` + string(list) + `}}`
		sum, sig := signPolicyBundleForTest(t, priv, "sp", 1, bundle)
		apply, err := json.Marshal(PolicyBundleVerifyAndApplyParams{SpaceID: "sp", Version: 1, SignerDeviceID: "d",
			PinnedPublicKeyB64: base64.StdEncoding.EncodeToString(pub), SignatureB64: sig, SHA256: sum, BundleJSON: bundle})
		if err != nil {
			t.Fatal(err)
		}
		responses := roundTrip(t, Options{HardRules: true, Posture: PostureHost},
			Request{ID: "0", Op: OpPolicyBundleVerifyAndApply, Params: apply},
			commandCheckWith(t, marked(root, add...)), commandCheckWith(t, marked(linked, add...)))
		if !responses[0].OK {
			t.Fatalf("%s: %+v", tt.forbidden, responses[0].Error)
		}
		for i, asked := range []string{root, linked} {
			d := decodeDecision(t, responses[i+1])
			if refused := d.Rule == policy.RuleOrgForbiddenChange && d.Severity == policy.Hard; refused != tt.refused || d.Blocked() != tt.refused {
				t.Errorf("%s from %s: %+v", tt.forbidden, asked, d)
			}
		}
	}
}

// The org bundle's list is read the same way for a file a host command writes,
// for a folder that holds a listed file, and for a restored checkpoint. A bundle
// that also allows commands has the line judged twice, with the same answers.
func TestTheOrgBundleCoversEveryFileAHostCommandWrites(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil { // #nosec G204 -- fixed git binary, arguments from this test
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
	}
	const checkpoint = "refs/gitpulse/turns/claude/s1/1"
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "saved")
	git("update-ref", checkpoint, "HEAD")
	if err := os.Mkdir(filepath.Join(root, "infra"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "infra", "k"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "later")
	commands := [][]string{
		{"restore", "--source", hostTestOID, "--", ":(literal)infra/k"},
		{"rm", "-r", "-q", "--", ":(literal)infra"},
		{"clean", "-f", "-d", "-q", "--", ":(literal)infra"},
		{"read-tree", "--reset", "-u", checkpoint},
	}
	for _, tt := range []struct {
		forbidden string
		allowed   string
		refused   bool
	}{
		{"infra/k", "", true},
		{"infra/k", `"allowed_commands":["git *"],`, true},
		{"**/k", "", true},
		{filepath.ToSlash(root) + "/infra/**", "", true},
		{"docs/**", "", false},
		{"docs/**", `"allowed_commands":["git *"],`, false},
	} {
		list, err := json.Marshal([]string{tt.forbidden})
		if err != nil {
			t.Fatal(err)
		}
		bundle := `{"execution_policy":{"id":"ent","name":"Ent","version":"1.0.0",` + tt.allowed + `"forbidden_changes":` + string(list) + `}}`
		sum, sig := signPolicyBundleForTest(t, priv, "sp", 1, bundle)
		apply, err := json.Marshal(PolicyBundleVerifyAndApplyParams{SpaceID: "sp", Version: 1, SignerDeviceID: "d",
			PinnedPublicKeyB64: base64.StdEncoding.EncodeToString(pub), SignatureB64: sig, SHA256: sum, BundleJSON: bundle})
		if err != nil {
			t.Fatal(err)
		}
		requests := []Request{{ID: "0", Op: OpPolicyBundleVerifyAndApply, Params: apply}}
		for _, command := range commands {
			requests = append(requests, commandCheckWith(t, marked(root, command...)))
		}
		responses := roundTrip(t, Options{HardRules: true, Posture: PostureHost}, requests...)
		if !responses[0].OK {
			t.Fatalf("%s: %+v", tt.forbidden, responses[0].Error)
		}
		for i, command := range commands {
			d := decodeDecision(t, responses[i+1])
			if refused := d.Rule == policy.RuleOrgForbiddenChange && d.Severity == policy.Hard; refused != tt.refused || d.Blocked() != tt.refused {
				t.Errorf("%s with %q: %+v", tt.forbidden, command, d)
			}
		}
	}
}

// The field is a list of words. Anything else is a bad request, not a request
// with no marker.
func TestAMalformedHostArgvIsABadRequest(t *testing.T) {
	for _, argv := range []string{`"git stash create"`, `{"0":"git"}`, `[1]`, `[["git"]]`, `true`} {
		var in bytes.Buffer
		in.WriteString(`{"id":"1","op":"policy.check.command","params":{"command":"git stash create","root":"/x","host_argv":` + argv + "}}\n")
		if resp := runLines(t, Options{HardRules: true, Posture: PostureHost}, in.String())[0]; resp.OK {
			t.Errorf("host_argv %s was accepted: %s", argv, resp.Result)
		}
	}
	argv := slices.Repeat([]string{"x"}, 3)
	if d := judgeCommand(t, Options{HardRules: true, Posture: PostureHost}, CommandCheckParams{Command: "", Root: "/x", HostArgv: argv}); d.Rule != policy.RuleCommandEmpty {
		t.Errorf("an empty command: %+v", d)
	}
}
