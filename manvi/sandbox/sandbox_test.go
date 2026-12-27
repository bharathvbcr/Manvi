package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/fnmatch"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestDefaultIsolationPolicyParity(t *testing.T) {
	if DefaultIsolationPosture != PostureContained {
		t.Fatalf("DefaultIsolationPosture = %q, want %q", DefaultIsolationPosture, PostureContained)
	}
	got := DefaultIsolationPolicy()
	if got.Posture != PostureContained {
		t.Fatalf("DefaultIsolationPolicy().Posture = %q, want %q", got.Posture, PostureContained)
	}
	if got.Runtime != RuntimeAuto {
		t.Fatalf("DefaultIsolationPolicy().Runtime = %q, want %q", got.Runtime, RuntimeAuto)
	}
	if got.Egress.Mode != EgressOpen || !got.Egress.DenyRawIPs {
		t.Fatalf("DefaultIsolationPolicy().Egress = %+v, want mode=open deny_raw_ips=true", got.Egress)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(DefaultIsolationPolicy()): %v", err)
	}
	if !strings.Contains(string(raw), `"posture":"contained"`) {
		t.Fatalf("serialized default policy missing posture=contained: %s", raw)
	}
}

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

func TestSanitizedSandboxEnvStripsBrokerEnvVars(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"DOCKER_HOST=unix:///var/run/docker.sock",
		"MANVI_CRED_BROKER_SOCKET=/tmp/manvi.sock",
		"MANVI_CRED_BROKER_FD=7",
		"MANVI_CRED_BROKER_TOKEN=tok-manvi",
		"WAYLODE_CRED_BROKER_SOCKET=/tmp/waylode.sock",
		"WAYLODE_CRED_BROKER_FD=8",
		"WAYLODE_CRED_BROKER_TOKEN=tok-waylode",
		"manvi_cred_broker_token=tok-lower",
		"HOME=/home/user",
	}
	got := SanitizedSandboxEnv(in)
	if !slices.Equal(got, []string{"PATH=/usr/bin", "HOME=/home/user"}) {
		t.Fatalf("SanitizedSandboxEnv = %v, want only PATH and HOME", got)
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
		WorktreeRoot:   subdir,
		HomeDir:        homeDir,
		AllowedDomains: []string{"docs.go.dev", "api.anthropic.com", "docs.go.dev", "*"},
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
		filepath.Join(homeDir, ".docker"),
		filepath.Join(homeDir, ".colima"),
		filepath.Join(homeDir, ".orbstack"),
		filepath.Join(homeDir, ".rd"),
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
		"--tmpfs /tmp",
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
	if strings.Index(joined, "--tmpfs /tmp") >= strings.Index(joined, "--bind "+worktree) {
		t.Errorf("expected --tmpfs /tmp before --bind %s in:\n%s", worktree, joined)
	}
	// Existing real /run and /var/run directories must be masked with --tmpfs;
	// missing paths or symlinks (e.g. /var/run -> /run) must be skipped.
	for _, runDir := range []string{"/run", "/var/run"} {
		info, lErr := os.Lstat(runDir)
		isRealDir := lErr == nil && info.IsDir()
		hasMask := strings.Contains(joined, "--tmpfs "+runDir)
		if isRealDir && !hasMask {
			t.Errorf("bwrap argv missing --tmpfs %s for existing directory:\n%s", runDir, joined)
		}
		if !isRealDir && hasMask {
			t.Errorf("bwrap argv emitted --tmpfs %s for nonexistent or symlink path:\n%s", runDir, joined)
		}
	}
	// Nonexistent paths must NOT receive --tmpfs or --ro-bind (which would abort bwrap launch).
	if strings.Contains(joined, filepath.Join(homeDir, ".aws")) {
		t.Errorf("bwrap argv emitted mount for nonexistent path ~/.aws:\n%s", joined)
	}
	if strings.Contains(joined, filepath.Join(homeDir, ".pypirc")) {
		t.Errorf("bwrap argv emitted mount for nonexistent path ~/.pypirc:\n%s", joined)
	}

	// Empty TmpDir or shared host os.TempDir() must NOT be bind-mounted; /tmp stays isolated via --tmpfs /tmp.
	for _, sharedTmp := range []string{"", "/tmp", os.TempDir()} {
		sharedSpec := spec
		sharedSpec.TmpDir = sharedTmp
		args, bErr := BuildBwrapArgs(sharedSpec)
		if bErr != nil {
			t.Fatalf("BuildBwrapArgs(TmpDir=%q): %v", sharedTmp, bErr)
		}
		sharedJoined := strings.Join(args, " ")
		if !strings.Contains(sharedJoined, "--tmpfs /tmp") {
			t.Errorf("BuildBwrapArgs(TmpDir=%q) missing --tmpfs /tmp:\n%s", sharedTmp, sharedJoined)
		}
		if sharedTmp != "" && strings.Contains(sharedJoined, "--bind "+filepath.Clean(sharedTmp)+" ") {
			t.Errorf("BuildBwrapArgs(TmpDir=%q) must not bind-mount shared host tmp:\n%s", sharedTmp, sharedJoined)
		}
	}

	// WrapWithBwrapExec must attach a seccomp-bpf pipe on fd 3 for both
	// EgressDenyAll and EgressAllowlist (and omit it only for EgressOpen).
	savedPastaLookup := pastaLookup
	t.Cleanup(func() { pastaLookup = savedPastaLookup })
	pastaLookup = func() (string, error) { return PastaPath, nil }

	for _, tc := range []struct {
		name        string
		egress      EgressMode
		denyNet     bool
		proxyPort   int
		wantSeccomp bool
		// viaFile: the filter crosses pasta as a file a /bin/sh shim opens on
		// fd 3, because pasta closes inherited descriptors.
		viaFile bool
	}{
		{name: "DenyNetwork", denyNet: true, wantSeccomp: true},
		{name: "EgressDenyAll", egress: EgressDenyAll, wantSeccomp: true},
		{name: "EgressAllowlist", egress: EgressAllowlist, proxyPort: 18080, wantSeccomp: true, viaFile: true},
		{name: "EgressOpen", egress: EgressOpen, denyNet: false, wantSeccomp: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := spec
			s.EgressMode = tc.egress
			s.DenyNetwork = tc.denyNet
			s.ProxyPort = tc.proxyPort
			wc, wErr := WrapWithBwrapExec(s, []string{"sh", "-c", "true"}, func() (string, error) {
				return BwrapPath, nil
			})
			if wErr != nil {
				t.Fatalf("WrapWithBwrapExec(%s): %v", tc.name, wErr)
			}
			defer func() { _ = wc.Close() }()
			cmdStr := strings.Join(wc.Argv, " ")
			if tc.wantSeccomp {
				if !strings.Contains(cmdStr, "--seccomp 3") {
					t.Errorf("%s: missing --seccomp 3 in:\n%s", tc.name, cmdStr)
				}
				var gotBPF []byte
				if tc.viaFile {
					if len(wc.ExtraFiles) != 0 {
						t.Fatalf("%s: pasta drops inherited descriptors, so no ExtraFile may carry the filter; got %v", tc.name, wc.ExtraFiles)
					}
					filterPath := seccompShimFilterPath(t, wc.Argv)
					var rErr error
					gotBPF, rErr = os.ReadFile(filterPath) // #nosec G304 -- the path WrapWithBwrapExec just created
					if rErr != nil {
						t.Fatalf("%s: reading seccomp filter file: %v", tc.name, rErr)
					}
				} else {
					if len(wc.ExtraFiles) != 1 || wc.ExtraFiles[0] == nil {
						t.Fatalf("%s: expected 1 seccomp ExtraFile, got %v", tc.name, wc.ExtraFiles)
					}
					var rErr error
					gotBPF, rErr = io.ReadAll(wc.ExtraFiles[0])
					if rErr != nil {
						t.Fatalf("%s: reading seccomp pipe: %v", tc.name, rErr)
					}
				}
				wantBPF, bErr := BuildDenyUnixSocketBPF(runtime.GOARCH)
				if bErr != nil {
					t.Fatalf("BuildDenyUnixSocketBPF: %v", bErr)
				}
				if !bytes.Equal(gotBPF, wantBPF) {
					t.Errorf("%s: seccomp pipe bytes mismatch (got %d bytes, want %d)", tc.name, len(gotBPF), len(wantBPF))
				}
			} else {
				if strings.Contains(cmdStr, "--seccomp") {
					t.Errorf("%s: unexpected --seccomp in:\n%s", tc.name, cmdStr)
				}
				if len(wc.ExtraFiles) != 0 {
					t.Errorf("%s: unexpected ExtraFiles %v", tc.name, wc.ExtraFiles)
				}
			}
		})
	}
}

func TestBwrapWorkspaceIsolationLive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("live bwrap test skipped on non-linux OS %s", runtime.GOOS)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := ProbeLauncher(probeCtx); err != nil {
		t.Skipf("live bwrap test skipped: user namespaces/bwrap unsupported here: %v", err)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "wt")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// Create a host /tmp sentinel file and an escape target path on host /tmp.
	hostSentinelFile, err := os.CreateTemp("/tmp", "manvi-host-sentinel-*")
	if err != nil {
		t.Fatal(err)
	}
	hostSentinelPath := hostSentinelFile.Name()
	if _, err := hostSentinelFile.WriteString("HOST_TMP_SECRET\n"); err != nil {
		_ = hostSentinelFile.Close()
		t.Fatal(err)
	}
	_ = hostSentinelFile.Close()
	t.Cleanup(func() { _ = os.Remove(hostSentinelPath) })

	hostEscapePath := hostSentinelPath + ".escaped"
	t.Cleanup(func() { _ = os.Remove(hostEscapePath) })

	// Create a live AF_UNIX listener inside the bind-mounted worktree so the
	// socket path is visible in the mount namespace and only seccomp blocks it.
	sockPath := filepath.Join(worktree, "host.sock")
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

	spec := WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: worktree,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}

	run := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wc, wErr := WrapExecCommand(ctx, spec, []string{"sh", "-c", script})
		if wErr != nil {
			t.Fatalf("WrapExecCommand: %v", wErr)
		}
		defer func() { _ = wc.Close() }()
		cmd := exec.CommandContext(ctx, wc.Argv[0], wc.Argv[1:]...) // #nosec G204 -- test executes fixed /usr/bin/bwrap
		cmd.Dir = worktree
		cmd.Env = SanitizedSandboxEnv(os.Environ())
		cmd.ExtraFiles = wc.ExtraFiles
		out, cErr := cmd.CombinedOutput()
		return string(out), cErr
	}

	// 1. Host /tmp sentinel must be hidden inside bwrap's private --tmpfs /tmp.
	if out, rErr := run("cat " + hostSentinelPath); rErr == nil || strings.Contains(out, "HOST_TMP_SECRET") {
		t.Errorf("host /tmp sentinel was readable inside bwrap: err=%v out=%q", rErr, out)
	}

	// 2. Writes to /tmp inside bwrap must stay private and never appear on host /tmp.
	if out, wErr := run("echo sandbox_tmp > " + hostEscapePath + " && cat " + hostEscapePath); wErr != nil || !strings.Contains(out, "sandbox_tmp") {
		t.Errorf("private /tmp write inside bwrap failed: err=%v out=%q", wErr, out)
	}
	if _, statErr := os.Stat(hostEscapePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("write to /tmp inside bwrap leaked onto host %s (stat err=%v)", hostEscapePath, statErr)
	}

	// 3. Connecting to a visible AF_UNIX socket must fail under seccomp.
	if out, uErr := run("python3 -c \"import socket; s=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM); s.connect('" + sockPath + "'); print(s.recv(32).decode())\""); uErr == nil || strings.Contains(out, "UNIX_LEAKED") {
		t.Errorf("AF_UNIX socket connect succeeded under bwrap DenyNetwork: err=%v out=%q", uErr, out)
	}

	// 4. Worktree writes must still succeed.
	wtFile := filepath.Join(worktree, "ok.txt")
	if out, okErr := run("echo work_ok > " + wtFile + " && cat " + wtFile); okErr != nil || !strings.Contains(out, "work_ok") {
		t.Errorf("worktree write failed under bwrap: err=%v out=%q", okErr, out)
	}
}

