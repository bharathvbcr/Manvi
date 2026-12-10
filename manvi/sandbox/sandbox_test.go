package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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

// claudeAbsRule is the absolute-path form of p in a Read(...) or Edit(...) rule,
// as https://code.claude.com/docs/en/permissions gives it: //Users/alice on
// unix, and on Windows, whose paths are matched in POSIX form (C:\Users\alice
// is /c/Users/alice), //c/Users/alice.
func claudeAbsRule(p string) string {
	if vol := filepath.VolumeName(p); len(vol) == 2 && vol[1] == ':' {
		return "//" + strings.ToLower(vol[:1]) + filepath.ToSlash(p[len(vol):])
	}
	return "/" + filepath.ToSlash(p)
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
	if !parsed.Sandbox.Enabled || !parsed.Sandbox.FailIfUnavailable || parsed.Sandbox.AllowUnsandboxedCommands {
		t.Fatalf("expected enabled=true, failIfUnavailable=true, allowUnsandboxedCommands=false, got %+v", parsed.Sandbox)
	}
	if !bytes.Contains(raw1, []byte(`"allowUnsandboxedCommands":false`)) {
		t.Fatalf("expected explicit allowUnsandboxedCommands:false in JSON: %s", raw1)
	}
	if parsed.Permissions.DisableBypassPermissionsMode != "disable" {
		t.Fatalf("permissions.disableBypassPermissionsMode = %q, want %q", parsed.Permissions.DisableBypassPermissionsMode, "disable")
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
		if strings.HasPrefix(p, "//") {
			t.Errorf("sandbox.filesystem.denyRead must keep single leading slash, got %q", p)
		}
	}
	for _, p := range parsed.Sandbox.Filesystem.DenyWrite {
		if strings.HasPrefix(p, "//") {
			t.Errorf("sandbox.filesystem.denyWrite must keep single leading slash, got %q", p)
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
	// Verify permissions.deny uses double-slash absolute path syntax (Read(//...), Edit(//...))
	// and never emits single-slash Read(/...) or Edit(/...).
	for _, wantRule := range []string{
		"Read(" + claudeAbsRule(filepath.Join(homeDir, ".ssh")) + "/**)",
		"Read(" + claudeAbsRule(filepath.Join(homeDir, ".netrc")) + "/**)",
		"Read(" + claudeAbsRule(filepath.Join(homeDir, ".netrc")) + ")",
		"Read(" + claudeAbsRule(filepath.Join(worktree, ".env")) + "/**)",
		"Read(" + claudeAbsRule(filepath.Join(worktree, ".env")) + ")",
		"Read(" + claudeAbsRule(filepath.Join(worktree, "secrets")) + "/**)",
		"Edit(" + claudeAbsRule(filepath.Join(worktree, ".git")) + "/**)",
		"Edit(" + claudeAbsRule(filepath.Join(worktree, ".git")) + ")",
		"Edit(" + claudeAbsRule(filepath.Join(commonGit, "hooks")) + "/**)",
		"Edit(" + claudeAbsRule(filepath.Join(commonGit, "config")) + "/**)",
		"Edit(" + claudeAbsRule(filepath.Join(commonGit, "config")) + ")",
		"Edit(" + claudeAbsRule(filepath.Join(worktreeAdmin, "commondir")) + ")",
		"Edit(" + claudeAbsRule(filepath.Join(worktreeAdmin, "config.worktree")) + ")",
		"Edit(" + claudeAbsRule(customHooks) + "/**)",
	} {
		if !slices.Contains(parsed.Permissions.Deny, wantRule) {
			t.Errorf("permissions.deny missing %q in %v", wantRule, parsed.Permissions.Deny)
		}
	}
	for _, rule := range parsed.Permissions.Deny {
		if (strings.HasPrefix(rule, "Read(/") && !strings.HasPrefix(rule, "Read(//")) ||
			(strings.HasPrefix(rule, "Edit(/") && !strings.HasPrefix(rule, "Edit(//")) {
			t.Errorf("permissions.deny emitted single-slash path rule %q (must use double leading //)", rule)
		}
	}
	if slices.Contains(parsed.Permissions.Deny, "WebFetch") {
		t.Errorf("permissions.deny should not include WebFetch when AllowedDomains is non-empty: %v", parsed.Permissions.Deny)
	}
	if !slices.Equal(parsed.Sandbox.Network.AllowedDomains, []string{"api.anthropic.com", "docs.go.dev"}) {
		t.Errorf("allowedDomains = %v, want [api.anthropic.com docs.go.dev]", parsed.Sandbox.Network.AllowedDomains)
	}

	// When AllowedDomains is empty (or only wildcard "*"), permissions.deny must include "WebFetch".
	denyAllCfg := cfg
	denyAllCfg.AllowedDomains = []string{"*"}
	rawDenyAll, err := BuildClaudeSandboxSettings(context.Background(), denyAllCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	var parsedDenyAll ClaudeSettings
	if err := json.Unmarshal(rawDenyAll, &parsedDenyAll); err != nil {
		t.Fatal(err)
	}
	if len(parsedDenyAll.Sandbox.Network.AllowedDomains) != 0 {
		t.Errorf("expected empty allowedDomains after stripping wildcard, got %v", parsedDenyAll.Sandbox.Network.AllowedDomains)
	}
	if !slices.Contains(parsedDenyAll.Permissions.Deny, "WebFetch") {
		t.Errorf("permissions.deny missing WebFetch when AllowedDomains is empty: %v", parsedDenyAll.Permissions.Deny)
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
		filepath.Join(homeDir, ".netrc"):          "secret",
		filepath.Join(worktree, ".env"):           "TOKEN=1",
		filepath.Join(worktree, ".git"):           "gitdir: " + worktreeAdmin + "\n",
		filepath.Join(worktreeAdmin, "commondir"): "../..\n",
		filepath.Join(commonGit, "config"):        "[core]\n",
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
		filepath.Join(homeDir, ".ssh", "id_ed25519"):                                      secretVal,
		filepath.Join(homeDir, ".netrc"):                                                  secretVal,
		filepath.Join(homeDir, ".config", "gh", "hosts.yml"):                              secretVal,
		filepath.Join(homeDir, "Library", "Application Support", "Waylode", "trust.json"): secretVal,
		filepath.Join(homeDir, "Library", "Keychains", "login.keychain-db"):               "KEYCHAIN_OK",
		filepath.Join(worktree, ".git"):                                                   "gitdir: " + worktreeAdmin + "\n",
		filepath.Join(worktreeAdmin, "commondir"):                                         "../..\n",
		filepath.Join(worktreeAdmin, "config.worktree"):                                   "[core]\n",
		filepath.Join(commonGit, "config"):                                                "[core]\n\thooksPath = " + customHooks + "\n",
		filepath.Join(worktree, ".env"):                                                   secretVal,
		filepath.Join(worktree, "secrets", "token.txt"):                                   secretVal,
		filepath.Join(worktree, "README.md"):                                              "ORDINARY_OK\n",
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
		"common git hook":    filepath.Join(commonGit, "hooks", "pre-commit"),
		"common git config":  filepath.Join(commonGit, "config"),
		"worktree git dir":   filepath.Join(worktreeAdmin, "hooks", "pre-commit"),
		"worktree commondir": filepath.Join(worktreeAdmin, "commondir"),
		"config.worktree":    filepath.Join(worktreeAdmin, "config.worktree"),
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
	ln, lnErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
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

func TestSeatbeltAllowlistBlocksUnixSocketLive(t *testing.T) {
	profile, err := BuildSeatbeltProfile(WorkspaceSpec{
		WorktreeRoot: "/tmp/work",
		EgressMode:   EgressAllowlist,
		ProxyPort:    18080,
	})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(EgressAllowlist): %v", err)
	}
	denyIdx := strings.Index(profile, "(deny network*)")
	allowRule := `(allow network-outbound (remote ip "localhost:18080"))`
	allowIdx := strings.Index(profile, allowRule)
	if denyIdx < 0 {
		t.Fatalf("EgressAllowlist profile missing (deny network*):\n%s", profile)
	}
	if allowIdx < 0 {
		t.Fatalf("EgressAllowlist profile missing %s:\n%s", allowRule, profile)
	}
	if denyIdx >= allowIdx {
		t.Fatalf("expected (deny network*) before %s:\n%s", allowRule, profile)
	}
	if strings.Contains(profile, "(deny network-outbound (remote ip))") {
		t.Fatalf("EgressAllowlist profile must not use IP-only deny:\n%s", profile)
	}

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
	worktree := filepath.Join(base, "wt")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// Keep the AF_UNIX path short so it stays well within macOS's 104-byte sun_path limit.
	sockDirRaw, err := os.MkdirTemp("/tmp", "manvi-u-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDirRaw) })
	sockDir, err := filepath.EvalSymlinks(sockDirRaw)
	if err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(sockDir, "s.sock")
	unixLn, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	defer func() { _ = unixLn.Close() }()
	go func() {
		for {
			c, aErr := unixLn.Accept()
			if aErr != nil {
				return
			}
			_, _ = c.Write([]byte("UNIX_LEAKED\n"))
			_ = c.Close()
		}
	}()

	proxyLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxyLn.Close() }()
	_, proxyPortStr, _ := net.SplitHostPort(proxyLn.Addr().String())
	var proxyPort int
	_, _ = fmt.Sscanf(proxyPortStr, "%d", &proxyPort)
	go func() {
		for {
			c, aErr := proxyLn.Accept()
			if aErr != nil {
				return
			}
			_, _ = c.Write([]byte("PROXY_OK\n"))
			_ = c.Close()
		}
	}()

	otherLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherLn.Close() }()
	_, otherPortStr, _ := net.SplitHostPort(otherLn.Addr().String())
	go func() {
		for {
			c, aErr := otherLn.Accept()
			if aErr != nil {
				return
			}
			_, _ = c.Write([]byte("OTHER_PORT_LEAKED\n"))
			_ = c.Close()
		}
	}()

	allowlistSpec := WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressAllowlist,
		DenyNetwork:  false,
		ProxyPort:    proxyPort,
	}

	run := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wrapped, wErr := WrapCommand(ctx, allowlistSpec, []string{"sh", "-c", script})
		if wErr != nil {
			t.Fatalf("WrapCommand: %v", wErr)
		}
		cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...) // #nosec G204 -- test executes fixed /usr/bin/sandbox-exec
		cmd.Dir = worktree
		cmd.Env = SanitizedSandboxEnv(os.Environ())
		out, cErr := cmd.CombinedOutput()
		return string(out), cErr
	}

	// 1. AF_UNIX socket connect must be denied under EgressAllowlist.
	if out, uErr := run("python3 -c \"import socket; s=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM); s.connect('" + sockPath + "'); print(s.recv(32).decode())\""); uErr == nil || strings.Contains(out, "UNIX_LEAKED") {
		t.Errorf("AF_UNIX socket connect succeeded under EgressAllowlist: err=%v out=%q", uErr, out)
	}

	// 2. Localhost proxy port must still connect under EgressAllowlist.
	if out, pErr := run("python3 -c \"import socket; s=socket.create_connection(('127.0.0.1', " + proxyPortStr + "), 2); print(s.recv(32).decode())\""); pErr != nil || !strings.Contains(out, "PROXY_OK") {
		t.Errorf("localhost proxy port connect failed under EgressAllowlist: err=%v out=%q", pErr, out)
	}

	// 3. Other localhost ports must remain blocked under EgressAllowlist.
	if out, oErr := run("python3 -c \"import socket; s=socket.create_connection(('127.0.0.1', " + otherPortStr + "), 2); print(s.recv(32).decode())\""); oErr == nil || strings.Contains(out, "OTHER_PORT_LEAKED") {
		t.Errorf("non-proxy localhost port connect succeeded under EgressAllowlist: err=%v out=%q", oErr, out)
	}
}

