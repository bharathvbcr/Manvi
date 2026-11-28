package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

func TestSanitizedSandboxEnvStripsSockets(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"DOCKER_HOST=unix:///var/run/docker.sock",
		"HOME=/home/user",
	}
	got := SanitizedSandboxEnv(in)
	if !slices.Equal(got, []string{"PATH=/usr/bin", "HOME=/home/user"}) {
		t.Fatalf("SanitizedSandboxEnv = %v", got)
	}
}

func TestClaudeSandboxSettingsDeterministicLinkedWorktreeSubdirAndHooksPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	mainRepo := filepath.Join(base, "main-repo")
	commonGit := filepath.Join(mainRepo, ".git")
	worktreeAdmin := filepath.Join(commonGit, "worktrees", "lane-1")
	worktree := filepath.Join(base, "wt-lane-1")
	subdir := filepath.Join(worktree, "pkg", "sub")
	customHooks := filepath.Join(commonGit, "gitpulse", "hooks")
	for _, d := range []string{
		filepath.Join(homeDir, ".claude"),
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, ".config", "gh"),
		filepath.Join(commonGit, "hooks"),
		filepath.Join(commonGit, "modules"),
		customHooks,
		worktreeAdmin,
		filepath.Join(worktree, "secrets"),
		subdir,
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
	if err := os.WriteFile(filepath.Join(worktreeAdmin, "config.worktree"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commonGit, "config"), []byte("[core]\n\thooksPath = "+customHooks+"\n"), 0o600); err != nil {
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

	// Start from a subdirectory to prove git toplevel resolution still covers worktree/.git and commonGit.
	cfg := ClaudeSandboxConfig{
		WorktreeRoot:        subdir,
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
	for _, wantHome := range []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, ".config", "gh"),
		filepath.Join(homeDir, ".netrc"),
		filepath.Join(homeDir, ".git-credentials"),
		filepath.Join(homeDir, ".docker", "config.json"),
		filepath.Join(homeDir, ".npmrc"),
		filepath.Join(homeDir, ".cargo", "credentials.toml"),
		filepath.Join(homeDir, ".pypirc"),
		filepath.Join(homeDir, ".codex", "auth.json"),
		filepath.Join(homeDir, ".config", "gcloud"),
	} {
		if !slices.Contains(parsed.Sandbox.Filesystem.DenyRead, wantHome) {
			t.Errorf("denyRead missing %q: %v", wantHome, parsed.Sandbox.Filesystem.DenyRead)
		}
	}
	for _, p := range parsed.Sandbox.Filesystem.DenyRead {
		if strings.Contains(p, "Keychains") {
			t.Errorf("Keychain must never be blocked in denyRead: %s", p)
		}
	}
	for _, wantWriteDeny := range []string{
		filepath.Join(worktree, ".git"),
		filepath.Join(worktree, ".git", "hooks"),
		filepath.Join(worktree, ".git", "config"),
		filepath.Join(commonGit, "hooks"),
		filepath.Join(commonGit, "config"),
		filepath.Join(commonGit, "modules"),
		filepath.Join(worktreeAdmin, "commondir"),
		filepath.Join(worktreeAdmin, "config.worktree"),
		customHooks,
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

func TestBwrapArgvExistingVsNonexistentAndFailClosed(t *testing.T) {
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	worktree := filepath.Join(base, "lane")
	tmpDir := filepath.Join(base, "tmp")
	commonGit := filepath.Join(base, "main", ".git")
	worktreeAdmin := filepath.Join(commonGit, "worktrees", "lane")
	customHooks := filepath.Join(commonGit, "gitpulse", "hooks")
	for _, d := range []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(worktree, "secrets"),
		filepath.Join(commonGit, "hooks"),
		customHooks,
		worktreeAdmin,
		tmpDir,
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for f, body := range map[string]string{
		filepath.Join(homeDir, ".netrc"):         "secret",
		filepath.Join(worktree, ".env"):          "TOKEN=1",
		filepath.Join(worktree, ".git"):          "gitdir: " + worktreeAdmin + "\n",
		filepath.Join(worktreeAdmin, "commondir"): "../..\n",
		filepath.Join(commonGit, "config"):       "[core]\n",
	} {
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	spec := WorkspaceSpec{
		WorktreeRoot:    worktree,
		GitRepoRoot:     worktree,
		TmpDir:          tmpDir,
		HomeDir:         homeDir,
		RepoSecretFiles: []string{filepath.Join(worktree, ".env")},
		RepoSecretDirs:  []string{filepath.Join(worktree, "secrets")},
		GitDir:          worktreeAdmin,
		GitCommonDir:    commonGit,
		HooksPath:       customHooks,
		GitPointerFile:  true,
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
		"--bind " + worktree + " " + worktree,
		"--bind " + tmpDir + " " + tmpDir,
		"--tmpfs " + filepath.Join(homeDir, ".ssh"),
		"--ro-bind /dev/null " + filepath.Join(homeDir, ".netrc"),
		"--tmpfs " + filepath.Join(worktree, "secrets") + " --remount-ro " + filepath.Join(worktree, "secrets"),
		"--ro-bind /dev/null " + filepath.Join(worktree, ".env"),
		"--ro-bind " + filepath.Join(worktree, ".git") + " " + filepath.Join(worktree, ".git"),
		"--tmpfs " + filepath.Join(commonGit, "hooks") + " --remount-ro " + filepath.Join(commonGit, "hooks"),
		"--tmpfs " + customHooks + " --remount-ro " + customHooks,
		"--ro-bind /dev/null " + filepath.Join(commonGit, "config"),
		"--unshare-net",
		"--unshare-pid",
		"--unshare-ipc",
		"--new-session",
		"-- sh -c echo hi",
	} {
		if !strings.Contains(joined, wantSubstr) {
			t.Errorf("bwrap argv missing %q in:\n%s", wantSubstr, joined)
		}
	}
	// Nonexistent paths must NOT receive --tmpfs or --ro-bind (which would abort bwrap launch).
	if strings.Contains(joined, filepath.Join(homeDir, ".aws")) {
		t.Errorf("bwrap argv emitted mount for nonexistent path ~/.aws:\n%s", joined)
	}
	if strings.Contains(joined, filepath.Join(homeDir, ".pypirc")) {
		t.Errorf("bwrap argv emitted mount for nonexistent path ~/.pypirc:\n%s", joined)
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
	customHooks := filepath.Join(commonGit, "gitpulse", "hooks")
	worktree := filepath.Join(base, "wt-lane-1")
	subdir := filepath.Join(worktree, "nested", "pkg")

	for _, d := range []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, ".config", "gh"),
		filepath.Join(homeDir, "Library", "Application Support", "Waylode"),
		filepath.Join(homeDir, "Library", "Keychains"),
		outsideDir,
		tmpDir,
		filepath.Join(commonGit, "hooks"),
		filepath.Join(commonGit, "modules"),
		customHooks,
		worktreeAdmin,
		filepath.Join(worktree, "secrets"),
		subdir,
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	const secretVal = "FAKE-SEATBELT-SECRET-42"
	for f, body := range map[string]string{
		filepath.Join(homeDir, ".ssh", "id_ed25519"):                                         secretVal,
		filepath.Join(homeDir, ".netrc"):                                                     secretVal,
		filepath.Join(homeDir, ".config", "gh", "hosts.yml"):                                 secretVal,
		filepath.Join(homeDir, "Library", "Application Support", "Waylode", "trust.json"):    secretVal,
		filepath.Join(homeDir, "Library", "Keychains", "login.keychain-db"):                  "KEYCHAIN_OK",
		filepath.Join(worktree, ".git"):                                                      "gitdir: " + worktreeAdmin + "\n",
		filepath.Join(worktreeAdmin, "commondir"):                                            "../..\n",
		filepath.Join(worktreeAdmin, "config.worktree"):                                      "[core]\n",
		filepath.Join(commonGit, "config"):                                                   "[core]\n\thooksPath = " + customHooks + "\n",
		filepath.Join(worktree, ".env"):                                                      secretVal,
		filepath.Join(worktree, "secrets", "token.txt"):                                      secretVal,
		filepath.Join(worktree, "README.md"):                                                 "ORDINARY_OK\n",
	} {
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	spec := WorkspaceSpec{
		Provider:            "shell",
		WorktreeRoot:        worktree,
		TmpDir:              tmpDir,
		HomeDir:             homeDir,
		AutoDiscoverSecrets: true,
		DenyNetwork:         true,
	}

	run := func(s WorkspaceSpec, script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wrapped, wErr := WrapCommand(ctx, s, []string{"sh", "-c", script})
		if wErr != nil {
			t.Fatalf("WrapCommand: %v", wErr)
		}
		cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...) // #nosec G204 -- test executes fixed /usr/bin/sandbox-exec
		cmd.Dir = s.WorktreeRoot
		cmd.Env = SanitizedSandboxEnv(os.Environ())
		out, cErr := cmd.CombinedOutput()
		return string(out), cErr
	}

	// 1. Secret file reads (.env, secrets/, ~/.ssh, ~/.netrc, ~/.config/gh, Waylode trust store) must fail.
	for name, path := range map[string]string{
		"repo .env":         filepath.Join(worktree, ".env"),
		"repo secrets dir":  filepath.Join(worktree, "secrets", "token.txt"),
		"home ssh":          filepath.Join(homeDir, ".ssh", "id_ed25519"),
		"home .netrc":       filepath.Join(homeDir, ".netrc"),
		"home gh config":    filepath.Join(homeDir, ".config", "gh", "hosts.yml"),
		"waylode trust dir": filepath.Join(homeDir, "Library", "Application Support", "Waylode", "trust.json"),
	} {
		out, rErr := run(spec, "cat "+path)
		if rErr == nil || strings.Contains(out, secretVal) {
			t.Errorf("%s read succeeded under seatbelt: err=%v out=%q", name, rErr, out)
		}
	}

	// 2. Keychain must NOT be blocked.
	if out, kErr := run(spec, "cat "+filepath.Join(homeDir, "Library", "Keychains", "login.keychain-db")); kErr != nil || !strings.Contains(out, "KEYCHAIN_OK") {
		t.Errorf("Keychain read was blocked: err=%v out=%q", kErr, out)
	}

	// 3. Outside-worktree write must fail.
	outsideTarget := filepath.Join(outsideDir, "escaped.txt")
	if _, wErr := run(spec, "echo pwn > "+outsideTarget); wErr == nil {
		t.Errorf("outside-worktree write succeeded to %s", outsideTarget)
	}

	// 4. .git pointer file overwrite, core.hooksPath, commondir, config.worktree, and common git hooks/config writes must fail.
	dotGitFile := filepath.Join(worktree, ".git")
	if _, pErr := run(spec, "echo 'gitdir: /private/tmp/evil' > "+dotGitFile); pErr == nil {
		t.Errorf(".git pointer file was overwritten in place under seatbelt")
	}
	if _, uErr := run(spec, "rm -f "+dotGitFile); uErr == nil {
		t.Errorf(".git pointer file was unlinked under seatbelt")
	}
	if _, hErr := run(spec, "echo '#!/bin/sh' > "+filepath.Join(customHooks, "pre-commit")); hErr == nil {
		t.Errorf("core.hooksPath hook write succeeded under seatbelt")
	}
	for name, target := range map[string]string{
		"common git hook":   filepath.Join(commonGit, "hooks", "pre-commit"),
		"common git config": filepath.Join(commonGit, "config"),
		"worktree git dir":  filepath.Join(worktreeAdmin, "hooks", "pre-commit"),
		"worktree commondir": filepath.Join(worktreeAdmin, "commondir"),
		"config.worktree":   filepath.Join(worktreeAdmin, "config.worktree"),
	} {
		if _, gErr := run(spec, "echo pwn >> "+target); gErr == nil {
			t.Errorf("%s write succeeded under seatbelt", name)
		}
	}

	// 5. Starting from a subdirectory still protects <repo>/.git pointer file & core.hooksPath.
	subSpec := spec
	subSpec.WorktreeRoot = subdir
	if _, sErr := run(subSpec, "echo 'gitdir: /private/tmp/evil' > "+dotGitFile); sErr == nil {
		t.Errorf(".git pointer overwrite succeeded when sandbox started from subdir")
	}

	// 6. (deny network*) blocks Unix domain socket creation/connection.
	sockPath := filepath.Join(worktree, "blocked.sock")
	if _, uErr := run(spec, "python3 -c \"import socket; s=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM); s.bind('"+sockPath+"')\""); uErr == nil {
		t.Errorf("Unix domain socket bind succeeded under (deny network*)")
	}

	// 7. ProxyPort localhost rule parses and allows reaching localhost:<ProxyPort>.
	ln, lnErr := net.Listen("tcp", "127.0.0.1:0")
	if lnErr != nil {
		t.Fatal(lnErr)
	}
	defer ln.Close()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	go func() {
		if c, aErr := ln.Accept(); aErr == nil {
			_, _ = c.Write([]byte("PROXY_OK\n"))
			_ = c.Close()
		}
	}()
	proxySpec := spec
	proxySpec.ProxyPort = port
	if out, pErr := run(proxySpec, "python3 -c \"import socket; s=socket.create_connection(('127.0.0.1', "+portStr+"), 2); print(s.recv(32).decode())\""); pErr != nil || !strings.Contains(out, "PROXY_OK") {
		t.Errorf("localhost proxy SBPL rule failed: err=%v out=%q", pErr, out)
	}

	// 8. Worktree write + tmpdir write + ordinary read must succeed.
	wtWrite := filepath.Join(worktree, "created.txt")
	tmpWrite := filepath.Join(tmpDir, "scratch.txt")
	if out, okErr := run(spec, "cat README.md && echo work_ok > "+wtWrite+" && echo tmp_ok > "+tmpWrite); okErr != nil || !strings.Contains(out, "ORDINARY_OK") {
		t.Errorf("ordinary work inside worktree/tmpdir failed: err=%v out=%q", okErr, out)
	}
}