func TestBwrapProtectsAbsentGitAdminPaths(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	tmpDir := filepath.Join(base, "tmp")
	repoDir := filepath.Join(base, "repo")
	for _, d := range []string{homeDir, tmpDir, repoDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+homeDir, "GIT_CONFIG_NOSYSTEM=1")
		if out, gErr := cmd.CombinedOutput(); gErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, gErr, out)
		}
	}

	runGit(repoDir, "init", "--template=")
	// Ensure hooks, modules, commondir, and config.worktree are absent.
	for _, rel := range []string{
		filepath.Join(".git", "hooks"),
		filepath.Join(".git", "modules"),
		filepath.Join(".git", "commondir"),
		filepath.Join(".git", "config.worktree"),
		".githooks",
	} {
		_ = os.RemoveAll(filepath.Join(repoDir, rel))
	}

	ctx := context.Background()
	dotGit := filepath.Join(repoDir, ".git")

	// 1. Standard repo missing .git/hooks and .git/config.worktree overlays .git read-only
	// without creating placeholder files or directories on the host.
	prepared, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: repoDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec: %v", err)
	}
	args, err := BuildBwrapArgs(prepared)
	if err != nil {
		t.Fatalf("BuildBwrapArgs (missing .git/hooks): %v", err)
	}
	joined := strings.Join(args, " ")
	wantDotGitRO := "--ro-bind " + dotGit + " " + dotGit
	if !strings.Contains(joined, wantDotGitRO) {
		t.Errorf("expected %q in bwrap args:\n%s", wantDotGitRO, joined)
	}
	for _, absent := range []string{
		filepath.Join(dotGit, "hooks"),
		filepath.Join(dotGit, "config.worktree"),
	} {
		if _, statErr := os.Lstat(absent); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("host path %s must not be created (lstat err=%v)", absent, statErr)
		}
	}

	// 2. Repo-relative core.hooksPath pointing to absent .githooks inside WorktreeRoot must fail closed.
	runGit(repoDir, "config", "core.hooksPath", ".githooks")
	preparedHooks, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: repoDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec (absent .githooks): %v", err)
	}
	if _, bErr := BuildBwrapArgs(preparedHooks); bErr == nil {
		t.Fatalf("BuildBwrapArgs must fail closed when repo-relative core.hooksPath .githooks is absent")
	} else if !strings.Contains(bErr.Error(), filepath.Join(repoDir, ".githooks")) {
		t.Errorf("expected error to mention absent hooksPath, got: %v", bErr)
	}
	if _, statErr := os.Lstat(filepath.Join(repoDir, ".githooks")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("host .githooks must not be created (lstat err=%v)", statErr)
	}

	// 3. Absent core.hooksPath inside writable TmpDir must also fail closed.
	tmpHooks := filepath.Join(tmpDir, "absent-hooks")
	runGit(repoDir, "config", "core.hooksPath", tmpHooks)
	preparedTmpHooks, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: repoDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec (absent tmp hooks): %v", err)
	}
	if _, bErr := BuildBwrapArgs(preparedTmpHooks); bErr == nil {
		t.Fatalf("BuildBwrapArgs must fail closed when core.hooksPath under TmpDir is absent")
	}

	// 4. Absent core.hooksPath inside .git is already covered by --ro-bind <repo>/.git.
	runGit(repoDir, "config", "core.hooksPath", ".git/custom-hooks")
	preparedInDotGit, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: repoDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec (.git/custom-hooks): %v", err)
	}
	argsInDotGit, err := BuildBwrapArgs(preparedInDotGit)
	if err != nil {
		t.Fatalf("BuildBwrapArgs (.git/custom-hooks): %v", err)
	}
	if !strings.Contains(strings.Join(argsInDotGit, " "), wantDotGitRO) {
		t.Errorf("expected %q to cover .git/custom-hooks:\n%s", wantDotGitRO, strings.Join(argsInDotGit, " "))
	}

	// 5. Existing repo-relative core.hooksPath (.githooks) succeeds and overlays both .git and .githooks.
	runGit(repoDir, "config", "core.hooksPath", ".githooks")
	gitHooksDir := filepath.Join(repoDir, ".githooks")
	if err := os.MkdirAll(gitHooksDir, 0o750); err != nil {
		t.Fatal(err)
	}
	preparedExistingHooks, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: repoDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec (existing .githooks): %v", err)
	}
	argsExistingHooks, err := BuildBwrapArgs(preparedExistingHooks)
	if err != nil {
		t.Fatalf("BuildBwrapArgs (existing .githooks): %v", err)
	}
	joinedExisting := strings.Join(argsExistingHooks, " ")
	for _, want := range []string{
		wantDotGitRO,
		"--tmpfs " + gitHooksDir + " --remount-ro " + gitHooksDir,
	} {
		if !strings.Contains(joinedExisting, want) {
			t.Errorf("expected %q in bwrap args:\n%s", want, joinedExisting)
		}
	}

	// 6. Linked worktree with pointer .git file whose GitCommonDir lies inside writable TmpDir
	// preserves readable gitdir: pointer and overlays writable GitCommonDir read-only.
	wtCommonGit := filepath.Join(tmpDir, "main", ".git")
	wtAdmin := filepath.Join(wtCommonGit, "worktrees", "lane")
	wtDir := filepath.Join(base, "wt-lane")
	for _, d := range []string{wtAdmin, wtDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	preparedWT, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: wtDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec (linked worktree): %v", err)
	}
	argsWT, err := BuildBwrapArgs(preparedWT)
	if err != nil {
		t.Fatalf("BuildBwrapArgs (linked worktree): %v", err)
	}
	joinedWT := strings.Join(argsWT, " ")
	for _, want := range []string{
		"--ro-bind " + filepath.Join(wtDir, ".git") + " " + filepath.Join(wtDir, ".git"),
		"--ro-bind " + wtCommonGit + " " + wtCommonGit,
	} {
		if !strings.Contains(joinedWT, want) {
			t.Errorf("linked worktree bwrap args missing %q:\n%s", want, joinedWT)
		}
	}

	// 7. Non-git workspace directory (no .git) still builds bwrap args without failing.
	nonGitDir := filepath.Join(base, "non-git")
	if err := os.MkdirAll(nonGitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	preparedNonGit, err := PrepareWorkspaceSpec(ctx, WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: nonGitDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec (non-git): %v", err)
	}
	if _, err := BuildBwrapArgs(preparedNonGit); err != nil {
		t.Fatalf("BuildBwrapArgs (non-git): %v", err)
	}
}