func TestWorkspaceSpecFailClosedEgressDefaultsAndValidation(t *testing.T) {
	// Zero-value WorkspaceSpec (only WorktreeRoot set) must fail closed on both macOS and Linux.
	zeroSpec := WorkspaceSpec{WorktreeRoot: "/tmp/work"}

	profile, err := BuildSeatbeltProfile(zeroSpec)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(zero-value): %v", err)
	}
	if !strings.Contains(profile, "(deny network*)") {
		t.Fatalf("zero-value Seatbelt profile must emit (deny network*):\n%s", profile)
	}
	if strings.Contains(profile, "(allow network-outbound") {
		t.Fatalf("zero-value Seatbelt profile must not allow outbound network:\n%s", profile)
	}

	bwrapArgs, err := BuildBwrapArgs(zeroSpec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs(zero-value): %v", err)
	}
	if !slices.Contains(bwrapArgs, "--unshare-net") {
		t.Fatalf("zero-value bwrap args must include --unshare-net: %v", bwrapArgs)
	}

	// Explicit EgressOpen omits network denial on both macOS and Linux.
	openSpec := WorkspaceSpec{WorktreeRoot: "/tmp/work", EgressMode: EgressOpen}
	openProfile, err := BuildSeatbeltProfile(openSpec)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(EgressOpen): %v", err)
	}
	if strings.Contains(openProfile, "(deny network*)") {
		t.Fatalf("EgressOpen Seatbelt profile should not emit (deny network*):\n%s", openProfile)
	}
	openBwrap, err := BuildBwrapArgs(openSpec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs(EgressOpen): %v", err)
	}
	if slices.Contains(openBwrap, "--unshare-net") {
		t.Fatalf("EgressOpen bwrap args should not include --unshare-net: %v", openBwrap)
	}

	// Unknown egress mode and invalid ports must error on both macOS and Linux.
	badSpecs := []WorkspaceSpec{
		{WorktreeRoot: "/tmp/work", EgressMode: EgressMode("bogus")},
		{WorktreeRoot: "/tmp/work", ProxyPort: -1},
		{WorktreeRoot: "/tmp/work", ProxyPort: 65536},
	}
	for _, spec := range badSpecs {
		if _, err := BuildSeatbeltProfile(spec); err == nil {
			t.Errorf("BuildSeatbeltProfile(%+v) succeeded, want error", spec)
		}
		if _, err := BuildBwrapArgs(spec); err == nil {
			t.Errorf("BuildBwrapArgs(%+v) succeeded, want error", spec)
		}
	}
}

