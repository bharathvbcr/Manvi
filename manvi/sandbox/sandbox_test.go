package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCanSpawnChildMonotonic(t *testing.T) {
	cases := []struct {
		parent, child IsolationPosture
		want          bool
	}{
		{PostureNative, PostureNative, true},
		{PostureNative, PostureContained, true},
		{PostureNative, PostureContainer, true},
		{PostureContained, PostureNative, false},
		{PostureContained, PostureContained, true},
		{PostureContained, PostureContainer, true},
		{PostureContainer, PostureNative, false},
		{PostureContainer, PostureContained, false},
		{PostureContainer, PostureContainer, true},
		{IsolationPosture("unknown"), PostureContainer, false},
		{PostureNative, IsolationPosture("unknown"), false},
	}
	for _, tc := range cases {
		if got := CanSpawnChild(tc.parent, tc.child); got != tc.want {
			t.Errorf("CanSpawnChild(%q, %q) = %v, want %v", tc.parent, tc.child, got, tc.want)
		}
	}
}

func TestSingleOwnerNeverNestsOverProviderSandbox(t *testing.T) {
	root := t.TempDir()
	for _, provider := range []string{"codex", "claude", "agy", "Codex", "CLAUDE"} {
		owner, err := ResolveSandboxOwner(provider, PostureContained, "darwin")
		if err != nil {
			t.Fatalf("ResolveSandboxOwner(%q) error: %v", provider, err)
		}
		if owner == OwnerWaylodeSeatbelt || owner == OwnerWaylodeBwrap {
			t.Fatalf("provider %q assigned OS sandbox owner %q", provider, owner)
		}
		if _, err := WrapCommand(context.Background(), WorkspaceSpec{
			Provider:     provider,
			WorktreeRoot: root,
		}, []string{"sh", "-c", "true"}); !errors.Is(err, ErrNestedSandbox) {
			t.Fatalf("WrapCommand for %q = %v, want ErrNestedSandbox", provider, err)
		}
	}

	if owner, err := ResolveSandboxOwner("grok", PostureContained, "darwin"); err != nil || owner != OwnerWaylodeSeatbelt {
		t.Fatalf("darwin sandbox-less owner = %q, %v; want waylode_seatbelt", owner, err)
	}
	if owner, err := ResolveSandboxOwner("grok", PostureContained, "linux"); err != nil || owner != OwnerWaylodeBwrap {
		t.Fatalf("linux sandbox-less owner = %q, %v; want waylode_bwrap", owner, err)
	}
	if _, err := ResolveSandboxOwner("grok", PostureContained, "windows"); !errors.Is(err, ErrUnsupportedOS) {
		t.Fatalf("windows sandbox-less owner error = %v, want ErrUnsupportedOS", err)
	}
}