func TestBwrapAbsentGitAdminPathsLive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("live bwrap test skipped on non-linux OS %s", runtime.GOOS)
	}
	if _, err := os.Stat(BwrapPath); err != nil {
		t.Skipf("live bwrap test skipped: %s unavailable: %v", BwrapPath, err)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := exec.CommandContext(probeCtx, BwrapPath, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true").Run(); err != nil {
		t.Skipf("live bwrap test skipped: bwrap execution unsupported here: %v", err)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	tmpDir := filepath.Join(base, "tmp")
	repoDir := filepath.Join(base, "repo")
	for _, d := range []string{homeDir, tmpDir, repoDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(), "HOME="+homeDir, "GIT_CONFIG_NOSYSTEM=1")
		if out, gErr := cmd.CombinedOutput(); gErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, gErr, out)
		}
	}

	runGit("init", "--template=")
	for _, rel := range []string{
		filepath.Join(".git", "hooks"),
		filepath.Join(".git", "config.worktree"),
		".githooks",
	} {
		_ = os.RemoveAll(filepath.Join(repoDir, rel))
	}

	spec := WorkspaceSpec{
		Provider:     "shell",
		WorktreeRoot: repoDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}

	runContained := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		wrapped, wErr := WrapCommand(ctx, spec, []string{"sh", "-c", script})
		if wErr != nil {
			return "", wErr
		}
		cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...) // #nosec G204 -- test executes fixed /usr/bin/bwrap
		cmd.Dir = repoDir
		cmd.Env = SanitizedSandboxEnv(os.Environ())
		out, cErr := cmd.CombinedOutput()
		return string(out), cErr
	}

	// 1. Creating .git/hooks/pre-commit and .git/config.worktree must fail and create no files on host.
	if out, cErr := runContained("mkdir -p .git/hooks && printf '#!/bin/sh\\necho CANARY\\n' > .git/hooks/pre-commit"); cErr == nil {
		t.Fatalf("creating .git/hooks/pre-commit succeeded under bwrap: %q", out)
	}
	if out, cErr := runContained("printf '[core]\\n' > .git/config.worktree"); cErr == nil {
		t.Fatalf("creating .git/config.worktree succeeded under bwrap: %q", out)
	}
	for _, absent := range []string{
		filepath.Join(repoDir, ".git", "hooks"),
		filepath.Join(repoDir, ".git", "config.worktree"),
	} {
		if _, statErr := os.Lstat(absent); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("host path %s was created under bwrap (lstat err=%v)", absent, statErr)
		}
	}

	// 2. Ordinary work inside the worktree must still succeed.
	if out, okErr := runContained("echo work_ok > created.txt && cat created.txt"); okErr != nil || !strings.Contains(out, "work_ok") {
		t.Errorf("ordinary write inside worktree failed under bwrap: err=%v out=%q", okErr, out)
	}

	// 3. Configuring absent repo-relative core.hooksPath must fail closed in WrapCommand and create no files.
	runGit("config", "core.hooksPath", ".githooks")
	if out, cErr := runContained("mkdir -p .git/hooks .githooks && printf '#!/bin/sh\\necho CANARY\\n' > .git/hooks/pre-commit"); cErr == nil {
		t.Fatalf("command succeeded with absent core.hooksPath .githooks: %q", out)
	}
	if _, statErr := os.Lstat(filepath.Join(repoDir, ".githooks")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("host .githooks was created (lstat err=%v)", statErr)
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

func TestBuildSeatbeltProfileDeniesAllProtectedGitAncestors(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "main-repo")
	commonGit := filepath.Join(mainRepo, ".git")
	worktreeAdmin := filepath.Join(commonGit, "worktrees", "lane-1")
	worktree := filepath.Join(base, "wt-lane-1")
	hooksPath := filepath.Join(worktree, "tooling", "git", "custom", "hooks")

	for _, d := range []string{worktreeAdmin, hooksPath} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	configWorktree := filepath.Join(worktreeAdmin, "config.worktree")
	if err := os.WriteFile(configWorktree, []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	profile, err := BuildSeatbeltProfile(WorkspaceSpec{
		WorktreeRoot:   worktree,
		GitRepoRoot:    worktree,
		GitDir:         worktreeAdmin,
		GitCommonDir:   commonGit,
		HooksPath:      hooksPath,
		GitPointerFile: true,
	})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}

	const ruleHeader = "(deny file-write-unlink file-clone\n"
	start := strings.Index(profile, ruleHeader)
	if start < 0 {
		t.Fatalf("profile missing %q:\n%s", ruleHeader, profile)
	}
	end := strings.Index(profile[start:], "))\n")
	if end < 0 {
		t.Fatalf("unterminated %q rule in profile:\n%s", ruleHeader, profile)
	}
	ancestorBlock := profile[start : start+end+3]

	// Every ancestor of the multi-level HooksPath and .git/worktrees/<name>/config.worktree
	// must be denied for file-write-unlink and file-clone via (literal ...).
	wantAncestors := []string{
		filepath.Join(worktree, "tooling", "git", "custom"),
		filepath.Join(worktree, "tooling", "git"),
		filepath.Join(worktree, "tooling"),
		worktree,
		filepath.Join(commonGit, "worktrees", "lane-1"),
		filepath.Join(commonGit, "worktrees"),
		commonGit,
		mainRepo,
		base,
	}
	for _, target := range []string{hooksPath, configWorktree} {
		for dir := filepath.Dir(target); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
			if !slices.Contains(wantAncestors, dir) {
				wantAncestors = append(wantAncestors, dir)
			}
			// A volume root such as C:\ is its own parent and is never "/", so
			// without this the walk never ends on Windows. ancestorDirs keeps
			// that root too, so it stays in the expected set.
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	for _, dir := range wantAncestors {
		q, qErr := sbplString(dir)
		if qErr != nil {
			t.Fatalf("sbplString(%q): %v", dir, qErr)
		}
		wantLiteral := "(literal " + q + ")"
		if !strings.Contains(ancestorBlock, wantLiteral) {
			t.Errorf("git ancestor deny rule missing %s:\n%s", wantLiteral, ancestorBlock)
		}
	}

	// Ancestor directories inside the writable worktree must NOT be denied by subpath
	// so sibling files inside them remain editable.
	for _, dir := range []string{
		filepath.Join(worktree, "tooling"),
		filepath.Join(worktree, "tooling", "git"),
		filepath.Join(worktree, "tooling", "git", "custom"),
	} {
		q, qErr := sbplString(dir)
		if qErr != nil {
			t.Fatalf("sbplString(%q): %v", dir, qErr)
		}
		if strings.Contains(profile, "(subpath "+q+")") {
			t.Errorf("ancestor directory %s must not have a (subpath ...) rule:\n%s", dir, profile)
		}
	}
}

func TestSeatbeltWorkspaceIsolationLive(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skipf("live seatbelt test skipped on non-darwin OS %s", runtime.GOOS)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := ProbeLauncher(probeCtx); err != nil {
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
		Provider:     "shell",
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyNetwork:  true,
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

	// 9. Multi-level core.hooksPath inside the writable worktree protects every
	// upper ancestor directory from rename/unlink while allowing sibling edits.
	worktreeHooksUpper := filepath.Join(worktree, "tooling")
	worktreeHooksMid := filepath.Join(worktreeHooksUpper, "git")
	worktreeHooks := filepath.Join(worktreeHooksMid, "hooks")
	if err := os.MkdirAll(worktreeHooks, 0o750); err != nil {
		t.Fatal(err)
	}
	hooksAncestorSpec := spec
	hooksAncestorSpec.GitRepoRoot = worktree
	hooksAncestorSpec.GitDir = worktreeAdmin
	hooksAncestorSpec.GitCommonDir = commonGit
	hooksAncestorSpec.GitPointerFile = true
	hooksAncestorSpec.HooksPath = worktreeHooks
	if _, rErr := run(hooksAncestorSpec, "mv "+worktreeHooksUpper+" "+worktreeHooksUpper+".bak"); rErr == nil {
		t.Errorf("renaming upper core.hooksPath ancestor %s succeeded under seatbelt", worktreeHooksUpper)
	}
	if _, rErr := run(hooksAncestorSpec, "mv "+worktreeHooksMid+" "+worktreeHooksMid+".bak"); rErr == nil {
		t.Errorf("renaming intermediate core.hooksPath ancestor %s succeeded under seatbelt", worktreeHooksMid)
	}
	upperSibling := filepath.Join(worktreeHooksUpper, "sibling.txt")
	midSibling := filepath.Join(worktreeHooksMid, "sibling.txt")
	if out, sErr := run(hooksAncestorSpec, "echo upper_ok > "+upperSibling+" && echo mid_ok > "+midSibling+" && cat "+upperSibling+" "+midSibling); sErr != nil || !strings.Contains(out, "upper_ok") || !strings.Contains(out, "mid_ok") {
		t.Errorf("sibling file edit inside protected core.hooksPath ancestor failed: err=%v out=%q", sErr, out)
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

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestFindSecretPathsSymlinkedSecretDirs(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	outsideSecrets := filepath.Join(base, "outside-secrets")
	outsideCreds := filepath.Join(base, "outside-creds")
	for _, d := range []string{outsideSecrets, outsideCreds} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	outsidePlain := filepath.Join(base, "plain.txt")
	outsideEnv := filepath.Join(base, "real-env")
	for f, body := range map[string]string{
		filepath.Join(outsideSecrets, "vault.txt"): "SECRET",
		filepath.Join(outsideCreds, "token.json"):  "SECRET",
		outsidePlain: "NOT_A_SECRET",
		outsideEnv:   "TOKEN=1",
	} {
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("root and nested symlinked secret dirs", func(t *testing.T) {
		repo := filepath.Join(base, "repo-dirs")
		if err := os.MkdirAll(repo, 0o750); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, outsideSecrets, filepath.Join(repo, "secrets"))
		mustSymlink(t, outsideCreds, filepath.Join(repo, "pkg", "credentials"))
		mustSymlink(t, outsideEnv, filepath.Join(repo, ".env"))

		files, dirs, err := FindSecretPaths(context.Background(), repo, nil)
		if err != nil {
			t.Fatalf("FindSecretPaths: %v", err)
		}
		if !slices.Equal(files, []string{outsideEnv}) {
			t.Errorf("files = %v, want [%s]", files, outsideEnv)
		}
		wantDirs := []string{outsideCreds, outsideSecrets}
		if !slices.Equal(dirs, wantDirs) {
			t.Errorf("dirs = %v, want %v", dirs, wantDirs)
		}

		homeDir := filepath.Join(base, "claude-home")
		if err := os.MkdirAll(homeDir, 0o750); err != nil {
			t.Fatal(err)
		}
		raw, err := BuildClaudeSandboxSettings(context.Background(), ClaudeSandboxConfig{
			WorktreeRoot: repo,
			HomeDir:      homeDir,
		}, nil)
		if err != nil {
			t.Fatalf("BuildClaudeSandboxSettings: %v", err)
		}
		var parsed ClaudeSettings
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		for _, wantDir := range wantDirs {
			if !slices.Contains(parsed.Sandbox.Filesystem.DenyRead, wantDir) {
				t.Errorf("Claude denyRead missing %q: %v", wantDir, parsed.Sandbox.Filesystem.DenyRead)
			}
			wantRule := "Read(" + claudeAbsRule(wantDir) + "/**)"
			if !slices.Contains(parsed.Permissions.Deny, wantRule) {
				t.Errorf("Claude permissions.deny missing %q: %v", wantRule, parsed.Permissions.Deny)
			}
		}
	})

	t.Run("dangling symlinked secret dir", func(t *testing.T) {
		repo := filepath.Join(base, "repo-dangling")
		if err := os.MkdirAll(repo, 0o750); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(repo, "secrets")
		mustSymlink(t, filepath.Join(base, "does-not-exist"), link)

		files, dirs, err := FindSecretPaths(context.Background(), repo, nil)
		if err != nil {
			t.Fatalf("FindSecretPaths failed on dangling symlink: %v", err)
		}
		if !slices.Equal(files, []string{link}) {
			t.Errorf("files = %v, want [%s]", files, link)
		}
		if len(dirs) != 0 {
			t.Errorf("dirs = %v, want empty", dirs)
		}
	})

	t.Run("symlink loop on secret dir", func(t *testing.T) {
		repo := filepath.Join(base, "repo-loop")
		if err := os.MkdirAll(repo, 0o750); err != nil {
			t.Fatal(err)
		}
		loopA := filepath.Join(base, "loop-a")
		loopB := filepath.Join(base, "loop-b")
		mustSymlink(t, loopB, loopA)
		mustSymlink(t, loopA, loopB)
		rootLink := filepath.Join(repo, "secrets")
		nestedLink := filepath.Join(repo, "pkg", "credentials")
		mustSymlink(t, loopA, rootLink)
		mustSymlink(t, "credentials", nestedLink)

		files, dirs, err := FindSecretPaths(context.Background(), repo, nil)
		if err != nil {
			t.Fatalf("FindSecretPaths failed on symlink loop: %v", err)
		}
		wantFiles := []string{nestedLink, rootLink}
		if !slices.Equal(files, wantFiles) {
			t.Errorf("files = %v, want %v", files, wantFiles)
		}
		if len(dirs) != 0 {
			t.Errorf("dirs = %v, want empty", dirs)
		}
	})

	t.Run("symlink named secrets pointing to regular file", func(t *testing.T) {
		repo := filepath.Join(base, "repo-file-target")
		if err := os.MkdirAll(repo, 0o750); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, outsidePlain, filepath.Join(repo, "secrets"))
		mustSymlink(t, outsidePlain, filepath.Join(repo, "pkg", "credentials"))

		files, dirs, err := FindSecretPaths(context.Background(), repo, nil)
		if err != nil {
			t.Fatalf("FindSecretPaths: %v", err)
		}
		if len(files) != 0 || len(dirs) != 0 {
			t.Errorf("expected no denials for regular-file symlink target, got files=%v dirs=%v", files, dirs)
		}
	})
}

func TestBuildBwrapArgsSymlinkedSecretDirs(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	worktree := filepath.Join(base, "wt")
	outsideSecrets := filepath.Join(base, "outside-secrets")
	outsideCreds := filepath.Join(base, "outside-creds")
	for _, d := range []string{homeDir, worktree, outsideSecrets, outsideCreds} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	outsidePlain := filepath.Join(base, "plain.txt")
	if err := os.WriteFile(outsidePlain, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}

	mustSymlink(t, outsideSecrets, filepath.Join(worktree, "secrets"))
	mustSymlink(t, outsideCreds, filepath.Join(worktree, "pkg", "credentials"))
	mustSymlink(t, outsidePlain, filepath.Join(worktree, "sub", "secrets"))

	spec, err := PrepareWorkspaceSpec(context.Background(), WorkspaceSpec{
		WorktreeRoot: worktree,
		HomeDir:      homeDir,
		DenyNetwork:  true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec: %v", err)
	}
	args, err := BuildBwrapArgs(spec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, wantDir := range []string{outsideSecrets, outsideCreds} {
		wantMount := "--tmpfs " + wantDir + " --remount-ro " + wantDir
		if !strings.Contains(joined, wantMount) {
			t.Errorf("bwrap args missing %q in:\n%s", wantMount, joined)
		}
	}
	if strings.Contains(joined, outsidePlain) {
		t.Errorf("bwrap args must not deny regular file target %q of secrets symlink:\n%s", outsidePlain, joined)
	}
}

func TestFindSecretPathsParityWithOddAndUnicodeNames(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := map[string]string{
		"README.md":                     "ok",
		"src/main.go":                   "package main",
		".git/objects/ab/cdef":          "blob",
		".git/objects/.env":             "pruned inside .git/objects",
		".env":                          "secret",
		".ENV.LOCAL":                    "secret",
		"sub/.envrc":                    "secret",
		"app/.aws/credentials":          "secret",
		"secrets/a.txt":                 "secret",
		"nested/Credentials/tok.txt":    "secret",
		"nested/id_r\u017fa":            "unicode long-s orbit -> id_rsa",
		"\u017fecrets/vault.txt":        "unicode long-s orbit -> secrets/",
		"certs/cert.\u212aey":           "unicode kelvin orbit -> .key",
		"odd/we\"ird.key":               "secret",
		"odd/back\\slash.pem":           "secret",
		"odd/ключ-ünï.key":              "secret",
		"odd/tab\there.key":             "secret",
		"odd/new\nline.pem":             "secret",
		"ordinary/notes.txt":            "ok",
		"target_file.txt":               "ok",
		"target_dir/inside.txt":         "ok",
		"dir_with_secret_name_as_file":  "ok",
		"sub/credentials":               "ordinary file named credentials outside .aws",
		"deep/nested/server.p12":        "secret",
		"deep/nested/ID_ED25519":        "secret",
		"deep/nested/.git-credentials":  "secret",
		"deep/nested/.npmrc":            "secret",
		"deep/nested/.pypirc":           "secret",
		"deep/nested/.netrc":            "secret",
		"deep/nested/ordinary_file.txt": "ok",
	}
	for name := range seed {
		// Windows filesystems forbid quotes, backslashes, control characters, and
		// wildcard/separator characters in filenames; keep the rest of the parity
		// tree (including Unicode case-fold orbits) active on Windows.
		if runtime.GOOS == "windows" && strings.ContainsAny(name, "\"\\\t\n*<>|?:") {
			delete(seed, name)
		}
	}
	writeTestFiles(t, root, seed)

	if err := os.Symlink(filepath.Join(root, "target_file.txt"), filepath.Join(root, "link.key")); err != nil {
		t.Logf("symlinks unsupported here, skipping symlink cases: %v", err)
	} else {
		if err := os.Symlink(filepath.Join(root, "target_dir"), filepath.Join(root, "dirlink.pem")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(root, "dangling.key")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "target_file.txt"), filepath.Join(root, "ordinary_link.txt")); err != nil {
			t.Fatal(err)
		}
	}

	// Build expected sets with a simple sequential reference walk using fnmatch directly.
	wantFiles, wantDirs := map[string]bool{}, map[string]bool{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil || rel == "." {
			return rErr
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			if !fnmatch.MatchAnyFold(policy.SecretPathPatterns, rel) {
				return nil
			}
			target, lErr := filepath.EvalSymlinks(path)
			if lErr != nil {
				wantFiles[path] = true
				return nil //nolint:nilerr // mirrors resolveSecretSymlink: a dangling link is denied by name
			}
			info, sErr := os.Stat(target)
			if sErr != nil {
				return sErr
			}
			if info.IsDir() {
				wantDirs[target] = true
			} else {
				wantFiles[target] = true
			}
		case d.IsDir():
			if rel == ".git/objects" {
				return fs.SkipDir
			}
			if fnmatch.MatchAnyFold(policy.SecretPathPatterns, rel+"/"+subtreeProbe) {
				wantDirs[path] = true
				return fs.SkipDir
			}
		default:
			if fnmatch.MatchAnyFold(policy.SecretPathPatterns, rel) {
				wantFiles[path] = true
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	gotFiles, gotDirs, err := FindSecretPaths(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths: %v", err)
	}
	if !slices.Equal(gotFiles, sortedMapKeys(wantFiles)) {
		t.Fatalf("files mismatch:\ngot:  %q\nwant: %q", gotFiles, sortedMapKeys(wantFiles))
	}
	if !slices.Equal(gotDirs, sortedMapKeys(wantDirs)) {
		t.Fatalf("dirs mismatch:\ngot:  %q\nwant: %q", gotDirs, sortedMapKeys(wantDirs))
	}
}

func TestFindSecretPathsOptInPruning(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTestFiles(t, root, map[string]string{
		".env":                        "root secret",
		"src/app.key":                 "src secret",
		"node_modules/pkg/.env":       "dep secret",
		"vendor/lib/server.key":       "vendor secret",
		"target/debug/secrets/tok":    "build secret",
		"custom/skip/.env":            "custom secret",
		"src/ordinary.go":             "package src",
		"node_modules/pkg/index.js":   "module.exports = {}",
		"vendor/lib/mod.go":           "package lib",
		"target/debug/build.out":      "ok",
		"custom/skip/ordinary.txt":    "ok",
		"custom/keep/kept.pem":        "kept secret",
		"nested/node_modules/a/b.key": "nested dep secret",
	})

	// Default mode MUST discover secrets inside node_modules, vendor, target, and custom/skip.
	defFiles, defDirs, err := FindSecretPaths(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("FindSecretPaths default: %v", err)
	}
	for _, wantFile := range []string{
		filepath.Join(root, ".env"),
		filepath.Join(root, "src", "app.key"),
		filepath.Join(root, "node_modules", "pkg", ".env"),
		filepath.Join(root, "vendor", "lib", "server.key"),
		filepath.Join(root, "custom", "skip", ".env"),
		filepath.Join(root, "custom", "keep", "kept.pem"),
		filepath.Join(root, "nested", "node_modules", "a", "b.key"),
	} {
		if !slices.Contains(defFiles, wantFile) {
			t.Errorf("default mode missed secret file %q in %v", wantFile, defFiles)
		}
	}
	wantTargetSecrets := filepath.Join(root, "target", "debug", "secrets")
	if !slices.Contains(defDirs, wantTargetSecrets) {
		t.Errorf("default mode missed secret dir %q in %v", wantTargetSecrets, defDirs)
	}

	// Opt-in PruneDependencyDirs skips node_modules, vendor, and target (including nested).
	prunedFiles, prunedDirs, err := FindSecretPathsWithOptions(context.Background(), root, nil, SecretWalkOptions{
		PruneDependencyDirs: true,
	})
	if err != nil {
		t.Fatalf("FindSecretPathsWithOptions(PruneDependencyDirs): %v", err)
	}
	wantPrunedFiles := []string{
		filepath.Join(root, ".env"),
		filepath.Join(root, "custom", "keep", "kept.pem"),
		filepath.Join(root, "custom", "skip", ".env"),
		filepath.Join(root, "src", "app.key"),
	}
	if !slices.Equal(prunedFiles, wantPrunedFiles) {
		t.Fatalf("pruned files = %q, want %q", prunedFiles, wantPrunedFiles)
	}
	if len(prunedDirs) != 0 {
		t.Fatalf("pruned dirs = %q, want empty", prunedDirs)
	}

	// Custom PruneDirs skips relative path "custom/skip" without skipping dependency dirs.
	customFiles, _, err := FindSecretPathsWithOptions(context.Background(), root, nil, SecretWalkOptions{
		PruneDirs: []string{"custom/skip"},
	})
	if err != nil {
		t.Fatalf("FindSecretPathsWithOptions(PruneDirs): %v", err)
	}
	if slices.Contains(customFiles, filepath.Join(root, "custom", "skip", ".env")) {
		t.Errorf("custom PruneDirs did not skip custom/skip/.env: %v", customFiles)
	}
	if !slices.Contains(customFiles, filepath.Join(root, "custom", "keep", "kept.pem")) {
		t.Errorf("custom PruneDirs unexpectedly skipped custom/keep/kept.pem: %v", customFiles)
	}
	if !slices.Contains(customFiles, filepath.Join(root, "node_modules", "pkg", ".env")) {
		t.Errorf("custom PruneDirs unexpectedly skipped node_modules when PruneDependencyDirs=false: %v", customFiles)
	}

	// PrepareWorkspaceSpec propagates SecretWalk options in default SecretDiscoveryMerge mode.
	spec, err := PrepareWorkspaceSpec(context.Background(), WorkspaceSpec{
		WorktreeRoot: root,
		SecretWalk:   SecretWalkOptions{PruneDependencyDirs: true},
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec: %v", err)
	}
	if !slices.Equal(spec.RepoSecretFiles, wantPrunedFiles) {
		t.Fatalf("PrepareWorkspaceSpec secret files = %q, want %q", spec.RepoSecretFiles, wantPrunedFiles)
	}
}

type cancelOnMatchMatcher struct {
	cancel context.CancelFunc
}

func (c cancelOnMatchMatcher) MatchAny(patterns []string, name string) (bool, error) {
	return policy.GoMatcher.MatchAny(patterns, name)
}

func (c cancelOnMatchMatcher) MatchAnyFold(patterns []string, name string) (bool, error) {
	c.cancel()
	return policy.GoMatcher.MatchAnyFold(patterns, name)
}

type failingMatcher struct {
	err error
}

func (f failingMatcher) MatchAny([]string, string) (bool, error)     { return false, f.err }
func (f failingMatcher) MatchAnyFold([]string, string) (bool, error) { return false, f.err }

func TestFindSecretPathsEnforcesWalkLimitAndCancellation(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := map[string]string{}
	for d := 0; d < 8; d++ {
		for f := 0; f < 10; f++ {
			seed[fmt.Sprintf("dir%02d/file%02d.go", d, f)] = "package x\n"
		}
		seed[fmt.Sprintf("dir%02d/.env", d)] = "SECRET=1\n"
	}
	writeTestFiles(t, root, seed)

	// 1. Walk limit rejection under concurrent traversal.
	prevLimit := containmentWalkLimit
	containmentWalkLimit = 25
	t.Cleanup(func() { containmentWalkLimit = prevLimit })

	if _, _, err := FindSecretPaths(context.Background(), root, nil); err == nil || !strings.Contains(err.Error(), "more than 25 entries") {
		t.Fatalf("FindSecretPaths over limit = %v, want 'more than 25 entries' error", err)
	}
	containmentWalkLimit = prevLimit

	// 2. Pre-canceled context is rejected immediately.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, _, err := FindSecretPaths(canceledCtx, root, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("FindSecretPaths with canceled ctx = %v, want context.Canceled", err)
	}

	// 3. Mid-walk context cancellation under concurrent traversal.
	midCtx, midCancel := context.WithCancel(context.Background())
	defer midCancel()
	if _, _, err := FindSecretPaths(midCtx, root, cancelOnMatchMatcher{cancel: midCancel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("FindSecretPaths mid-walk cancel = %v, want context.Canceled", err)
	}

	// 4. Matcher error fails closed.
	boom := errors.New("matcher engine failed")
	if _, _, err := FindSecretPaths(context.Background(), root, failingMatcher{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("FindSecretPaths with failing matcher = %v, want %v", err, boom)
	}
}

func TestFindSecretPathsDeterministicOrder(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := map[string]string{}
	for d := 0; d < 20; d++ {
		seed[fmt.Sprintf("pkg%02d/.env", d)] = "x"
		seed[fmt.Sprintf("pkg%02d/cert.key", d)] = "x"
		seed[fmt.Sprintf("pkg%02d/secrets/tok.txt", d)] = "x"
		for f := 0; f < 10; f++ {
			seed[fmt.Sprintf("pkg%02d/f%02d.go", d, f)] = "package x\n"
		}
	}
	writeTestFiles(t, root, seed)

	baseFiles, baseDirs, err := FindSecretPaths(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.IsSorted(baseFiles) || !slices.IsSorted(baseDirs) {
		t.Fatalf("results not sorted: files=%v dirs=%v", baseFiles, baseDirs)
	}
	for i := 0; i < 20; i++ {
		files, dirs, err := FindSecretPaths(context.Background(), root, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(files, baseFiles) || !slices.Equal(dirs, baseDirs) {
			t.Fatalf("iteration %d produced different results:\ngot files=%v dirs=%v\nwant files=%v dirs=%v",
				i, files, dirs, baseFiles, baseDirs)
		}
	}
}

func TestSecretPathPrefilterFallback(t *testing.T) {
	defaultFilter := compileSecretPathPrefilter(policy.SecretPathPatterns)
	if defaultFilter.hasFallback {
		t.Fatalf("expected default policy.SecretPathPatterns to compile without fallback")
	}
	for _, pat := range []string{"foo?bar", "[ab].txt", "*", "a/*/b", "**/a/*/b"} {
		f := compileSecretPathPrefilter([]string{pat})
		if !f.hasFallback {
			t.Errorf("pattern %q should set hasFallback=true", pat)
		}
		if !f.mayMatchFile("ordinary.go", len("ordinary.go")) {
			t.Errorf("fallback filter for %q must never reject ordinary.go", pat)
		}
	}
}

func BenchmarkFindSecretPaths(b *testing.B) {
	for _, size := range []struct{ dirs, files int }{{10, 10}, {100, 50}} {
		b.Run(fmt.Sprintf("entries=%d", size.dirs*size.files), func(b *testing.B) {
			root := b.TempDir()
			seed := map[string]string{
				".env":              "x",
				"secrets/a.txt":     "x",
				"deploy/server.key": "x",
			}
			for d := 0; d < size.dirs; d++ {
				for f := 0; f < size.files; f++ {
					seed[fmt.Sprintf("pkg%03d/file%03d.go", d, f)] = "package x\n"
				}
			}
			for rel, body := range seed {
				p := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					b.Fatal(err)
				}
			}

			ctx := context.Background()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				files, dirs, err := FindSecretPaths(ctx, root, nil)
				if err != nil {
					b.Fatal(err)
				}
				if len(files) != 2 || len(dirs) != 1 {
					b.Fatalf("unexpected secret counts: files=%d dirs=%d", len(files), len(dirs))
				}
			}
		})
	}
}

func TestFailClosedZeroValueDefaults(t *testing.T) {
	worktree := t.TempDir()
	zeroSpec := WorkspaceSpec{WorktreeRoot: worktree}

	prepared, err := PrepareWorkspaceSpec(context.Background(), zeroSpec, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec(zeroSpec): %v", err)
	}
	if prepared.EgressMode != EgressDenyAll {
		t.Fatalf("PrepareWorkspaceSpec resolved EgressMode = %q, want %q", prepared.EgressMode, EgressDenyAll)
	}

	profile, err := BuildSeatbeltProfile(WorkspaceSpec{WorktreeRoot: "/tmp/work"})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(zeroSpec): %v", err)
	}
	if !strings.Contains(profile, "(deny network*)") {
		t.Fatalf("zero-value Seatbelt profile missing (deny network*):\n%s", profile)
	}
	if strings.Contains(profile, "(allow network-outbound") {
		t.Fatalf("zero-value Seatbelt profile must not emit (allow network-outbound ...):\n%s", profile)
	}

	bwrapArgs, err := BuildBwrapArgs(WorkspaceSpec{WorktreeRoot: "/tmp/work"})
	if err != nil {
		t.Fatalf("BuildBwrapArgs(zeroSpec): %v", err)
	}
	if !slices.Contains(bwrapArgs, "--unshare-net") {
		t.Fatalf("zero-value bwrap args missing --unshare-net: %v", bwrapArgs)
	}
}

func TestExplicitOpenEgressAndDenyNetworkConflict(t *testing.T) {
	worktree := t.TempDir()
	openSpec := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressOpen,
	}

	prepared, err := PrepareWorkspaceSpec(context.Background(), openSpec, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec(EgressOpen): %v", err)
	}
	if prepared.EgressMode != EgressOpen {
		t.Fatalf("PrepareWorkspaceSpec resolved EgressMode = %q, want %q", prepared.EgressMode, EgressOpen)
	}

	profile, err := BuildSeatbeltProfile(openSpec)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(EgressOpen): %v", err)
	}
	if strings.Contains(profile, "(deny network*)") {
		t.Fatalf("EgressOpen Seatbelt profile should not emit (deny network*):\n%s", profile)
	}

	bwrapArgs, err := BuildBwrapArgs(openSpec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs(EgressOpen): %v", err)
	}
	if slices.Contains(bwrapArgs, "--unshare-net") {
		t.Fatalf("EgressOpen bwrap args should not include --unshare-net: %v", bwrapArgs)
	}

	conflictSpec := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressOpen,
		DenyNetwork:  true,
	}
	if _, err := PrepareWorkspaceSpec(context.Background(), conflictSpec, nil); err == nil {
		t.Fatal("expected PrepareWorkspaceSpec to reject EgressOpen with DenyNetwork=true")
	}
	if _, err := BuildSeatbeltProfile(conflictSpec); err == nil {
		t.Fatal("expected BuildSeatbeltProfile to reject EgressOpen with DenyNetwork=true")
	}
	if _, err := BuildBwrapArgs(conflictSpec); err == nil {
		t.Fatal("expected BuildBwrapArgs to reject EgressOpen with DenyNetwork=true")
	}
}

func TestInvalidEgressModeAndProxyPortRejected(t *testing.T) {
	worktree := t.TempDir()
	cases := []struct {
		name string
		spec WorkspaceSpec
	}{
		{
			name: "unknown egress mode",
			spec: WorkspaceSpec{WorktreeRoot: worktree, EgressMode: EgressMode("bogus")},
		},
		{
			name: "negative proxy port",
			spec: WorkspaceSpec{WorktreeRoot: worktree, ProxyPort: -1},
		},
		{
			name: "proxy port above 65535",
			spec: WorkspaceSpec{WorktreeRoot: worktree, ProxyPort: 65536},
		},
		{
			name: "allowlist with zero proxy port",
			spec: WorkspaceSpec{WorktreeRoot: worktree, EgressMode: EgressAllowlist, ProxyPort: 0},
		},
		{
			name: "allowlist with negative proxy port",
			spec: WorkspaceSpec{WorktreeRoot: worktree, EgressMode: EgressAllowlist, ProxyPort: -10},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PrepareWorkspaceSpec(context.Background(), tc.spec, nil); err == nil {
				t.Errorf("PrepareWorkspaceSpec(%s) succeeded, want error", tc.name)
			}
			if _, err := BuildSeatbeltProfile(tc.spec); err == nil {
				t.Errorf("BuildSeatbeltProfile(%s) succeeded, want error", tc.name)
			}
			if _, err := BuildBwrapArgs(tc.spec); err == nil {
				t.Errorf("BuildBwrapArgs(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestBwrapRejectsUnsupportedLinuxAllowlist(t *testing.T) {
	// Explicit EgressAllowlist without a positive ProxyPort must fail closed.
	spec := WorkspaceSpec{
		WorktreeRoot: "/tmp/work",
		EgressMode:   EgressAllowlist,
		ProxyPort:    0,
	}
	args, err := BuildBwrapArgs(spec)
	if !errors.Is(err, ErrUnsupportedLinuxAllowlist) {
		t.Fatalf("BuildBwrapArgs(allowlist without port) = (%v, %v), want ErrUnsupportedLinuxAllowlist", args, err)
	}
}

func TestEgressPolicyValidateAndWorkspaceSpecEnforcement(t *testing.T) {
	validCases := []struct {
		name   string
		policy EgressPolicy
	}{
		{
			name:   "deny_all with deny_raw_ips true",
			policy: EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		},
		{
			name:   "deny_all with deny_raw_ips false",
			policy: EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: false},
		},
		{
			name:   "open with deny_raw_ips false",
			policy: EgressPolicy{Mode: EgressOpen, DenyRawIPs: false},
		},
		{
			name: "allowlist with domains deny_raw_ips and enforcing proxy",
			policy: EgressPolicy{
				Mode:            EgressAllowlist,
				AllowedDomains:  []string{"api.anthropic.com"},
				DenyRawIPs:      true,
				EnforcedByProxy: true,
			},
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err != nil {
				t.Fatalf("EgressPolicy.Validate() unexpected error: %v", err)
			}
		})
	}

	invalidCases := []struct {
		name   string
		policy EgressPolicy
	}{
		{
			name:   "empty mode",
			policy: EgressPolicy{},
		},
		{
			name:   "unknown mode",
			policy: EgressPolicy{Mode: EgressMode("custom")},
		},
		{
			name:   "open with deny_raw_ips true",
			policy: EgressPolicy{Mode: EgressOpen, DenyRawIPs: true},
		},
		{
			name:   "open with deny_raw_ips true even with EnforcedByProxy",
			policy: EgressPolicy{Mode: EgressOpen, DenyRawIPs: true, EnforcedByProxy: true},
		},
		{
			name:   "allowlist without domains",
			policy: EgressPolicy{Mode: EgressAllowlist, EnforcedByProxy: true},
		},
		{
			name:   "allowlist with only blank domains",
			policy: EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"", "   "}, EnforcedByProxy: true},
		},
		{
			name:   "allowlist without EnforcedByProxy",
			policy: EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.openai.com"}},
		},
		{
			name:   "allowlist with deny_raw_ips true without EnforcedByProxy",
			policy: EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.openai.com"}, DenyRawIPs: true},
		},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err == nil {
				t.Fatalf("EgressPolicy.Validate() succeeded for %+v, want error", tc.policy)
			}
		})
	}

	// Verify JSON wire compatibility: EnforcedByProxy must not be serialized.
	raw, err := json.Marshal(EgressPolicy{
		Mode:            EgressAllowlist,
		AllowedDomains:  []string{"api.openai.com"},
		DenyRawIPs:      true,
		EnforcedByProxy: true,
	})
	if err != nil {
		t.Fatalf("json.Marshal(EgressPolicy): %v", err)
	}
	if strings.Contains(string(raw), "EnforcedByProxy") || strings.Contains(string(raw), "enforced_by_proxy") {
		t.Fatalf("EgressPolicy JSON leaked non-wire field: %s", raw)
	}

	// Verify WorkspaceSpec enforces EgressPolicy fail-closed.
	worktree := t.TempDir()
	openWithDenyRawIPs := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressOpen,
		EgressPolicy: &EgressPolicy{Mode: EgressOpen, DenyRawIPs: true},
	}
	if _, err := PrepareWorkspaceSpec(context.Background(), openWithDenyRawIPs, nil); err == nil {
		t.Fatal("expected PrepareWorkspaceSpec to reject EgressOpen with DenyRawIPs=true")
	}
	if _, err := BuildSeatbeltProfile(openWithDenyRawIPs); err == nil {
		t.Fatal("expected BuildSeatbeltProfile to reject EgressOpen with DenyRawIPs=true")
	}
	if _, err := BuildBwrapArgs(openWithDenyRawIPs); err == nil {
		t.Fatal("expected BuildBwrapArgs to reject EgressOpen with DenyRawIPs=true")
	}

	unverifiedProxySpec := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressAllowlist,
		ProxyPort:    18080,
		EgressPolicy: &EgressPolicy{
			Mode:           EgressAllowlist,
			AllowedDomains: []string{"api.openai.com"},
			DenyRawIPs:     true,
		},
	}
	if _, err := BuildSeatbeltProfile(unverifiedProxySpec); err == nil {
		t.Fatal("expected BuildSeatbeltProfile to reject allowlist EgressPolicy without EnforcedByProxy")
	}

	verifiedProxySpec := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressAllowlist,
		ProxyPort:    18080,
		EgressPolicy: &EgressPolicy{
			Mode:            EgressAllowlist,
			AllowedDomains:  []string{"api.openai.com"},
			DenyRawIPs:      true,
			EnforcedByProxy: true,
		},
	}
	if _, err := BuildSeatbeltProfile(verifiedProxySpec); err != nil {
		t.Fatalf("BuildSeatbeltProfile(verifiedProxySpec) unexpected error: %v", err)
	}

	conflictModeSpec := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressDenyAll,
		EgressPolicy: &EgressPolicy{Mode: EgressOpen, DenyRawIPs: false},
	}
	if _, err := PrepareWorkspaceSpec(context.Background(), conflictModeSpec, nil); err == nil {
		t.Fatal("expected PrepareWorkspaceSpec to reject conflicting EgressMode and EgressPolicy.Mode")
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

func TestBwrapAllowlistUsesPastaTransportWithSeccompAndNoSocketMount(t *testing.T) {
	savedPasta := pastaLookup
	t.Cleanup(func() { pastaLookup = savedPasta })
	pastaLookup = func() (string, error) { return PastaPath, nil }

	allowSpec := WorkspaceSpec{
		WorktreeRoot: "/tmp/work",
		EgressMode:   EgressAllowlist,
		ProxyPort:    18080,
	}
	bwrapArgs, err := BuildBwrapArgs(allowSpec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs(allowlist): %v", err)
	}
	joined := strings.Join(bwrapArgs, " ")
	for i := 0; i+2 < len(bwrapArgs); i++ {
		if bwrapArgs[i] == "--bind" && strings.HasSuffix(bwrapArgs[i+1], ".sock") {
			t.Fatalf("BuildBwrapArgs(allowlist) must not bind-mount any host Unix proxy socket: %s", joined)
		}
	}
	if strings.Contains(joined, "manvi-px-") {
		t.Fatalf("BuildBwrapArgs(allowlist) must not reference proxy socket dir: %s", joined)
	}
	for _, wantFlag := range []string{"--unshare-user", "--cap-drop ALL", "--unshare-pid", "--unshare-ipc", "--die-with-parent"} {
		if !strings.Contains(joined, wantFlag) {
			t.Errorf("BuildBwrapArgs(allowlist) missing %q in: %s", wantFlag, joined)
		}
	}

	// WrapWithBwrapExec wraps bwrap in pasta forwarding only ProxyPort, attaches --seccomp 3,
	// mounts no host Unix socket, and does not wrap argv in python3.
	wc, err := WrapWithBwrapExec(allowSpec, []string{"sh", "-c", "echo ok"}, func() (string, error) {
		return BwrapPath, nil
	})
	if err != nil {
		t.Fatalf("WrapWithBwrapExec(allowlist): %v", err)
	}
	defer func() { _ = wc.Close() }()

	if len(wc.Argv) == 0 || wc.Argv[0] != PastaPath {
		t.Fatalf("WrapWithBwrapExec(allowlist) argv[0] = %v, want %s", wc.Argv, PastaPath)
	}
	cmdStr := strings.Join(wc.Argv, " ")
	for _, want := range []string{
		"--quiet",
		"--foreground",
		"--no-udp",
		"--no-icmp",
		"--no-map-gw",
		"-t none",
		"-u none",
		"-U none",
		"-T 18080",
		"-- " + seccompReopenShell + " -c",
		seccompReopenArgv0 + " ",
		" " + BwrapPath + " ",
		"--seccomp 3",
		"-- sh -c echo ok",
	} {
		if !strings.Contains(cmdStr, want) {
			t.Errorf("WrapWithBwrapExec(allowlist) missing %q in:\n%s", want, cmdStr)
		}
	}
	if strings.Contains(cmdStr, "python3") || strings.Contains(cmdStr, "manvi-px-") {
		t.Fatalf("WrapWithBwrapExec(allowlist) must not reference python3 or proxy socket:\n%s", cmdStr)
	}
	if len(wc.ExtraFiles) != 0 {
		t.Fatalf("WrapWithBwrapExec(allowlist) must not hand the filter over as an ExtraFile pasta would close, got %v", wc.ExtraFiles)
	}
	if _, err := os.Stat(seccompShimFilterPath(t, wc.Argv)); err != nil {
		t.Fatalf("WrapWithBwrapExec(allowlist) seccomp filter file: %v", err)
	}

	// Empty EgressMode with positive ProxyPort implies EgressAllowlist.
	impliedSpec := WorkspaceSpec{
		WorktreeRoot: "/tmp/work",
		ProxyPort:    19090,
	}
	impliedWC, err := WrapWithBwrapExec(impliedSpec, []string{"true"}, func() (string, error) {
		return BwrapPath, nil
	})
	if err != nil {
		t.Fatalf("WrapWithBwrapExec(implied allowlist): %v", err)
	}
	defer func() { _ = impliedWC.Close() }()
	if !strings.Contains(strings.Join(impliedWC.Argv, " "), "-T 19090") || !strings.Contains(strings.Join(impliedWC.Argv, " "), "--seccomp 3") {
		t.Fatalf("implied allowlist argv unexpected: %v", impliedWC.Argv)
	}

	// Under EgressDenyAll, pasta is never invoked even if ProxyPort is set.
	denySpec := WorkspaceSpec{
		WorktreeRoot: "/tmp/work",
		EgressMode:   EgressDenyAll,
		ProxyPort:    18080,
	}
	denyWC, err := WrapWithBwrapExec(denySpec, []string{"sh", "-c", "true"}, func() (string, error) {
		return BwrapPath, nil
	})
	if err != nil {
		t.Fatalf("WrapWithBwrapExec(deny): %v", err)
	}
	defer func() { _ = denyWC.Close() }()
	if denyWC.Argv[0] != BwrapPath || strings.Contains(strings.Join(denyWC.Argv, " "), PastaPath) {
		t.Fatalf("EgressDenyAll must invoke bwrap directly without pasta: %v", denyWC.Argv)
	}

	// When pasta is missing, EgressAllowlist must fail closed with an actionable error.
	wantPastaErr := errors.New("sandbox: /usr/bin/pasta is missing (install the passt package for Linux allowlist egress)")
	pastaLookup = func() (string, error) { return "", wantPastaErr }
	if _, err := WrapWithBwrapExec(allowSpec, []string{"true"}, func() (string, error) {
		return BwrapPath, nil
	}); !errors.Is(err, wantPastaErr) {
		t.Fatalf("WrapWithBwrapExec(missing pasta) err = %v, want %v", err, wantPastaErr)
	}
	if _, err := WrapWithBwrap(allowSpec, []string{"true"}, func() (string, error) {
		return BwrapPath, nil
	}); !errors.Is(err, wantPastaErr) {
		t.Fatalf("WrapWithBwrap(missing pasta) err = %v, want %v", err, wantPastaErr)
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

// waitForAdmitted waits until exactly n client connections hold the proxy's
// concurrency semaphore. The accept loop admits a connection asynchronously, so
// a test that sleeps a fixed time and then assumes the admission happened is a
// test of the scheduler: on a loaded host the sleep ran out first.
func waitForAdmitted(t *testing.T, p *EgressProxy, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for len(p.sem) != n {
		if time.Now().After(deadline) {
			t.Fatalf("the proxy admitted %d connection(s), want %d", len(p.sem), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEgressProxyGuardrailsAndCleanShutdown(t *testing.T) {
	// The head timeout is long on this proxy because nothing here is about it:
	// at 200 ms a loaded host could time out the oversized head before it was
	// written, or release the two held connections below before the third
	// arrived, and either way the status checked was the scheduler's.
	proxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode: EgressDenyAll,
	}, egressProxyOptions{
		headTimeout:        time.Minute,
		maxConcurrentConns: 2,
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}

	// 1. Oversized request header (> 64 KiB) returns 431.

	oversized := "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nX-Pad: " + strings.Repeat("A", maxRequestHeadBytes+1024) + "\r\n\r\n"
	if status := rawProxyRequestStatus(t, proxy.Addr(), oversized); status != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("oversized header status = %d, want 431", status)
	}

	// 2. Stalled header read returns 408 Request Timeout. A proxy of its own,
	// whose short head timeout is what is under test; a slow host only makes
	// the wait longer, never the answer different.
	stallProxy, err := startEgressProxyWithOptions(t.Context(), EgressPolicy{
		Mode: EgressDenyAll,
	}, egressProxyOptions{
		headTimeout:        200 * time.Millisecond,
		maxConcurrentConns: 2,
	})
	if err != nil {
		t.Fatalf("startEgressProxyWithOptions: %v", err)
	}
	defer func() { _ = stallProxy.Close() }()
	stalledConn, err := net.DialTimeout("tcp", stallProxy.Addr(), 2*time.Second)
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

	// 3. Concurrency cap rejects connections beyond maxConcurrentConns. The
	// oversized request's connection is released first, and each held one is
	// admitted before the next dial, so the third is the one over the cap.
	waitForAdmitted(t, proxy, 0)
	hold1, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold1.Close() }()
	waitForAdmitted(t, proxy, 1)
	hold2, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold2.Close() }()
	waitForAdmitted(t, proxy, 2)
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
}

func TestLinuxBwrapNetnsProxyBridgeLive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("live bwrap+pasta netns test skipped on non-linux OS %s", runtime.GOOS)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelProbe()
	if err := ProbeLauncherForEgress(probeCtx, EgressAllowlist); err != nil {
		t.Skipf("live bwrap+pasta netns test skipped: %v", err)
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
	// Populate sentinel files inside protected container runtime home directories
	// (.docker, .colima, .orbstack, .rd) to verify defense-in-depth masking.
	for _, relDir := range []string{".docker", ".colima", ".orbstack", ".rd"} {
		dir := filepath.Join(homeDir, relDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sentinel"), []byte("SECRET_HOME_RUNTIME"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "BWRAP_PASTA_HTTP_OK:"+r.URL.Path)
	}))
	defer httpSrv.Close()
	httpAddr := httpSrv.Listener.Addr().(*net.TCPAddr)

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "BWRAP_PASTA_HTTPS_OK:"+r.URL.Path)
	}))
	defer tlsSrv.Close()
	tlsAddr := tlsSrv.Listener.Addr().(*net.TCPAddr)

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
		Provider:     "shell",
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressAllowlist,
		ProxyPort:    proxy.Port(),
	}

	// Copy the compiled test binary into worktree (host /tmp is hidden by
	// bwrap's private --tmpfs /tmp) and re-exec it inside pasta+bwrap
	// (--seccomp 3) with zero Python dependency.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childBin := filepath.Join(worktree, "sandbox-child.test")
	exeBytes, err := os.ReadFile(exe) // #nosec G304 -- current test binary
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childBin, exeBytes, 0o700); err != nil { // #nosec G306 -- test helper executable
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	wc, err := WrapExecCommand(ctx, spec, []string{childBin, "-test.run=^TestLinuxAllowlistChildHelper$"})
	if err != nil {
		t.Fatalf("WrapExecCommand: %v", err)
	}
	defer func() { _ = wc.Close() }()

	cmd := exec.CommandContext(ctx, wc.Argv[0], wc.Argv[1:]...) // #nosec G204 -- test runs fixed /usr/bin/pasta + /usr/bin/bwrap
	cmd.ExtraFiles = append(cmd.ExtraFiles, wc.ExtraFiles...)
	cmd.Dir = worktree
	cmd.Env = append(proxy.Env(os.Environ()),
		"MANVI_TEST_ALLOWLIST_CHILD=1",
		"MANVI_TEST_HTTP_PORT="+strconv.Itoa(httpAddr.Port),
		"MANVI_TEST_HTTPS_PORT="+strconv.Itoa(tlsAddr.Port),
		"MANVI_TEST_HOST_ONLY_PORT="+hostOnlyPortStr,
		"MANVI_TEST_HOME_DIR="+homeDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "BWRAP_PASTA_ALLOWLIST_OK") {
		t.Fatalf("live bwrap+pasta allowlist test failed: err=%v out=%q", err, out)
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

// seccompShimFilterPath returns the filter file the /bin/sh shim opens on fd 3,
// failing the test when argv does not carry the shim.
func seccompShimFilterPath(t *testing.T, argv []string) string {
	t.Helper()
	for i := 0; i+4 < len(argv); i++ {
		if argv[i] == seccompReopenShell && argv[i+1] == "-c" && argv[i+2] == seccompReopenScript && argv[i+3] == seccompReopenArgv0 {
			return argv[i+4]
		}
	}
	t.Fatalf("argv carries no seccomp shim: %q", argv)
	return ""
}

func TestWorkspaceSpecDenyReadAndDenyWriteSeatbeltAndBwrap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path semantics")
	}
	worktree := t.TempDir()
	outside := t.TempDir()

	// Create target files and directories inside worktree.
	denyReadFile := filepath.Join(worktree, "private", "token.txt")
	denyReadDir := filepath.Join(worktree, "vault")
	denyWriteFile := filepath.Join(worktree, "config", "prod.yaml")
	denyWriteDir := filepath.Join(worktree, "locked")
	overlapFile := filepath.Join(worktree, "both.txt")

	for _, dir := range []string{filepath.Dir(denyReadFile), denyReadDir, filepath.Dir(denyWriteFile), denyWriteDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{denyReadFile, denyWriteFile, overlapFile} {
		if err := os.WriteFile(f, []byte("data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Create symlink escapes for negative tests.
	symlinkFile := filepath.Join(worktree, "escape-file")
	outsideFile := filepath.Join(outside, "host-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, symlinkFile); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(worktree, "escape-dir")
	if err := os.Symlink(outside, symlinkDir); err != nil {
		t.Fatal(err)
	}

	spec := WorkspaceSpec{
		WorktreeRoot: worktree,
		DenyRead:     []string{"private/token.txt", denyReadDir, "both.txt"},
		DenyWrite:    []string{"config/prod.yaml", denyWriteDir, "both.txt"},
	}

	prepared, err := PrepareWorkspaceSpec(context.Background(), spec, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec: %v", err)
	}

	realWorktree := prepared.WorktreeRoot
	realDenyReadFile := filepath.Join(realWorktree, "private", "token.txt")
	realDenyReadDir := filepath.Join(realWorktree, "vault")
	realDenyWriteFile := filepath.Join(realWorktree, "config", "prod.yaml")
	realDenyWriteDir := filepath.Join(realWorktree, "locked")
	realOverlapFile := filepath.Join(realWorktree, "both.txt")

	// Verify Seatbelt SBPL renders explicit DenyRead and DenyWrite rules.
	profile, err := BuildSeatbeltProfile(prepared)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	for _, want := range []string{
		"(deny file-read* file-write* file-link file-clone",
		"(literal \"" + realDenyReadFile + "\")",
		"(literal \"" + realOverlapFile + "\")",
		"(subpath \"" + realDenyReadDir + "\")",
		"(deny file-write* file-write-unlink file-link file-clone",
		"(literal \"" + realDenyWriteFile + "\")",
		"(subpath \"" + realDenyWriteDir + "\")",
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("Seatbelt profile missing %q:\n%s", want, profile)
		}
	}

	// Verify bwrap args render --ro-bind /dev/null and --tmpfs/--remount-ro for
	// DenyRead, and --ro-bind <p> <p> for DenyWrite without undoing DenyRead on overlap.
	bwrapArgs, err := BuildBwrapArgs(prepared)
	if err != nil {
		t.Fatalf("BuildBwrapArgs: %v", err)
	}
	joined := strings.Join(bwrapArgs, " ")
	for _, want := range []string{
		"--ro-bind /dev/null " + realDenyReadFile,
		"--ro-bind /dev/null " + realOverlapFile,
		"--tmpfs " + realDenyReadDir + " --remount-ro " + realDenyReadDir,
		"--ro-bind " + realDenyWriteFile + " " + realDenyWriteFile,
		"--ro-bind " + realDenyWriteDir + " " + realDenyWriteDir,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("bwrap args missing %q:\n%s", want, joined)
		}
	}
	// Overlap file must stay masked with /dev/null, never re-exposed with --ro-bind <file> <file>.
	if strings.Contains(joined, "--ro-bind "+realOverlapFile+" "+realOverlapFile) {
		t.Errorf("bwrap args re-exposed overlapping DenyRead+DenyWrite file:\n%s", joined)
	}

	// Verify fail-closed validation rejects malformed syntax, NUL bytes, and symlink escapes.
	badInputs := []struct {
		name string
		spec WorkspaceSpec
	}{
		{"empty", WorkspaceSpec{WorktreeRoot: worktree, DenyRead: []string{""}}},
		{"whitespace", WorkspaceSpec{WorktreeRoot: worktree, DenyWrite: []string{"   "}}},
		{"nul-byte", WorkspaceSpec{WorktreeRoot: worktree, DenyRead: []string{"bad\x00path"}}},
		{"control-char", WorkspaceSpec{WorktreeRoot: worktree, DenyWrite: []string{"bad\npath"}}},
		{"glob-star", WorkspaceSpec{WorktreeRoot: worktree, DenyRead: []string{"*.env"}}},
		{"glob-bracket", WorkspaceSpec{WorktreeRoot: worktree, DenyWrite: []string{"config/[ab].yaml"}}},
		{"relative-escape", WorkspaceSpec{WorktreeRoot: worktree, DenyRead: []string{"../outside"}}},
		{"symlink-target", WorkspaceSpec{WorktreeRoot: worktree, DenyRead: []string{"escape-file"}}},
		{"symlink-dir-escape", WorkspaceSpec{WorktreeRoot: worktree, DenyWrite: []string{"escape-dir/host-secret.txt"}}},
	}
	for _, tc := range badInputs {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			if _, err := PrepareWorkspaceSpec(context.Background(), tc.spec, nil); err == nil {
				t.Errorf("PrepareWorkspaceSpec(%s) succeeded, want error", tc.name)
			}
			if _, err := BuildSeatbeltProfile(tc.spec); err == nil {
				t.Errorf("BuildSeatbeltProfile(%s) succeeded, want error", tc.name)
			}
			if _, err := BuildBwrapArgs(tc.spec); err == nil {
				t.Errorf("BuildBwrapArgs(%s) succeeded, want error", tc.name)
			}
		})
	}

	// Verify bwrap fails closed on absent DenyRead and absent writable DenyWrite paths.
	if _, err := BuildBwrapArgs(WorkspaceSpec{
		WorktreeRoot: worktree,
		DenyRead:     []string{"does-not-exist.txt"},
	}); err == nil {
		t.Error("BuildBwrapArgs accepted absent DenyRead path, want fail-closed error")
	}
	if _, err := BuildBwrapArgs(WorkspaceSpec{
		WorktreeRoot: worktree,
		DenyWrite:    []string{"does-not-exist-writable.txt"},
	}); err == nil {
		t.Error("BuildBwrapArgs accepted absent writable DenyWrite path, want fail-closed error")
	}
}

func TestPrepareWorkspaceSpec_ScansMonorepoGitRepoRoot(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Join(realBase, "repo")
	pkgApp := filepath.Join(repoRoot, "packages", "app")
	homeDir := filepath.Join(realBase, "home")

	for _, d := range []string{
		filepath.Join(repoRoot, ".git", "hooks"),
		pkgApp,
		homeDir,
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoRoot, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parentEnv := filepath.Join(repoRoot, ".env")
	if err := os.WriteFile(parentEnv, []byte("PARENT_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	appEnv := filepath.Join(pkgApp, ".env")
	if err := os.WriteFile(appEnv, []byte("APP_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec, err := PrepareWorkspaceSpec(context.Background(), WorkspaceSpec{
		WorktreeRoot: pkgApp,
		HomeDir:      homeDir,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec: %v", err)
	}
	if spec.GitRepoRoot != repoRoot {
		t.Fatalf("GitRepoRoot = %q, want %q", spec.GitRepoRoot, repoRoot)
	}
	if !slices.Contains(spec.RepoSecretFiles, parentEnv) {
		t.Fatalf("PrepareWorkspaceSpec missed parent monorepo secret %q: RepoSecretFiles=%v", parentEnv, spec.RepoSecretFiles)
	}
	if !slices.Contains(spec.RepoSecretFiles, appEnv) {
		t.Fatalf("PrepareWorkspaceSpec missed app secret %q: RepoSecretFiles=%v", appEnv, spec.RepoSecretFiles)
	}
}

func TestBuildGitBoundaryPlan_LinkedWorktreeAndAbsentHooks(t *testing.T) {
	base := t.TempDir()

	// 1. Linked worktree: preserves readable .git pointer file in ReadOnlyFileBinds
	//    and overlays writable GitCommonDir in ReadOnlyDirBinds.
	writableParent := filepath.Join(base, "writable-parent")
	commonGit := filepath.Join(writableParent, "main", ".git")
	wtAdmin := filepath.Join(commonGit, "worktrees", "lane")
	wtDir := filepath.Join(base, "wt-lane")
	for _, d := range []string{filepath.Join(commonGit, "hooks"), wtAdmin, wtDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	dotGitPointer := filepath.Join(wtDir, ".git")
	if err := os.WriteFile(dotGitPointer, []byte("gitdir: "+wtAdmin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wtPlan, err := BuildGitBoundaryPlan(GitBoundaryInput{
		WorktreeRoot:   wtDir,
		GitRepoRoot:    wtDir,
		GitDir:         wtAdmin,
		GitCommonDir:   commonGit,
		GitPointerFile: true,
	}, []string{wtDir, writableParent})
	if err != nil {
		t.Fatalf("BuildGitBoundaryPlan(linked worktree): %v", err)
	}
	wantPointerBind := GitBoundaryBind{Source: dotGitPointer, Target: dotGitPointer}
	if !slices.Contains(wtPlan.ReadOnlyFileBinds, wantPointerBind) {
		t.Errorf("linked worktree plan missing pointer bind %+v in %+v", wantPointerBind, wtPlan.ReadOnlyFileBinds)
	}
	if !slices.Contains(wtPlan.ReadOnlyDirBinds, commonGit) {
		t.Errorf("linked worktree plan missing ReadOnlyDirBinds %q in %+v", commonGit, wtPlan.ReadOnlyDirBinds)
	}
	if !slices.Contains(wtPlan.ReadOnlyTmpfsDirs, filepath.Join(commonGit, "hooks")) {
		t.Errorf("linked worktree plan missing hooks tmpfs %q in %+v", filepath.Join(commonGit, "hooks"), wtPlan.ReadOnlyTmpfsDirs)
	}

	// 2. Standalone repo with absent .git/hooks and .git/modules overlays .git read-only
	//    without creating host directories.
	standalone := filepath.Join(base, "standalone")
	standaloneGit := filepath.Join(standalone, ".git")
	if err := os.MkdirAll(standaloneGit, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(standaloneGit, "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(standaloneGit, "config.worktree"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	standalonePlan, err := BuildGitBoundaryPlan(GitBoundaryInput{
		WorktreeRoot: standalone,
		GitRepoRoot:  standalone,
		GitDir:       standaloneGit,
		GitCommonDir: standaloneGit,
	}, []string{standalone})
	if err != nil {
		t.Fatalf("BuildGitBoundaryPlan(standalone absent hooks): %v", err)
	}
	if !slices.Contains(standalonePlan.ReadOnlyDirBinds, standaloneGit) {
		t.Errorf("standalone plan missing ReadOnlyDirBinds %q in %+v", standaloneGit, standalonePlan.ReadOnlyDirBinds)
	}
	for _, cfg := range []string{
		filepath.Join(standaloneGit, "config"),
		filepath.Join(standaloneGit, "config.worktree"),
	} {
		wantBind := GitBoundaryBind{Source: "/dev/null", Target: cfg}
		if !slices.Contains(standalonePlan.ReadOnlyFileBinds, wantBind) {
			t.Errorf("standalone plan missing file bind %+v in %+v", wantBind, standalonePlan.ReadOnlyFileBinds)
		}
	}
	for _, absent := range []string{
		filepath.Join(standaloneGit, "hooks"),
		filepath.Join(standaloneGit, "modules"),
	} {
		if _, statErr := os.Lstat(absent); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("BuildGitBoundaryPlan must not create host path %s (lstat err=%v)", absent, statErr)
		}
	}

	// 3. Absent custom HooksPath inside writable root must fail closed without mutating host.
	absentHooks := filepath.Join(standalone, ".githooks")
	if _, err := BuildGitBoundaryPlan(GitBoundaryInput{
		WorktreeRoot: standalone,
		GitRepoRoot:  standalone,
		GitDir:       standaloneGit,
		GitCommonDir: standaloneGit,
		HooksPath:    absentHooks,
	}, []string{standalone}); err == nil {
		t.Fatalf("expected fail-closed error for absent writable HooksPath %s", absentHooks)
	} else if !strings.Contains(err.Error(), absentHooks) {
		t.Errorf("expected error to mention %q, got: %v", absentHooks, err)
	}
	if _, statErr := os.Lstat(absentHooks); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("BuildGitBoundaryPlan must not create absent HooksPath %s (lstat err=%v)", absentHooks, statErr)
	}

	// 4. Synthetic non-git directory produces empty plan with no error.
	nonGit := filepath.Join(base, "non-git")
	if err := os.MkdirAll(nonGit, 0o750); err != nil {
		t.Fatal(err)
	}
	nonGitPlan, err := BuildGitBoundaryPlan(GitBoundaryInput{
		WorktreeRoot: nonGit,
	}, []string{nonGit})
	if err != nil {
		t.Fatalf("BuildGitBoundaryPlan(non-git): %v", err)
	}
	if len(nonGitPlan.ReadOnlyDirBinds) != 0 || len(nonGitPlan.ReadOnlyFileBinds) != 0 || len(nonGitPlan.ReadOnlyTmpfsDirs) != 0 {
		t.Errorf("expected empty plan for non-git dir, got %+v", nonGitPlan)
	}
}

func TestPrepareWorkspaceSpec_SecretDiscoveryModeMergeAndExplicitOnly(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(base, "home")
	worktree := filepath.Join(base, "worktree")
	extraRoot := filepath.Join(base, "extra-writable")
	for _, d := range []string{homeDir, worktree, extraRoot} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	worktreeEnv := filepath.Join(worktree, ".env")
	extraEnv := filepath.Join(extraRoot, ".env")
	explicitSecret := filepath.Join(worktree, "custom-secret.txt")
	for _, f := range []string{worktreeEnv, extraEnv, explicitSecret} {
		if err := os.WriteFile(f, []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Zero-value SecretDiscoveryMode (SecretDiscoveryMerge) must discover .env
	// in both WorktreeRoot and WritableRoots alongside explicit RepoSecretFiles.
	merged, err := PrepareWorkspaceSpec(context.Background(), WorkspaceSpec{
		WorktreeRoot:    worktree,
		WritableRoots:   []string{extraRoot},
		HomeDir:         homeDir,
		RepoSecretFiles: []string{explicitSecret},
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec(merge): %v", err)
	}
	for _, want := range []string{worktreeEnv, extraEnv, explicitSecret} {
		if !slices.Contains(merged.RepoSecretFiles, want) {
			t.Errorf("merge mode RepoSecretFiles missing %q: got %v", want, merged.RepoSecretFiles)
		}
	}

	// SecretDiscoveryExplicitOnly skips filesystem walking and preserves only explicit entries.
	explicitOnly, err := PrepareWorkspaceSpec(context.Background(), WorkspaceSpec{
		WorktreeRoot:        worktree,
		WritableRoots:       []string{extraRoot},
		HomeDir:             homeDir,
		RepoSecretFiles:     []string{explicitSecret},
		SecretDiscoveryMode: SecretDiscoveryExplicitOnly,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareWorkspaceSpec(explicit_only): %v", err)
	}
	if !slices.Equal(explicitOnly.RepoSecretFiles, []string{explicitSecret}) {
		t.Errorf("explicit_only RepoSecretFiles = %v, want [%s]", explicitOnly.RepoSecretFiles, explicitSecret)
	}

	// Unknown SecretDiscoveryMode must fail closed with an explicit error.
	if _, err := PrepareWorkspaceSpec(context.Background(), WorkspaceSpec{
		WorktreeRoot:        worktree,
		HomeDir:             homeDir,
		SecretDiscoveryMode: SecretDiscoveryMode("invalid"),
	}, nil); err == nil {
		t.Fatalf("expected error for unknown SecretDiscoveryMode")
	}
}