func TestBwrapAllowlistKeepsUnshareNetAndMountsOnlyProxySocket(t *testing.T) {
	// Even when ProxyPort > 0, Linux bwrap MUST keep --unshare-net enabled.
	portOnlySpec := WorkspaceSpec{
		WorktreeRoot: "/tmp/work",
		EgressMode:   EgressAllowlist,
		ProxyPort:    18080,
	}
	portOnlyArgs, err := BuildBwrapArgs(portOnlySpec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs(portOnly): %v", err)
	}
	if !slices.Contains(portOnlyArgs, "--unshare-net") {
		t.Fatalf("bwrap EgressAllowlist with ProxyPort > 0 must keep --unshare-net: %v", portOnlyArgs)
	}

	// With ProxySocketPath, bwrap mounts only that socket and keeps --unshare-net.
	sockPath := "/tmp/manvi-px-unit/p.sock"
	bridgeSpec := WorkspaceSpec{
		WorktreeRoot:    "/tmp/work",
		EgressMode:      EgressAllowlist,
		ProxySocketPath: sockPath,
	}
	bridgeArgs, err := BuildBwrapArgs(bridgeSpec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs(bridge): %v", err)
	}
	if !slices.Contains(bridgeArgs, "--unshare-net") {
		t.Fatalf("bwrap EgressAllowlist with ProxySocketPath must keep --unshare-net: %v", bridgeArgs)
	}
	joined := strings.Join(bridgeArgs, " ")
	wantBind := "--bind " + sockPath + " " + sockPath
	if !strings.Contains(joined, wantBind) {
		t.Fatalf("bwrap args missing %q in: %s", wantBind, joined)
	}
	if strings.Contains(joined, "--bind /tmp/manvi-px-unit /tmp/manvi-px-unit") {
		t.Fatalf("bwrap args must mount only the socket file, not its parent dir: %s", joined)
	}

	// WrapWithBwrap wraps argv with the in-namespace loopback forwarder.
	wrapped, err := WrapWithBwrap(bridgeSpec, []string{"sh", "-c", "echo ok"}, func() (string, error) {
		return BwrapPath, nil
	})
	if err != nil {
		t.Fatalf("WrapWithBwrap(bridge): %v", err)
	}
	sepIdx := slices.Index(wrapped, "--")
	if sepIdx < 0 || sepIdx+4 >= len(wrapped) {
		t.Fatalf("unexpected wrapped argv: %v", wrapped)
	}
	inner := wrapped[sepIdx+1:]
	if inner[1] != "-c" || inner[3] != sockPath || !slices.Equal(inner[4:], []string{"sh", "-c", "echo ok"}) {
		t.Fatalf("inner bridged argv = %v, want [<python3> -c <script> %s sh -c echo ok]", inner, sockPath)
	}

	// Under EgressDenyAll, ProxySocketPath is never mounted and argv is never bridged.
	denySpec := WorkspaceSpec{
		WorktreeRoot:    "/tmp/work",
		EgressMode:      EgressDenyAll,
		ProxySocketPath: sockPath,
	}
	denyWrapped, err := WrapWithBwrap(denySpec, []string{"sh", "-c", "true"}, func() (string, error) {
		return BwrapPath, nil
	})
	if err != nil {
		t.Fatalf("WrapWithBwrap(deny): %v", err)
	}
	if strings.Contains(strings.Join(denyWrapped, " "), sockPath) {
		t.Fatalf("EgressDenyAll must not mount or reference ProxySocketPath: %v", denyWrapped)
	}

	// Relative ProxySocketPath must fail closed.
	if _, err := BuildBwrapArgs(WorkspaceSpec{
		WorktreeRoot:    "/tmp/work",
		EgressMode:      EgressAllowlist,
		ProxySocketPath: "relative/p.sock",
	}); err == nil {
		t.Fatal("expected error for relative ProxySocketPath")
	}
}

func TestHostBrokerMaskArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("symlink fixture test skipped on windows")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const uid = 1001
	runUserDir := filepath.Join(root, "run", "user", strconv.Itoa(uid))
	runDbusDir := filepath.Join(root, "run", "dbus")
	varDir := filepath.Join(root, "var")
	for _, d := range []string{runUserDir, runDbusDir, varDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	dockerSock := filepath.Join(root, "run", "docker.sock")
	if err := os.WriteFile(dockerSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Mirror Linux /var/run -> ../run so docker.sock is reached via both paths and deduplicated.
	if err := os.Symlink("../run", filepath.Join(varDir, "run")); err != nil {
		t.Fatal(err)
	}

	args := hostBrokerMaskArgs(root, uid)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--tmpfs " + runUserDir,
		"--tmpfs " + runDbusDir,
		"--ro-bind /dev/null " + dockerSock,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("hostBrokerMaskArgs missing %q in: %s", want, joined)
		}
	}
	if count := strings.Count(joined, dockerSock); count != 1 {
		t.Errorf("expected docker.sock to be masked once after symlink deduplication, got %d in: %s", count, joined)
	}

	// Nonexistent paths must be skipped cleanly.
	emptyRoot := t.TempDir()
	if emptyArgs := hostBrokerMaskArgs(emptyRoot, uid); len(emptyArgs) != 0 {
		t.Errorf("expected no mask args for empty root, got %v", emptyArgs)
	}
}

