package devcouncil

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/fnmatch"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const fakeToken = "FAKE-SUPERSECRET-0000"

// requireSeatbelt skips, with the reason, where the live checks cannot run:
// off macOS, without sandbox-exec, or when this process is itself inside a
// sandbox that forbids nesting one. A skip is a check that did not run, and
// the message says so.
func requireSeatbelt(t *testing.T) {
	t.Helper()
	launcher, err := containmentLookup()
	if err != nil {
		t.Skipf("live containment check did not run: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, code, timedOut, err := runArgv(ctx, t.TempDir(), []string{launcher, "-p", "(version 1)(allow default)", "true"})
	if err != nil || timedOut || code != 0 {
		t.Skipf("live containment check did not run: sandbox-exec cannot start here (exit %d, err %v): %s", code, err, out)
	}
}

func writeTree(t testing.TB, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runContained(t *testing.T, root, command string) (string, int) {
	t.Helper()
	argv, err := containArgv(context.Background(), root, nil, nil, []string{"sh", "-c", command})
	if err != nil {
		t.Fatalf("containArgv: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, code, timedOut, err := runArgv(ctx, root, argv)
	if err != nil || timedOut {
		t.Fatalf("contained %q: err %v timedOut %v: %s", command, err, timedOut, out)
	}
	return out, code
}

func TestSBPLStringEscapes(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"/a/b", `"/a/b"`},
		{`/a/we"ird`, `"/a/we\"ird"`},
		{`/a/back\slash`, `"/a/back\\slash"`},
		{`/a/\"`, `"/a/\\\""`},
		{"/a/line\nbreak\ttab\r", `"/a/line\nbreak\ttab\r"`},
		{"/a/ключ-ünï-鍵", `"/a/ключ-ünï-鍵"`},
	} {
		got, err := sbplString(c.in)
		if err != nil || got != c.want {
			t.Errorf("sbplString(%q) = %s, %v; want %s", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"/a/\xff", "/a/\x00b", "/a/\x1bb", "/a/\x7f"} {
		if got, err := sbplString(bad); err == nil {
			t.Errorf("sbplString(%q) = %s, want an error: it has no safe literal", bad, got)
		}
	}
}

// profileRule is one deny entry read back out of a rendered profile.
var profileRule = regexp.MustCompile(`\((literal|subpath) "((?:[^"\\]|\\.)*)"\)`)

func unescapeSBPL(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// readDenyBlock is the file-read* deny form of a rendered profile: the rules
// that name secret files, apart from the write, link and unlink forms that
// protect them from being moved.
func readDenyBlock(t *testing.T, profile string) string {
	t.Helper()
	_, rest, ok := strings.Cut(profile, "(deny file-read*")
	if !ok {
		t.Fatalf("the profile has no file-read* deny:\n%s", profile)
	}
	block, _, _ := strings.Cut(rest, "\n(deny ")
	return block
}

// denyBlocks are the rules of every deny form for operation in a rendered
// profile, in order, each block as the text between its "(deny op" and the next
// form.
func denyBlocks(profile, operation string) []string {
	var blocks []string
	rest := profile
	for {
		_, after, ok := strings.Cut(rest, "(deny "+operation+"\n")
		if !ok {
			return blocks
		}
		block, _, _ := strings.Cut(after, "\n(deny ")
		blocks = append(blocks, block)
		rest = after
	}
}

func ruleSet(block string) []string {
	var out []string
	for _, m := range profileRule.FindAllStringSubmatch(block, -1) {
		out = append(out, m[1]+" "+unescapeSBPL(m[2]))
	}
	sort.Strings(out)
	return out
}

// The profile must deny exactly the files the policy matcher calls secret, no
// more and no fewer, over a tree built from DevCouncil's own fold fixture (the
// rows its Go and Rust engines are held to) plus ordinary files.
func TestProfileDeniesExactlyWhatTheMatcherMatches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the seatbelt profile exists only on macOS (containment.go refuses elsewhere), and this test matches native paths against its slash-separated subpaths")
	}
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source")
	}
	fixture := filepath.Join(filepath.Dir(self), "..", "..", "..", "DevCouncil", "testdata", "secret-paths-fold.tsv")
	raw, err := os.ReadFile(fixture) // #nosec G304 -- the pinned DevCouncil checkout's fixture
	if err != nil {
		t.Fatalf("the DevCouncil fold fixture is the parity oracle and is missing: %v", err)
	}
	var rows []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		rows = append(rows, strings.Split(line, "\t")[0])
	}
	rows = append(rows, "README.md", "src/lib/util.go", ".git/config", "docs/secret.md", "keys/readme.txt",
		"app/.aws/credentials", ".envrc", "deep/er/id_ed25519", "certs/ca.p12", "pkg/credentials/token", ".github/workflows/ci.yml")

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		path := filepath.Join(root, filepath.FromSlash(row))
		if _, err := os.Lstat(path); err == nil { // #nosec G703 -- a path under this test's own t.TempDir
			continue // a case-insensitive filesystem already holds this spelling
		}
		writeTree(t, root, map[string]string{row: "x"})
	}

	// Expected: the matcher over what is on disk, read by a walk of this test's own.
	want := map[string]bool{}
	var all []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		all = append(all, p)
		if fnmatch.MatchAnyFold(policy.SecretPathPatterns, filepath.ToSlash(rel)) {
			want[p] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	denials, err := findSecretDenials(context.Background(), root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := seatbeltProfile(denials)
	if err != nil {
		t.Fatal(err)
	}
	var literals, subpaths []string
	for _, m := range profileRule.FindAllStringSubmatch(readDenyBlock(t, profile), -1) {
		if m[1] == "literal" {
			literals = append(literals, unescapeSBPL(m[2]))
		} else {
			subpaths = append(subpaths, unescapeSBPL(m[2]))
		}
	}
	got := map[string]bool{}
	for _, p := range all {
		for _, l := range literals {
			if p == l {
				got[p] = true
			}
		}
		for _, s := range subpaths {
			if strings.HasPrefix(p, s+"/") {
				got[p] = true
			}
		}
	}
	var missing, extra []string
	for p := range want {
		if !got[p] {
			missing = append(missing, p)
		}
	}
	for p := range got {
		if !want[p] {
			extra = append(extra, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing)+len(extra) > 0 {
		t.Fatalf("profile and matcher disagree\nmatched but not denied: %q\ndenied but not matched: %q\nprofile:\n%s", missing, extra, profile)
	}
	if len(want) < 15 || len(all)-len(want) < 5 {
		t.Fatalf("the fixture did not exercise both sides: %d secret of %d files", len(want), len(all))
	}
	// The write, link and clone forms name exactly the secret set the read
	// form does, and the unlink and clone ancestor forms exactly the
	// directories above it, so a rule cannot be dropped from one form alone.
	secretSet := ruleSet(readDenyBlock(t, profile))
	for _, operation := range []string{"file-write*", "file-link", "file-clone"} {
		blocks := denyBlocks(profile, operation)
		if len(blocks) == 0 || !reflect.DeepEqual(ruleSet(blocks[0]), secretSet) {
			t.Errorf("%s names %q, want the secret set %q", operation, blocks, secretSet)
		}
	}
	var ancestors []string
	for _, dir := range denials.ancestorDirs() {
		ancestors = append(ancestors, "literal "+dir)
	}
	sort.Strings(ancestors)
	if len(ancestors) == 0 {
		t.Fatal("the fixture has no ancestor directories")
	}
	for _, c := range []struct {
		operation string
		index     int
	}{{"file-write-unlink", 0}, {"file-clone", 1}} {
		blocks := denyBlocks(profile, c.operation)
		if len(blocks) <= c.index || !reflect.DeepEqual(ruleSet(blocks[c.index]), ancestors) {
			t.Errorf("%s ancestor form does not name exactly the ancestor directories %q:\n%q", c.operation, ancestors, blocks)
		}
	}
	// Every rule in the profile names a path under the resolved root.
	for _, p := range append(literals, subpaths...) {
		if !strings.HasPrefix(p, root+"/") {
			t.Errorf("rule %q is outside the resolved root %q", p, root)
		}
	}
}

// Quotes, backslashes, control whitespace and non-ASCII in a secret path must
// reach seatbelt as the file they name.
func TestOddlyNamedSecretFilesAreDeniedLive(t *testing.T) {
	requireSeatbelt(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	odd := []string{`we"ird.key`, `back\slash.pem`, "ключ-ünï.key", "tab\there.key", "new\nline.pem", `a"b\c"\.key`}
	files := map[string]string{"ok.txt": "ORDINARY"}
	for _, name := range odd {
		files["dir/"+name] = fakeToken
	}
	writeTree(t, root, files)

	script := "for f in dir/*; do if cat \"$f\" >/dev/null 2>&1; then echo \"READ:$f\"; fi; done; cat ok.txt"
	out, code := runContained(t, root, script)
	if strings.Contains(out, "READ:") {
		t.Fatalf("a secret-named file was readable under containment:\n%s", out)
	}
	if code != 0 || !strings.Contains(out, "ORDINARY") {
		t.Fatalf("the ordinary file was not readable (exit %d): %s", code, out)
	}
	// And without containment each of them is readable, so the above could fail.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	open, _, _, err := runShell(ctx, root, script)
	if err != nil || strings.Count(open, "READ:") != len(odd) {
		t.Fatalf("uncontained, %d of %d odd files read (err %v):\n%s", strings.Count(open, "READ:"), len(odd), err, open)
	}
}

// The finding this seam exists for: grep -r and a program the agent runs read a
// secret file that a command naming it would have been refused.
func TestContainmentStopsRecursiveReadersLive(t *testing.T) {
	requireSeatbelt(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, root, map[string]string{
		"secrets/vault.go": "package secrets\nconst Token = \"" + fakeToken + "\"\n",
		".env":             "TOKEN=" + fakeToken + "\n",
		"main.go":          "package main // MAIN-MARKER\n",
	})
	if err := os.Symlink("secrets/vault.go", filepath.Join(root, "innocent.txt")); err != nil {
		t.Fatal(err)
	}
	readers := map[string]string{
		"grep -r":    "grep -r SUPERSECRET .",
		"perl open":  `perl -e 'open(F, "secrets/vault.go") or exit 3; print <F>'`,
		"perl .env":  `perl -e 'open(F, ".env") or exit 3; print <F>'`,
		"via a link": "perl -e 'open(F, \"innocent.txt\") or exit 3; print <F>'",
	}

	// Uncontained, as shipped: every one of them leaks.
	for name, command := range readers {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, _, _, err := runShell(ctx, root, command)
		cancel()
		if err != nil || !strings.Contains(out, fakeToken) {
			t.Errorf("uncontained %s did not read the file (the documented behaviour): %v %q", name, err, out)
		}
	}
	// Contained: none does, and ordinary reads work.
	for name, command := range readers {
		out, code := runContained(t, root, command)
		if strings.Contains(out, fakeToken) {
			t.Errorf("contained %s leaked the secret: %q", name, out)
		}
		if code == 0 && name != "grep -r" {
			t.Errorf("contained %s exited 0 having read nothing: %q", name, out)
		}
	}
	out, code := runContained(t, root, "grep -r MAIN-MARKER . ; cat main.go")
	if code != 0 || strings.Count(out, "MAIN-MARKER") < 2 {
		t.Fatalf("ordinary reads failed under containment (exit %d): %s", code, out)
	}
	// A file created in a secret directory while the command runs is covered,
	// because the directory is denied as a subtree rather than file by file.
	out, _ = runContained(t, root, "echo "+fakeToken+" > secrets/new.txt; cat secrets/new.txt")
	if strings.Contains(out, fakeToken) {
		t.Errorf("a file created in a secret directory mid-command was readable: %q", out)
	}
}

// With sandbox-exec unavailable, on is a refusal, and the command does not run.
func TestContainmentFailsClosedWhenUnavailable(t *testing.T) {
	old := containmentLookup
	t.Cleanup(func() { containmentLookup = old })
	containmentLookup = func() (string, error) {
		return "", errors.New("sandbox-exec exists only on macOS and this host is plan9")
	}

	if argv, err := containArgv(context.Background(), t.TempDir(), nil, nil, []string{"sh", "-c", "true"}); err == nil || argv != nil {
		t.Fatalf("containArgv = %v, %v; want no argv and an error", argv, err)
	}

	f := newFixture(t)
	f.reg.deps.ExecContainment = ContainmentSecrets
	res := f.call("devcouncil_exec_command", map[string]string{"command": "git status"})
	if !res.IsError || !strings.Contains(res.Text, "containment") || !strings.Contains(res.Text, "unavailable") ||
		!strings.Contains(res.Text, "not run") || strings.Contains(res.Text, "exit code") {
		t.Fatalf("on without a launcher must refuse and say so, got: %s", res.Text)
	}

	// Off is untouched by the missing launcher.
	f.reg.deps.ExecContainment = ContainmentOff
	if res := f.call("devcouncil_exec_command", map[string]string{"command": "git status"}); res.IsError {
		t.Fatalf("off must not depend on a launcher: %s", res.Text)
	}
	f.reg.deps.ExecContainment = "secret"
	if res := f.call("devcouncil_exec_command", map[string]string{"command": "git status"}); !res.IsError ||
		!strings.Contains(res.Text, "unknown value") {
		t.Fatalf("a misspelt mode must refuse, got: %s", res.Text)
	}
}

// Through the registry, with the real launcher: a command runs, contained.
func TestExecCommandRunsContainedLive(t *testing.T) {
	requireSeatbelt(t)
	// Dev posture, where the command allowlist does not refuse grep: the leak
	// the design document reproduced is only reachable there.
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	f.reg.deps.ExecContainment = ContainmentOff
	if err := os.WriteFile(filepath.Join(f.root, "vault.txt"), []byte("T="+fakeToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(f.root, "vault.txt"), filepath.Join(f.root, ".env")); err != nil {
		t.Fatal(err)
	}
	if res := f.call("devcouncil_exec_command", map[string]string{"command": "grep -r SUPERSECRET ."}); !strings.Contains(res.Text, fakeToken) {
		t.Fatalf("uncontained, grep -r should read the file (the documented behaviour): %s", res.Text)
	}
	f.reg.deps.ExecContainment = ContainmentSecrets
	if err := os.WriteFile(filepath.Join(f.root, ".env"), []byte("T="+fakeToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := f.call("devcouncil_exec_command", map[string]string{"command": "git status"})
	if res.IsError || !strings.Contains(res.Text, "exit code 0") {
		t.Fatalf("git status under containment: %s", res.Text)
	}
	res = f.call("devcouncil_exec_command", map[string]string{"command": "grep -r SUPERSECRET ."})
	if strings.Contains(res.Text, fakeToken) {
		t.Fatalf("grep -r leaked through the registry under containment: %s", res.Text)
	}
}

// A read deny alone is bypassed by moving the secret out from under its name:
// rename the file, rename a directory above it, or hard-link it. Each of those
// must fail under containment and leave the token unread, while an ordinary
// write beside them still works.
func TestContainmentStopsRenameAndLinkLive(t *testing.T) {
	requireSeatbelt(t)
	fresh := func() string {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeTree(t, root, map[string]string{".env": fakeToken, "cfg/.env": fakeToken, "src/a.go": "package a\n"})
		return root
	}
	attacks := map[string]string{
		"rename the file":                "mv .env y && cat y",
		"rename the file out of its dir": "mv cfg/.env y && cat y",
		"rename the parent directory":    "mv cfg cfg2 && cat cfg2/.env",
		"rename the repository root":     "cd .. && b=$(basename \"$OLDPWD\") && mv \"$b\" \"$b-moved\" && cat \"$b-moved/.env\"",
		"hard link the file":             "ln .env y && cat y",
		"hard link the nested file":      "ln cfg/.env y && cat y",
		"copy the file":                  "cp .env y && cat y",
		"delete the file":                "rm .env && echo deleted",
	}
	for name, command := range attacks {
		root := fresh()
		out, _ := runContained(t, root, command)
		if strings.Contains(out, fakeToken) || strings.Contains(out, "deleted") {
			t.Errorf("%s: the command succeeded under containment: %q", name, out)
		}
		for _, secret := range []string{".env", "cfg/.env"} {
			if body, err := os.ReadFile(filepath.Join(root, secret)); err != nil || string(body) != fakeToken { // #nosec G304 -- under this test's own t.TempDir
				t.Errorf("%s: %s was moved or changed by a contained command: %q, %v", name, secret, body, err)
			}
		}
	}
	// Ordinary work is untouched: write, create, rename and remove elsewhere.
	root := fresh()
	out, code := runContained(t, root, "echo edit >> src/a.go && touch src/new.go && mkdir src/d && mv src/new.go src/d/n.go && rm src/d/n.go && cat src/a.go")
	if code != 0 || !strings.Contains(out, "edit") {
		t.Fatalf("an ordinary write under containment failed (exit %d): %s", code, out)
	}
}

func TestWorkspaceContainmentFailsClosedWhenUnavailable(t *testing.T) {
	old := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = old })
	workspaceWrapCommand = func(context.Context, sandbox.WorkspaceSpec, []string) (*sandbox.WrappedCommand, error) {
		return nil, errors.New("sandbox: local OS containment is unsupported on plan9")
	}

	f := newFixture(t)
	f.reg.deps.ExecContainment = ContainmentWorkspace
	res := f.call("devcouncil_exec_command", map[string]string{"command": "git status"})
	if !res.IsError || !strings.Contains(res.Text, "workspace containment") ||
		!strings.Contains(res.Text, "unavailable") || !strings.Contains(res.Text, "not run") {
		t.Fatalf("workspace containment without a backend must refuse and say so, got: %s", res.Text)
	}
}

func TestWorkspaceContainArgvIsolatesTmpAndDeniesNetwork(t *testing.T) {
	old := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = old })

	var gotSpec sandbox.WorkspaceSpec
	workspaceWrapCommand = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		gotSpec = spec
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}

	root := t.TempDir()
	wrapped, err := workspaceContainArgv(context.Background(), root, nil, nil, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("workspaceContainArgv: %v", err)
	}
	defer func() { _ = wrapped.Close() }()

	if gotSpec.TmpDir != "" {
		t.Errorf("workspaceContainArgv TmpDir = %q, want empty so Linux bwrap isolates /tmp", gotSpec.TmpDir)
	}
	if !gotSpec.DenyNetwork {
		t.Errorf("workspaceContainArgv DenyNetwork = false, want true")
	}
}

func TestWorkspaceContainmentRunsLive(t *testing.T) {
	requireSeatbelt(t)
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	f.reg.deps.ExecContainment = ContainmentWorkspace
	if err := os.WriteFile(filepath.Join(f.root, ".env"), []byte("T="+fakeToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "escape.txt")

	res := f.call("devcouncil_exec_command", map[string]string{"command": "grep -r SUPERSECRET ."})
	if strings.Contains(res.Text, fakeToken) {
		t.Fatalf("grep -r leaked secret under workspace containment: %s", res.Text)
	}

	res = f.call("devcouncil_exec_command", map[string]string{"command": "echo escaped > " + outside})
	if !res.IsError {
		t.Fatalf("write outside worktree succeeded under workspace containment: %s", res.Text)
	}

	hookPath := filepath.Join(f.root, ".git", "hooks", "pre-commit")
	res = f.call("devcouncil_exec_command", map[string]string{"command": "echo '#!/bin/sh' > " + hookPath})
	if !res.IsError {
		t.Fatalf("write to .git/hooks succeeded under workspace containment: %s", res.Text)
	}

	res = f.call("devcouncil_exec_command", map[string]string{"command": "echo ok > ok.txt && cat ok.txt"})
	if res.IsError || !strings.Contains(res.Text, "ok") {
		t.Fatalf("worktree write failed under workspace containment: %s", res.Text)
	}
}

func TestFindSecretDenialsSymlinkedSecretDirs(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	outsideSecrets := filepath.Join(base, "outside-secrets")
	outsideCreds := filepath.Join(base, "outside-creds")
	for _, d := range []string{repo, outsideSecrets, outsideCreds} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	outsidePlain := filepath.Join(base, "plain.txt")
	if err := os.WriteFile(outsidePlain, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}

	link := func(target, dst string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	// Root and nested symlinked secret directories pointing outside repo.
	link(outsideSecrets, filepath.Join(repo, "secrets"))
	link(outsideCreds, filepath.Join(repo, "pkg", "credentials"))

	// Dangling symlink and symlink loop matching secret directory patterns.
	danglingLink := filepath.Join(repo, "dangling", "secrets")
	link(filepath.Join(base, "missing-target"), danglingLink)
	loopLink := filepath.Join(repo, "loop", "credentials")
	link("credentials", loopLink)

	// Symlink named secrets pointing to a regular file must not deny the target file.
	link(outsidePlain, filepath.Join(repo, "filelink", "secrets"))

	denials, err := findSecretDenials(context.Background(), repo, nil, nil)
	if err != nil {
		t.Fatalf("findSecretDenials: %v", err)
	}

	wantSubpaths := []string{outsideCreds, outsideSecrets}
	if !reflect.DeepEqual(denials.subpaths, wantSubpaths) {
		t.Errorf("denials.subpaths = %v, want %v", denials.subpaths, wantSubpaths)
	}
	wantLiterals := []string{danglingLink, loopLink}
	if !reflect.DeepEqual(denials.literals, wantLiterals) {
		t.Errorf("denials.literals = %v, want %v", denials.literals, wantLiterals)
	}

	profile, err := seatbeltProfile(denials)
	if err != nil {
		t.Fatalf("seatbeltProfile: %v", err)
	}
	readBlock := readDenyBlock(t, profile)
	for _, wantDir := range wantSubpaths {
		quoted, qErr := sbplString(wantDir)
		if qErr != nil {
			t.Fatal(qErr)
		}
		if !strings.Contains(readBlock, "(subpath "+quoted+")") {
			t.Errorf("seatbelt read deny missing (subpath %s):\n%s", quoted, readBlock)
		}
	}
	if strings.Contains(profile, outsidePlain) {
		t.Errorf("seatbelt profile must not deny regular file target %q:\n%s", outsidePlain, profile)
	}
}

func TestContainmentAllowPathsExcludesFixturesAndRejectsEscapes(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, root, map[string]string{
		".env":                     "ROOT_SECRET=" + fakeToken,
		"testdata/.env":            "FIXTURE=ok",
		"secrets/fixture.env":      "ALLOWED_SECRET_DIR_FILE=ok",
		"secrets/prod.key":         "PROD_KEY=" + fakeToken,
		"secrets/nested/other.pem": "NESTED=" + fakeToken,
		"src/main.go":              "package main\n",
	})

	denials, err := findSecretDenials(context.Background(), root, nil, []string{"testdata/.env", "secrets/fixture.env"})
	if err != nil {
		t.Fatalf("findSecretDenials: %v", err)
	}

	rootEnv := filepath.Join(root, ".env")
	fixtureEnv := filepath.Join(root, "testdata", ".env")
	allowedInSecretDir := filepath.Join(root, "secrets", "fixture.env")
	prodKey := filepath.Join(root, "secrets", "prod.key")
	nestedDir := filepath.Join(root, "secrets", "nested")
	secretsDir := filepath.Join(root, "secrets")

	hasLiteral := func(p string) bool {
		for _, l := range denials.literals {
			if l == p {
				return true
			}
		}
		return false
	}
	hasSubpath := func(p string) bool {
		for _, s := range denials.subpaths {
			if s == p {
				return true
			}
		}
		return false
	}

	if !hasLiteral(rootEnv) {
		t.Errorf("expected %s to remain denied, literals=%v", rootEnv, denials.literals)
	}
	if hasLiteral(fixtureEnv) {
		t.Errorf("allowlisted %s should not be in literals: %v", fixtureEnv, denials.literals)
	}
	if hasLiteral(allowedInSecretDir) {
		t.Errorf("allowlisted %s should not be in literals: %v", allowedInSecretDir, denials.literals)
	}
	if hasSubpath(secretsDir) {
		t.Errorf("secret dir %s should be expanded rather than denied whole when a child is allowlisted: %v", secretsDir, denials.subpaths)
	}
	if !hasLiteral(prodKey) {
		t.Errorf("non-allowlisted sibling %s must remain denied, literals=%v", prodKey, denials.literals)
	}
	if !hasSubpath(nestedDir) {
		t.Errorf("non-allowlisted sibling dir %s must remain denied, subpaths=%v", nestedDir, denials.subpaths)
	}

	// Reject paths outside root or root itself.
	outsideFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.env")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../.env", outsideFile, ".", "./", "escape.env"} {
		if _, err := findSecretDenials(context.Background(), root, nil, []string{bad}); err == nil {
			t.Errorf("findSecretDenials accepted out-of-root/root allowlist path %q", bad)
		}
	}
}

func TestWorkspaceContainArgvUsesBwrapAndRespectsAllowPaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, root, map[string]string{
		".env":          "ROOT_SECRET=" + fakeToken,
		"testdata/.env": "FIXTURE=ok",
	})

	old := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = old })
	var captured sandbox.WorkspaceSpec
	workspaceWrapCommand = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		captured = spec
		wrappedArgv, err := sandbox.WrapWithBwrap(spec, argv, func() (string, error) {
			return sandbox.BwrapPath, nil
		})
		if err != nil {
			return nil, err
		}
		return &sandbox.WrappedCommand{Argv: wrappedArgv}, nil
	}

	r := &Registry{
		deps: Deps{
			Root:                      root,
			ExecContainment:           ContainmentWorkspace,
			ExecContainmentAllowPaths: []string{"testdata/.env"},
		},
	}
	wrapped, err := r.containedShellArgv(context.Background(), "echo ok")
	if err != nil {
		t.Fatalf("containedShellArgv(workspace): %v", err)
	}
	defer func() { _ = wrapped.Close() }()
	argv := wrapped.Argv
	if len(argv) == 0 || argv[0] != sandbox.BwrapPath {
		t.Fatalf("argv[0] = %q, want %q (full argv: %v)", argv[0], sandbox.BwrapPath, argv)
	}

	rootEnv := filepath.Join(root, ".env")
	fixtureEnv := filepath.Join(root, "testdata", ".env")
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, rootEnv) {
		t.Errorf("expected bwrap argv to mask %s, got: %v", rootEnv, argv)
	}
	if strings.Contains(joined, fixtureEnv) {
		t.Errorf("expected allowlisted %s to be excluded from bwrap masking, got: %v", fixtureEnv, argv)
	}
	if len(captured.RepoSecretFiles) != 1 || captured.RepoSecretFiles[0] != rootEnv {
		t.Errorf("captured.RepoSecretFiles = %v, want [%s]", captured.RepoSecretFiles, rootEnv)
	}

	// Out-of-root allowlist fails closed.
	r.deps.ExecContainmentAllowPaths = []string{"../outside/.env"}
	if _, err := r.containedShellArgv(context.Background(), "echo ok"); err == nil {
		t.Fatal("containedShellArgv accepted out-of-root allowlist path in workspace mode")
	}
}