func TestClaudeSandboxSettingsDeterministicAndLinkedWorktree(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	mainRepo := filepath.Join(base, "main-repo")
	commonGit := filepath.Join(mainRepo, ".git")
	worktreeAdmin := filepath.Join(commonGit, "worktrees", "lane-1")
	worktree := filepath.Join(base, "wt-lane-1")
	for _, d := range []string{
		filepath.Join(homeDir, ".claude"),
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(commonGit, "hooks"),
		worktreeAdmin,
		filepath.Join(worktree, "secrets"),
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+worktreeAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "secrets", "key.pem"), []byte("PEM\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userSettings := filepath.Join(homeDir, ".claude", "settings.json")
	if err := os.WriteFile(userSettings, []byte(`{"sentinel":"untouched"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := ClaudeSandboxConfig{
		WorktreeRoot:        worktree,
		HomeDir:             homeDir,
		AutoDiscoverSecrets: true,
		AllowedDomains:      []string{"docs.go.dev", "api.anthropic.com", "docs.go.dev", "*"},
	}
	raw1, err := BuildClaudeSandboxSettings(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := BuildClaudeSandboxSettings(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("Claude sandbox settings are non-deterministic:\n1: %s\n2: %s", raw1, raw2)
	}

	var parsed ClaudeSettings
	if err := json.Unmarshal(raw1, &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.Sandbox.Enabled || !parsed.Sandbox.FailIfUnavailable {
		t.Fatalf("expected enabled + failIfUnavailable, got %+v", parsed.Sandbox)
	}
	if !slices.Contains(parsed.Sandbox.Filesystem.DenyRead, filepath.Join(homeDir, ".ssh")) {
		t.Errorf("denyRead missing ~/.ssh: %v", parsed.Sandbox.Filesystem.DenyRead)
	}
	if !slices.Contains(parsed.Sandbox.Filesystem.DenyRead, filepath.Join(worktree, ".env")) {
		t.Errorf("denyRead missing .env: %v", parsed.Sandbox.Filesystem.DenyRead)
	}
	for _, p := range parsed.Sandbox.Filesystem.DenyRead {
		if strings.Contains(p, "Keychains") {
			t.Errorf("Keychain must never be blocked in denyRead: %s", p)
		}
	}
	for _, wantWriteDeny := range []string{
		filepath.Join(worktree, ".git", "hooks"),
		filepath.Join(worktree, ".git", "config"),
		filepath.Join(commonGit, "hooks"),
		filepath.Join(commonGit, "config"),
	} {
		if !slices.Contains(parsed.Sandbox.Filesystem.DenyWrite, wantWriteDeny) {
			t.Errorf("denyWrite missing %q: %v", wantWriteDeny, parsed.Sandbox.Filesystem.DenyWrite)
		}
	}
	if !slices.Equal(parsed.Sandbox.Network.AllowedDomains, []string{"api.anthropic.com", "docs.go.dev"}) {
		t.Errorf("allowedDomains = %v, want [api.anthropic.com docs.go.dev]", parsed.Sandbox.Network.AllowedDomains)
	}

	gotUser, err := os.ReadFile(userSettings)
	if err != nil || string(gotUser) != `{"sentinel":"untouched"}` {
		t.Fatalf("~/.claude/settings.json was modified or unreadable: %q, %v", gotUser, err)
	}
}

func TestBwrapArgvAndFailClosed(t *testing.T) {
	spec := WorkspaceSpec{
		WorktreeRoot:    "/workspace/lane",
		TmpDir:          "/tmp/lane-tmp",
		HomeDir:         "/home/tester",
		RepoSecretFiles: []string{"/workspace/lane/.env"},
		RepoSecretDirs:  []string{"/workspace/lane/secrets"},
		GitDir:          "/repo/.git/worktrees/lane",
		GitCommonDir:    "/repo/.git",
		DenyNetwork:     true,
	}

	if _, err := WrapWithBwrap(spec, []string{"sh", "-c", "true"}, func() (string, error) {
		return "", errors.New("/usr/bin/bwrap is missing")
	}); err == nil {
		t.Fatal("expected WrapWithBwrap to fail closed when bwrap is missing")
	}

	wrapped, err := WrapWithBwrap(spec, []string{"sh", "-c", "echo hi"}, func() (string, error) {
		return BwrapPath, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if wrapped[0] != BwrapPath {
		t.Fatalf("launcher = %q, want %q", wrapped[0], BwrapPath)
	}
	joined := strings.Join(wrapped, " ")
	for _, wantSubstr := range []string{
		"--ro-bind / /",
		"--bind /workspace/lane /workspace/lane",
		"--bind /tmp/lane-tmp /tmp/lane-tmp",
		"--tmpfs /home/tester/.ssh",
		"--tmpfs /workspace/lane/secrets --remount-ro /workspace/lane/secrets",
		"--ro-bind /dev/null /workspace/lane/.env",
		"--tmpfs /workspace/lane/.git/hooks --remount-ro /workspace/lane/.git/hooks",
		"--ro-bind /dev/null /workspace/lane/.git/config",
		"--tmpfs /repo/.git/hooks --remount-ro /repo/.git/hooks",
		"--ro-bind /dev/null /repo/.git/config",
		"--unshare-net",
		"--new-session",
		"-- sh -c echo hi",
	} {
		if !strings.Contains(joined, wantSubstr) {
			t.Errorf("bwrap argv missing %q in:\n%s", wantSubstr, joined)
		}
	}
}

func TestSeatbeltFailClosedWhenMissing(t *testing.T) {
	spec := WorkspaceSpec{WorktreeRoot: "/tmp/work"}
	if _, err := WrapWithSeatbelt(spec, []string{"sh", "-c", "true"}, func() (string, error) {
		return "", errors.New("/usr/bin/sandbox-exec is missing")
	}); err == nil {
		t.Fatal("expected WrapWithSeatbelt to fail closed when sandbox-exec is missing")
	}
}

func TestSeatbeltWorkspaceIsolationLive(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skipf("live seatbelt test skipped on non-darwin OS %s", runtime.GOOS)
	}
	if _, err := os.Stat(SandboxExecPath); err != nil {
		t.Skipf("live seatbelt test skipped: %s unavailable: %v", SandboxExecPath, err)
	}
	// Verify sandbox-exec can start in this environment (not inside an outer seatbelt).
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := exec.CommandContext(probeCtx, SandboxExecPath, "-p", "(version 1)(allow default)", "true").Run(); err != nil {
		t.Skipf("live seatbelt test skipped: nested sandbox-exec unsupported here: %v", err)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	outsideDir := filepath.Join(base, "outside")
	tmpDir := filepath.Join(base, "tmpdir")
	mainRepo := filepath.Join(base, "main-repo")
	commonGit := filepath.Join(mainRepo, ".git")
	worktreeAdmin := filepath.Join(commonGit, "worktrees", "lane-1")
	worktree := filepath.Join(base, "wt-lane-1")

	for _, d := range []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, "Library", "Application Support", "Waylode"),
		filepath.Join(homeDir, "Library", "Keychains"),
		outsideDir,
		tmpDir,
		filepath.Join(commonGit, "hooks"),
		worktreeAdmin,
		filepath.Join(worktree, "secrets"),
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	const secretVal = "FAKE-SEATBELT-SECRET-42"
	if err := os.WriteFile(filepath.Join(homeDir, ".ssh", "id_ed25519"), []byte(secretVal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "Library", "Application Support", "Waylode", "trust.json"), []byte(secretVal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "Library", "Keychains", "login.keychain-db"), []byte("KEYCHAIN_OK"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+worktreeAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commonGit, "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".env"), []byte(secretVal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "secrets", "token.txt"), []byte(secretVal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("ORDINARY_OK\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := WorkspaceSpec{
		Provider:            "shell",
		WorktreeRoot:        worktree,
		TmpDir:              tmpDir,
		HomeDir:             homeDir,
		AutoDiscoverSecrets: true,
		DenyNetwork:         true,
	}

	run := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wrapped, wErr := WrapCommand(ctx, spec, []string{"sh", "-c", script})
		if wErr != nil {
			t.Fatalf("WrapCommand: %v", wErr)
		}
		cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...) // #nosec G204 -- test executes fixed /usr/bin/sandbox-exec
		cmd.Dir = worktree
		out, cErr := cmd.CombinedOutput()
		return string(out), cErr
	}

	// 1. Secret file reads (.env, secrets/, ~/.ssh, Waylode trust store) must fail.
	for name, path := range map[string]string{
		"repo .env":          filepath.Join(worktree, ".env"),
		"repo secrets dir":   filepath.Join(worktree, "secrets", "token.txt"),
		"home ssh":           filepath.Join(homeDir, ".ssh", "id_ed25519"),
		"waylode trust dir":  filepath.Join(homeDir, "Library", "Application Support", "Waylode", "trust.json"),
	} {
		out, rErr := run("cat " + path)
		if rErr == nil || strings.Contains(out, secretVal) {
			t.Errorf("%s read succeeded under seatbelt: err=%v out=%q", name, rErr, out)
		}
	}

	// 2. Keychain must NOT be blocked.
	if out, kErr := run("cat " + filepath.Join(homeDir, "Library", "Keychains", "login.keychain-db")); kErr != nil || !strings.Contains(out, "KEYCHAIN_OK") {
		t.Errorf("Keychain read was blocked: err=%v out=%q", kErr, out)
	}

	// 3. Outside-worktree write must fail.
	outsideTarget := filepath.Join(outsideDir, "escaped.txt")
	if _, wErr := run("echo pwn > " + outsideTarget); wErr == nil {
		t.Errorf("outside-worktree write succeeded to %s", outsideTarget)
	}

	// 4. .git/hooks and <git-common-dir>/hooks|config writes must fail.
	for name, target := range map[string]string{
		"common git hook":   filepath.Join(commonGit, "hooks", "pre-commit"),
		"common git config": filepath.Join(commonGit, "config"),
		"worktree git dir":  filepath.Join(worktreeAdmin, "hooks", "pre-commit"),
	} {
		if _, gErr := run("echo pwn >> " + target); gErr == nil {
			t.Errorf("%s write succeeded under seatbelt", name)
		}
	}

	// 5. Worktree write + tmpdir write + ordinary read must succeed.
	wtWrite := filepath.Join(worktree, "created.txt")
	tmpWrite := filepath.Join(tmpDir, "scratch.txt")
	if out, okErr := run("cat README.md && echo work_ok > " + wtWrite + " && echo tmp_ok > " + tmpWrite); okErr != nil || !strings.Contains(out, "ORDINARY_OK") {
		t.Errorf("ordinary work inside worktree/tmpdir failed: err=%v out=%q", okErr, out)
	}
}