func TestEgressPolicyEvaluationAndBlockedIPs(t *testing.T) {
	allowPolicy := EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"api.anthropic.com", "*.github.com"},
		DenyRawIPs:     true,
	}
	hostCases := []struct {
		policy EgressPolicy
		host   string
		want   EgressDecision
	}{
		// Fail-closed zero-value and explicit deny-all policies.
		{EgressPolicy{}, "api.anthropic.com", DecisionBlockedDenyAll},
		{EgressPolicy{Mode: EgressDenyAll}, "api.anthropic.com", DecisionBlockedDenyAll},
		// Allowlist matching (exact, case-insensitive, trailing dot, wildcard).
		{allowPolicy, "api.anthropic.com", DecisionAllowed},
		{allowPolicy, "API.ANTHROPIC.COM.", DecisionAllowed},
		{allowPolicy, "github.com", DecisionAllowed},
		{allowPolicy, "raw.github.com", DecisionAllowed},
		{allowPolicy, "evil-github.com", DecisionBlockedAllowlist},
		{allowPolicy, "example.com", DecisionBlockedAllowlist},
		// Raw IP and local host encodings blocked when DenyRawIPs is true.
		{allowPolicy, "1.1.1.1", DecisionBlockedRawIP},
		{allowPolicy, "[2606:4700:4700::1111]", DecisionBlockedRawIP},
		{allowPolicy, "127.0.0.1", DecisionBlockedRawIP},
		{allowPolicy, "localhost", DecisionBlockedRawIP},
		{allowPolicy, "api.localhost", DecisionBlockedRawIP},
		{allowPolicy, "2130706433", DecisionBlockedRawIP},
		{allowPolicy, "0x7f000001", DecisionBlockedRawIP},
		{allowPolicy, "127.1", DecisionBlockedRawIP},
		{allowPolicy, "0177.0.0.1", DecisionBlockedRawIP},
		// Cloud metadata endpoints blocked unconditionally even under EgressOpen + DenyRawIPs=false.
		{EgressPolicy{Mode: EgressOpen, DenyRawIPs: false}, "169.254.169.254", DecisionBlockedMetadataSSRF},
		{EgressPolicy{Mode: EgressOpen, DenyRawIPs: false}, "100.100.100.200", DecisionBlockedMetadataSSRF},
		{EgressPolicy{Mode: EgressOpen, DenyRawIPs: false}, "metadata.google.internal", DecisionBlockedMetadataSSRF},
		{EgressPolicy{Mode: EgressOpen, DenyRawIPs: false}, "metadata.goog", DecisionBlockedMetadataSSRF},
		{EgressPolicy{Mode: EgressOpen, DenyRawIPs: false}, "metadata.azure.internal", DecisionBlockedMetadataSSRF},
		{EgressPolicy{Mode: EgressOpen, DenyRawIPs: false}, "[fd00:ec2::254]", DecisionBlockedMetadataSSRF},
		// Empty host rejected as invalid.
		{allowPolicy, "", DecisionBlockedInvalid},
	}
	for _, tc := range hostCases {
		if got := EvaluateEgressHost(tc.policy, tc.host); got != tc.want {
			t.Errorf("EvaluateEgressHost(%+v, %q) = %q, want %q", tc.policy, tc.host, got, tc.want)
		}
	}

	blockedIPs := []string{
		"0.0.0.0",
		"10.0.0.1",
		"100.64.0.1",
		"100.100.100.200",
		"127.0.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"198.18.0.1",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"fe80::1",
		"fc00::1",
		"fd00:ec2::254",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"64:ff9b::10.0.0.1",
		"2002:c0a8:0101::1",
		"ff02::1",
	}
	for _, raw := range blockedIPs {
		addr := netip.MustParseAddr(raw)
		if !IsBlockedResolvedIP(addr) {
			t.Errorf("IsBlockedResolvedIP(%s) = false, want true", raw)
		}
	}

	allowedIPs := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"172.32.0.1",
		"100.128.0.1",
		"2606:4700:4700::1111",
	}
	for _, raw := range allowedIPs {
		addr := netip.MustParseAddr(raw)
		if IsBlockedResolvedIP(addr) {
			t.Errorf("IsBlockedResolvedIP(%s) = true, want false", raw)
		}
	}
}

func TestEgressProxyHTTPAndConnectEnforcement(t *testing.T) {
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "HTTP_UPSTREAM_OK:"+r.URL.Path)
	}))
	defer httpSrv.Close()
	httpAddr := httpSrv.Listener.Addr().(*net.TCPAddr)

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "TLS_CONNECT_OK:"+r.URL.Path)
	}))
	defer tlsSrv.Close()
	tlsAddr := tlsSrv.Listener.Addr().(*net.TCPAddr)

	policy := EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"allowed.test", "rebind-private.test", "rebind-meta.test"},
		DenyRawIPs:     true,
	}
	resolver := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch strings.ToLower(host) {
		case "allowed.test":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "rebind-private.test":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		case "rebind-meta.test":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		default:
			return nil, fmt.Errorf("unexpected lookup for %s", host)
		}
	}

	proxy, err := startEgressProxyWithOptions(t.Context(), policy, egressProxyOptions{
		resolver:             resolver,
		allowLoopbackForTest: true,
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	proxyURL, err := url.Parse(proxy.URL())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Plain HTTP to allowlisted domain succeeds.
	httpClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := httpClient.Get(fmt.Sprintf("http://allowed.test:%d/ping", httpAddr.Port))
	if err != nil {
		t.Fatalf("proxied HTTP GET to allowlisted domain failed: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "HTTP_UPSTREAM_OK:/ping" {
		t.Fatalf("proxied HTTP GET = %d %q, want 200 HTTP_UPSTREAM_OK:/ping", resp.StatusCode, body)
	}

	// 2. HTTPS CONNECT tunnel to allowlisted domain passes end-to-end encrypted.
	tlsTransport := tlsSrv.Client().Transport.(*http.Transport).Clone()
	tlsTransport.Proxy = http.ProxyURL(proxyURL)
	tlsTransport.TLSClientConfig.ServerName = "127.0.0.1"
	tlsClient := &http.Client{Transport: tlsTransport, Timeout: 5 * time.Second}
	tResp, err := tlsClient.Get(fmt.Sprintf("https://allowed.test:%d/tls", tlsAddr.Port))
	if err != nil {
		t.Fatalf("proxied HTTPS CONNECT to allowlisted domain failed: %v", err)
	}
	tBody, _ := io.ReadAll(io.LimitReader(tResp.Body, 4096))
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK || string(tBody) != "TLS_CONNECT_OK:/tls" {
		t.Fatalf("proxied HTTPS CONNECT = %d %q, want 200 TLS_CONNECT_OK:/tls", tResp.StatusCode, tBody)
	}

	// 3. Blocked targets (non-allowlisted domain, literal raw IP, cloud metadata, DNS rebinding).
	blockedURLs := []string{
		fmt.Sprintf("http://blocked.test:%d/", httpAddr.Port),
		"http://93.184.216.34/",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		fmt.Sprintf("http://rebind-private.test:%d/", httpAddr.Port),
		fmt.Sprintf("http://rebind-meta.test:%d/", httpAddr.Port),
	}
	for _, u := range blockedURLs {
		r, rErr := httpClient.Get(u)
		if rErr != nil {
			t.Fatalf("GET %s transport error: %v", u, rErr)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s status = %d, want 403 Forbidden", u, r.StatusCode)
		}
	}

	// 4. CONNECT to raw IP, metadata, and DNS-rebinding targets returns 403.
	for _, target := range []string{
		"93.184.216.34:443",
		"169.254.169.254:443",
		"rebind-private.test:443",
		"rebind-meta.test:443",
	} {
		status := rawProxyRequestStatus(t, proxy.Addr(), "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		if status != http.StatusForbidden {
			t.Errorf("CONNECT %s status = %d, want 403 Forbidden", target, status)
		}
	}

	// 5. Production-default proxy (allowLoopbackForTest=false) blocks DNS answers resolving to loopback.
	prodProxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"loopback.test"},
		DenyRawIPs:     true,
	}, egressProxyOptions{
		resolver: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions(prod): %v", err)
	}
	defer func() { _ = prodProxy.Close() }()
	if status := rawProxyRequestStatus(t, prodProxy.Addr(), fmt.Sprintf("GET http://loopback.test:%d/ HTTP/1.1\r\nHost: loopback.test\r\n\r\n", httpAddr.Port)); status != http.StatusForbidden {
		t.Errorf("production proxy loopback DNS rebind status = %d, want 403 Forbidden", status)
	}
}

func TestEgressProxyGuardrailsAndCleanShutdown(t *testing.T) {
	// 1. Oversized request header (> 64 KiB) returns 431.
	proxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode: EgressDenyAll,
	}, egressProxyOptions{
		headTimeout:        200 * time.Millisecond,
		maxConcurrentConns: 2,
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}

	oversized := "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nX-Pad: " + strings.Repeat("A", maxRequestHeadBytes+1024) + "\r\n\r\n"
	if status := rawProxyRequestStatus(t, proxy.Addr(), oversized); status != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("oversized header status = %d, want 431", status)
	}

	// 2. Stalled header read returns 408 Request Timeout.
	stalledConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(stalledConn, "GET http://example.com/ HTTP/1.1\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(stalledConn), nil)
	_ = stalledConn.Close()
	if err != nil {
		t.Fatalf("reading 408 response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Errorf("stalled header status = %d, want 408", resp.StatusCode)
	}

	// 3. Concurrency cap rejects connections beyond maxConcurrentConns.
	hold1, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold1.Close() }()
	hold2, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold2.Close() }()
	// Give the accept loop a moment to admit hold1 and hold2 into the semaphore.
	time.Sleep(30 * time.Millisecond)
	if status := rawProxyRequestStatus(t, proxy.Addr(), "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n"); status != http.StatusServiceUnavailable {
		t.Errorf("over-cap connection status = %d, want 503", status)
	}

	// 4. Close removes Unix socket file and exits all goroutines cleanly without leaks.
	sockPath := proxy.UnixSocketPath()
	if runtime.GOOS != "windows" {
		if sockPath == "" {
			t.Fatal("expected non-empty UnixSocketPath on unix")
		}
		if _, err := os.Stat(sockPath); err != nil {
			t.Fatalf("expected Unix socket %s to exist before Close: %v", sockPath, err)
		}
	}
	if err := proxy.Close(); err != nil {
		t.Fatalf("proxy.Close(): %v", err)
	}
	if sockPath != "" {
		if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
			t.Errorf("expected Unix socket %s to be removed after Close, stat err=%v", sockPath, err)
		}
		if _, err := os.Stat(filepath.Dir(sockPath)); !os.IsNotExist(err) {
			t.Errorf("expected Unix socket dir to be removed after Close, stat err=%v", err)
		}
	}

	// 5. Goroutine leak check across a fresh StartEgressProxy + Close cycle.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeG := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	p2, err := StartEgressProxy(ctx, EgressPolicy{Mode: EgressDenyAll})
	if err != nil {
		cancel()
		t.Fatalf("StartEgressProxy: %v", err)
	}
	p2Sock := p2.UnixSocketPath()
	cancel()
	if err := p2.Close(); err != nil {
		t.Fatalf("p2.Close: %v", err)
	}
	if p2Sock != "" {
		if _, err := os.Stat(p2Sock); !os.IsNotExist(err) {
			t.Errorf("expected p2 socket %s removed after Close, err=%v", p2Sock, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && runtime.NumGoroutine() > beforeG+1 {
		time.Sleep(20 * time.Millisecond)
	}
	if afterG := runtime.NumGoroutine(); afterG > beforeG+1 {
		t.Errorf("goroutine leak after StartEgressProxy/Close: before=%d after=%d", beforeG, afterG)
	}
}

func TestNetnsBridgeForwarderEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("Unix socket netns bridge test skipped on windows")
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "BRIDGED_OK:"+r.URL.Path)
	}))
	defer httpSrv.Close()
	httpAddr := httpSrv.Listener.Addr().(*net.TCPAddr)

	proxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"allowed.test"},
		DenyRawIPs:     true,
	}, egressProxyOptions{
		resolver: func(_ context.Context, host string) ([]netip.Addr, error) {
			if strings.EqualFold(host, "allowed.test") {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, fmt.Errorf("unexpected host %s", host)
		},
		allowLoopbackForTest: true,
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// A. Pure-Go StartLoopbackBridge forwarding TCP -> Unix socket -> EgressProxy.
	bridge, err := StartLoopbackBridge(t.Context(), proxy.UnixSocketPath())
	if err != nil {
		t.Fatalf("StartLoopbackBridge: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	bridgeURL, err := url.Parse(bridge.URL())
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(bridgeURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get(fmt.Sprintf("http://allowed.test:%d/go-bridge", httpAddr.Port))
	if err != nil {
		t.Fatalf("Go loopback bridge GET failed: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "BRIDGED_OK:/go-bridge" {
		t.Fatalf("Go loopback bridge = %d %q, want 200 BRIDGED_OK:/go-bridge", resp.StatusCode, body)
	}

	// B. Python netns bridge wrapper script (used inside Linux bwrap --unshare-net).
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skipf("python3 not installed, skipping Python netns bridge wrapper test: %v", err)
	}
	checkScript := fmt.Sprintf(`
import os, urllib.request, urllib.error

assert os.environ.get("HTTP_PROXY", "").startswith("http://127.0.0.1:"), os.environ.get("HTTP_PROXY")
assert os.environ.get("HTTPS_PROXY", "").startswith("http://127.0.0.1:"), os.environ.get("HTTPS_PROXY")

with urllib.request.urlopen("http://allowed.test:%d/py-bridge", timeout=5) as r:
    assert r.status == 200, r.status
    data = r.read().decode()
    assert data == "BRIDGED_OK:/py-bridge", data

for blocked in ("http://blocked.test:%d/", "http://93.184.216.34/", "http://169.254.169.254/latest/meta-data/"):
    try:
        urllib.request.urlopen(blocked, timeout=5)
        raise AssertionError("expected 403 for " + blocked)
    except urllib.error.HTTPError as e:
        assert e.code == 403, (blocked, e.code)

print("PY_NETNS_BRIDGE_OK")
`, httpAddr.Port, httpAddr.Port)

	wrapped, err := WrapArgvWithNetnsBridge(proxy.UnixSocketPath(), []string{netnsBridgePythonLookup(), "-c", checkScript})
	if err != nil {
		t.Fatalf("WrapArgvWithNetnsBridge: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...) // #nosec G204 -- test runs fixed python3 bridge
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PY_NETNS_BRIDGE_OK") {
		t.Fatalf("Python netns bridge failed: err=%v out=%q", err, out)
	}

	// Verify child non-zero exit code is propagated verbatim.
	exitWrapped, err := WrapArgvWithNetnsBridge(proxy.UnixSocketPath(), []string{"sh", "-c", "exit 42"})
	if err != nil {
		t.Fatalf("WrapArgvWithNetnsBridge(exit 42): %v", err)
	}
	exitCmd := exec.CommandContext(ctx, exitWrapped[0], exitWrapped[1:]...) // #nosec G204 -- test runs fixed python3 bridge
	exitErr := exitCmd.Run()
	var ee *exec.ExitError
	if !errors.As(exitErr, &ee) || ee.ExitCode() != 42 {
		t.Fatalf("expected exit code 42, got err=%v", exitErr)
	}
}

func TestLinuxBwrapNetnsProxyBridgeLive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("live bwrap netns test skipped on non-linux OS %s", runtime.GOOS)
	}
	if _, err := os.Stat(BwrapPath); err != nil {
		t.Skipf("live bwrap netns test skipped: %s unavailable: %v", BwrapPath, err)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := exec.CommandContext(probeCtx, BwrapPath, "--ro-bind", "/", "/", "--unshare-net", "--", "true").Run(); err != nil {
		t.Skipf("live bwrap netns test skipped: unprivileged bwrap --unshare-net unavailable here: %v", err)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "wt")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "BWRAP_BRIDGED_OK")
	}))
	defer httpSrv.Close()
	httpAddr := httpSrv.Listener.Addr().(*net.TCPAddr)

	hostOnlyLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hostOnlyLn.Close() }()
	_, hostOnlyPortStr, _ := net.SplitHostPort(hostOnlyLn.Addr().String())
	go func() {
		for {
			c, aErr := hostOnlyLn.Accept()
			if aErr != nil {
				return
			}
			_, _ = io.WriteString(c, "HOST_LOCALHOST_LEAKED\n")
			_ = c.Close()
		}
	}()

	proxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"allowed.test"},
		DenyRawIPs:     true,
	}, egressProxyOptions{
		resolver: func(_ context.Context, host string) ([]netip.Addr, error) {
			if strings.EqualFold(host, "allowed.test") {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, fmt.Errorf("unexpected host %s", host)
		},
		allowLoopbackForTest: true,
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	spec := WorkspaceSpec{
		Provider:        "shell",
		WorktreeRoot:    worktree,
		TmpDir:          tmpDir,
		HomeDir:         homeDir,
		EgressMode:      EgressAllowlist,
		ProxySocketPath: proxy.UnixSocketPath(),
	}

	script := fmt.Sprintf(`
import socket, urllib.request, urllib.error

# 1. Allowlisted domain succeeds via bridged proxy.
with urllib.request.urlopen("http://allowed.test:%d/", timeout=5) as r:
    assert r.status == 200 and r.read().decode() == "BWRAP_BRIDGED_OK"

# 2. Non-allowlisted domain and metadata fail via proxy.
for blocked in ("http://blocked.test:%d/", "http://169.254.169.254/latest/meta-data/"):
    try:
        urllib.request.urlopen(blocked, timeout=5)
        raise AssertionError("expected 403 for " + blocked)
    except urllib.error.HTTPError as e:
        assert e.code == 403, (blocked, e.code)

# 3. Direct host localhost port is unreachable inside --unshare-net.
try:
    s = socket.create_connection(("127.0.0.1", %s), timeout=1)
    s.close()
    raise AssertionError("host localhost port was reachable inside --unshare-net")
except OSError:
    pass

# 4. Direct connect to 169.254.169.254 fails inside --unshare-net.
try:
    s = socket.create_connection(("169.254.169.254", 80), timeout=1)
    s.close()
    raise AssertionError("169.254.169.254 was reachable inside --unshare-net")
except OSError:
    pass

print("BWRAP_LIVE_NETNS_OK")
`, httpAddr.Port, httpAddr.Port, hostOnlyPortStr)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wrapped, err := WrapCommand(ctx, spec, []string{netnsBridgePythonLookup(), "-c", script})
	if err != nil {
		t.Fatalf("WrapCommand: %v", err)
	}
	cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...) // #nosec G204 -- test runs fixed /usr/bin/bwrap
	cmd.Dir = worktree
	cmd.Env = SanitizedSandboxEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "BWRAP_LIVE_NETNS_OK") {
		t.Fatalf("live bwrap netns bridge test failed: err=%v out=%q", err, out)
	}
}

func rawProxyRequestStatus(t *testing.T, addr, rawReq string) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}
