package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestBuildContainerRunArgsInvariantsAndEgress(t *testing.T) {
	ws := t.TempDir()
	// Create .git/hooks and .git/config to verify read-only overlays.
	gitDir := filepath.Join(ws, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	args, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: ws,
		Image:        "node:22-alpine",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		Limits:       ResourceLimits{MemoryMiB: 1024, CPUs: 1.5, PidsLimit: 256},
	}, "/tmp/test-env.env", []string{"node", "server.js"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS: %v", err)
	}

	mustContain := []string{
		"run", "--rm", "--interactive",
		"--workdir", "/workspace",
		"--label", "manvi.managed=true",
		"--label", "manvi.posture=container",
		"--memory", "1024m",
		"--memory-swap", "1024m",
		"--cpus", "1.5",
		"--pids-limit", "256",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
		"--network=none",
		"--env-file", "/tmp/test-env.env",
		"node:22-alpine", "node", "server.js",
	}
	for _, want := range mustContain {
		if !slices.Contains(args, want) {
			t.Errorf("missing expected arg %q in %v", want, args)
		}
	}

	// Verify git admin paths are overlaid read-only via the shared GitBoundaryPlan.
	wantDotGitRO := filepath.Join(ws, ".git") + ":/workspace/.git:ro"
	wantHooksTmpfs := "type=tmpfs,readonly,destination=/workspace/.git/hooks"
	wantConfigRO := filepath.Join(ws, ".git", "config") + ":/workspace/.git/config:ro"
	if !slices.Contains(args, wantDotGitRO) {
		t.Errorf("missing read-only .git overlay %q in %v", wantDotGitRO, args)
	}
	if !slices.Contains(args, wantHooksTmpfs) {
		t.Errorf("missing read-only hooks tmpfs overlay %q in %v", wantHooksTmpfs, args)
	}
	if !slices.Contains(args, wantConfigRO) {
		t.Errorf("missing read-only config overlay %q in %v", wantConfigRO, args)
	}

	// Verify read-only workspace mount omits rw.
	roArgs, err := buildContainerRunArgsForOS(RuntimePodman, ContainerSpec{
		WorktreeRoot: ws,
		ReadOnly:     true,
		Image:        "ubuntu:24.04",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"cat", "README.md"}, "windows")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS(ReadOnly): %v", err)
	}
	wantWSRO := ws + ":/workspace:ro"
	if !slices.Contains(roArgs, wantWSRO) {
		t.Errorf("missing read-only workspace mount %q in %v", wantWSRO, roArgs)
	}
}

func TestValidateContainerArgsRejectsForbiddenFlags(t *testing.T) {
	forbidden := [][]string{
		{"run", "--privileged", "ubuntu:24.04", "sh"},
		{"run", "--privileged=true", "ubuntu:24.04", "sh"},
		{"run", "--network=host", "ubuntu:24.04", "sh"},
		{"run", "--net=host", "ubuntu:24.04", "sh"},
		{"run", "--network", "host", "ubuntu:24.04", "sh"},
		{"run", "--net", "host", "ubuntu:24.04", "sh"},
		{"run", "--pid=host", "ubuntu:24.04", "sh"},
		{"run", "--pid", "host", "ubuntu:24.04", "sh"},
	}
	for _, args := range forbidden {
		if err := ValidateContainerArgs(args); err == nil {
			t.Errorf("ValidateContainerArgs(%v) = nil, want error", args)
		}
	}

	if err := ValidateContainerImage("-flag-injection"); err == nil {
		t.Error("ValidateContainerImage accepted leading '-'")
	}
	if err := ValidateContainerImage("ubuntu:24.04 --privileged"); err == nil {
		t.Error("ValidateContainerImage accepted whitespace")
	}
}

func TestValidateContainerMountsRejectsRWGitCommonDir(t *testing.T) {
	commonDir := t.TempDir()
	if err := ValidateContainerMounts([]string{commonDir + ":/repo-git:rw"}, commonDir); err == nil {
		t.Error("expected RW mount of git common dir to be rejected")
	}
	if err := ValidateContainerMounts([]string{commonDir + ":/repo-git:ro"}, commonDir); err != nil {
		t.Errorf("expected RO mount of git common dir to be allowed, got: %v", err)
	}
}

func TestEphemeralEnvFileCreatePermissionsAndCleanup(t *testing.T) {
	ef, err := CreateEphemeralEnvFile("mcp-test", []string{
		"API_TOKEN=super-secret-value",
		"HTTP_PROXY=http://host.docker.internal:12345",
	})
	if err != nil {
		t.Fatalf("CreateEphemeralEnvFile: %v", err)
	}

	info, err := os.Stat(ef.Path)
	if err != nil {
		t.Fatalf("stat env file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("env file mode = %o, want 0600", info.Mode().Perm())
	}

	data, err := os.ReadFile(ef.Path)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	if !strings.Contains(string(data), "API_TOKEN=super-secret-value\n") {
		t.Errorf("env file missing expected entry: %q", string(data))
	}

	if err := ef.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(ef.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("env file still exists after Close: %v", err)
	}
	// Idempotent second close.
	if err := ef.Close(); err != nil {
		t.Errorf("second Close returned error: %v", err)
	}

	// Reject newline injection.
	if _, err := CreateEphemeralEnvFile("bad", []string{"FOO=bar\nINJECT=1"}); err == nil {
		t.Error("expected newline in env value to be rejected")
	}
}

func TestWrapContainerCommandNoSecretsOnArgvAndCleanup(t *testing.T) {
	oldRunner := containerExecRunner
	oldBridge := containerProxyBridgeResolver
	t.Cleanup(func() {
		containerExecRunner = oldRunner
		containerProxyBridgeResolver = oldBridge
	})
	containerExecRunner = func(_ context.Context, binary string, args []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}
	fakeBridge := filepath.Join(t.TempDir(), "manvi-proxy-bridge")
	if err := execfiletest.WriteFile(fakeBridge, []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	containerProxyBridgeResolver = func(context.Context, string, ...string) (string, error) {
		return fakeBridge, nil
	}

	ws := t.TempDir()
	// Cross-OS check: EgressDenyAll keeps secrets off argv and deletes --env-file on Close.
	denyWrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		Env:          []string{"MY_SECRET=do-not-leak-on-argv", "SSH_AUTH_SOCK=/tmp/ssh.sock", "DOCKER_HOST=unix:///var/run/docker.sock"},
	}, []string{"sh", "-c", "echo ok"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(deny_all): %v", err)
	}
	if strings.Contains(strings.Join(denyWrapped.Argv, " "), "do-not-leak-on-argv") {
		t.Fatalf("secret leaked onto container CLI argv: %v", denyWrapped.Argv)
	}
	denyEnvIdx := slices.Index(denyWrapped.Argv, "--env-file")
	if denyEnvIdx < 0 || denyEnvIdx+1 >= len(denyWrapped.Argv) {
		t.Fatalf("expected --env-file in argv: %v", denyWrapped.Argv)
	}
	denyEnvPath := denyWrapped.Argv[denyEnvIdx+1]
	if err := denyWrapped.Close(); err != nil {
		t.Fatalf("denyWrapped.Close: %v", err)
	}
	if _, err := os.Stat(denyEnvPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ephemeral env-file was not deleted on denyWrapped.Close(): %v", err)
	}

	// EgressAllowlist: on Linux enforces --network=none + Unix socket + read-only bridge;
	// on non-Linux fails closed with an actionable error.
	allowSpec := ContainerSpec{
		WorktreeRoot:    ws,
		Runtime:         RuntimeDocker,
		Image:           "alpine:3.20",
		Egress:          EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.github.com"}, DenyRawIPs: true, EnforcedByProxy: true},
		ProxyAddr:       "127.0.0.1:41234",
		ProxySocketPath: "/tmp/manvi-px-test/p.sock",
		Env:             []string{"MY_SECRET=do-not-leak-on-argv", "HTTPS_PROXY=http://stale.proxy:9999", "SSH_AUTH_SOCK=/tmp/ssh.sock", "DOCKER_HOST=unix:///var/run/docker.sock"},
	}
	wrapped, err := WrapContainerCommand(context.Background(), allowSpec, []string{"sh", "-c", "echo ok"})
	if runtime.GOOS != "linux" {
		if err == nil {
			_ = wrapped.Close()
			t.Fatalf("expected WrapContainerCommand(EgressAllowlist) to fail closed on %s", runtime.GOOS)
		}
		return
	}
	if err != nil {
		t.Fatalf("WrapContainerCommand(allowlist): %v", err)
	}

	joined := strings.Join(wrapped.Argv, " ")
	if strings.Contains(joined, "do-not-leak-on-argv") {
		t.Fatalf("secret leaked onto container CLI argv: %v", wrapped.Argv)
	}
	if strings.Contains(joined, "127.0.0.1:41234") || strings.Contains(joined, "host.docker.internal") {
		t.Fatalf("host proxy URL or host.docker.internal leaked onto container CLI argv: %v", wrapped.Argv)
	}
	if !slices.Contains(wrapped.Argv, "--network=none") {
		t.Fatalf("allowlist container missing --network=none: %v", wrapped.Argv)
	}
	if !slices.Contains(wrapped.Argv, "/tmp/manvi-px-test/p.sock:/run/manvi-proxy/p.sock") {
		t.Fatalf("allowlist container missing proxy socket mount: %v", wrapped.Argv)
	}
	if !slices.Contains(wrapped.Argv, fakeBridge+":/run/manvi-proxy/bridge:ro") {
		t.Fatalf("allowlist container missing read-only bridge mount: %v", wrapped.Argv)
	}

	idx := slices.Index(wrapped.Argv, "--env-file")
	if idx < 0 || idx+1 >= len(wrapped.Argv) {
		t.Fatalf("expected --env-file in argv: %v", wrapped.Argv)
	}
	envPath := wrapped.Argv[idx+1]
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read ephemeral env-file %s: %v", envPath, err)
	}
	content := string(raw)
	if !strings.Contains(content, "MY_SECRET=do-not-leak-on-argv") {
		t.Errorf("ephemeral env-file missing MY_SECRET: %q", content)
	}
	if strings.Contains(content, "host.docker.internal") || strings.Contains(content, "HTTPS_PROXY=") {
		t.Errorf("ephemeral env-file must not inject host.docker.internal or stale proxy vars in allowlist mode: %q", content)
	}
	if strings.Contains(content, "SSH_AUTH_SOCK") || strings.Contains(content, "DOCKER_HOST") {
		t.Errorf("ephemeral env-file should have stripped SSH_AUTH_SOCK and DOCKER_HOST: %q", content)
	}

	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped.Close: %v", err)
	}
	if _, err := os.Stat(envPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ephemeral env-file was not deleted on wrapped.Close(): %v", err)
	}
}

func TestBuildContainerRunArgsAllowlistEnforcementAndFailClosed(t *testing.T) {
	ws := t.TempDir()
	baseSpec := ContainerSpec{
		WorktreeRoot:    ws,
		Image:           "alpine:3.20",
		Egress:          EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.github.com"}, DenyRawIPs: true, EnforcedByProxy: true},
		ProxySocketPath: "/tmp/manvi-px-123/p.sock",
		ProxyBridgePath: "/tmp/manvi-proxy-bridge",
	}

	// Native Linux Docker and Podman emit --network=none, socket mount, read-only
	// bridge mount, --entrypoint, wrapped argv, and omit host.docker.internal.
	for _, kind := range []ContainerRuntimeKind{RuntimeDocker, RuntimePodman} {
		args, err := buildContainerRunArgsForOS(kind, baseSpec, "/tmp/test.env", []string{"curl", "https://api.github.com"}, "linux")
		if err != nil {
			t.Fatalf("buildContainerRunArgsForOS(%s, linux): %v", kind, err)
		}
		if !slices.Contains(args, "--network=none") {
			t.Errorf("%s allowlist missing --network=none: %v", kind, args)
		}
		if slices.Contains(args, "--add-host=host.docker.internal:host-gateway") {
			t.Errorf("%s allowlist must omit --add-host=host.docker.internal:host-gateway: %v", kind, args)
		}
		if !slices.Contains(args, "/tmp/manvi-px-123/p.sock:/run/manvi-proxy/p.sock") {
			t.Errorf("%s allowlist missing socket mount: %v", kind, args)
		}
		if !slices.Contains(args, "/tmp/manvi-proxy-bridge:/run/manvi-proxy/bridge:ro") {
			t.Errorf("%s allowlist missing read-only bridge mount: %v", kind, args)
		}
		epIdx := slices.Index(args, "--entrypoint")
		if epIdx < 0 || epIdx+1 >= len(args) || args[epIdx+1] != "/run/manvi-proxy/bridge" {
			t.Errorf("%s allowlist missing --entrypoint /run/manvi-proxy/bridge: %v", kind, args)
		}
		imgIdx := slices.Index(args, "alpine:3.20")
		wantTail := []string{"alpine:3.20", "/run/manvi-proxy/p.sock", "--", "curl", "https://api.github.com"}
		if imgIdx < 0 || !slices.Equal(args[imgIdx:], wantTail) {
			t.Errorf("%s allowlist tail = %v, want %v", kind, args[max(0, imgIdx):], wantTail)
		}
		if !slices.Contains(args, "--cap-drop=ALL") || !slices.Contains(args, "--security-opt=no-new-privileges:true") {
			t.Errorf("%s allowlist missing privilege-drop invariants: %v", kind, args)
		}
	}

	// Fail closed on non-Linux hosts and VM-backed runtimes.
	failCases := []struct {
		name string
		kind ContainerRuntimeKind
		goos string
		spec ContainerSpec
		want string
	}{
		{
			name: "darwin docker",
			kind: RuntimeDocker,
			goos: "darwin",
			spec: baseSpec,
			want: "--posture contained --egress allowlist",
		},
		{
			name: "darwin apple_container",
			kind: RuntimeAppleContainer,
			goos: "darwin",
			spec: baseSpec,
			want: "--egress deny_all",
		},
		{
			name: "windows docker",
			kind: RuntimeDocker,
			goos: "windows",
			spec: baseSpec,
			want: "--egress open",
		},
		{
			name: "linux apple_container",
			kind: RuntimeAppleContainer,
			goos: "linux",
			spec: baseSpec,
			want: "only supported on native Linux docker/podman",
		},
		{
			name: "linux colima",
			kind: RuntimeColima,
			goos: "linux",
			spec: baseSpec,
			want: "only supported on native Linux docker/podman",
		},
		{
			name: "linux orbstack",
			kind: RuntimeOrbstack,
			goos: "linux",
			spec: baseSpec,
			want: "only supported on native Linux docker/podman",
		},
		{
			name: "linux rancher",
			kind: RuntimeRancher,
			goos: "linux",
			spec: baseSpec,
			want: "only supported on native Linux docker/podman",
		},
		{
			name: "empty proxy socket path",
			kind: RuntimeDocker,
			goos: "linux",
			spec: func() ContainerSpec {
				s := baseSpec
				s.ProxySocketPath = ""
				return s
			}(),
			want: "ProxySocketPath",
		},
		{
			name: "relative proxy socket path",
			kind: RuntimeDocker,
			goos: "linux",
			spec: func() ContainerSpec {
				s := baseSpec
				s.ProxySocketPath = "relative/p.sock"
				return s
			}(),
			want: "ProxySocketPath",
		},
		{
			name: "relative proxy bridge path",
			kind: RuntimeDocker,
			goos: "linux",
			spec: func() ContainerSpec {
				s := baseSpec
				s.ProxyBridgePath = "relative/bridge"
				return s
			}(),
			want: "ProxyBridgePath",
		},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := buildContainerRunArgsForOS(tc.kind, tc.spec, "", []string{"true"}, tc.goos); err == nil {
				t.Fatalf("expected fail-closed error for %s, got nil", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error for %s = %q, want substring %q", tc.name, err.Error(), tc.want)
			}
		})
	}
}

func TestBuildStaticLinuxProxyBridgeCrossArch(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			binPath, err := buildStaticLinuxProxyBridge(context.Background(), arch)
			if err != nil {
				t.Fatalf("buildStaticLinuxProxyBridge(%s): %v", arch, err)
			}
			info, err := os.Stat(binPath)
			if err != nil {
				t.Fatalf("stat %s: %v", binPath, err)
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				t.Fatalf("unexpected bridge binary stat: mode=%v size=%d", info.Mode(), info.Size())
			}
			if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 != 0o111 {
				t.Errorf("bridge binary mode = %o, want world-executable (0755) for non-root containers", info.Mode().Perm())
			}
			f, err := os.Open(binPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			magic := make([]byte, 4)
			if _, err := f.Read(magic); err != nil {
				t.Fatal(err)
			}
			if string(magic) != "\x7fELF" {
				t.Errorf("bridge binary magic = %x, want ELF header 7f454c46", magic)
			}
		})
	}
}

func TestEgressProxySocketPermissionsForContainerMount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket permissions are POSIX-only")
	}
	proxy, err := StartEgressProxy(context.Background(), EgressPolicy{
		Mode:           EgressAllowlist,
		AllowedDomains: []string{"api.github.com"},
		DenyRawIPs:     true,
	})
	if err != nil {
		t.Fatalf("StartEgressProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	sockPath := proxy.UnixSocketPath()
	dirInfo, err := os.Stat(filepath.Dir(sockPath))
	if err != nil {
		t.Fatalf("stat socket dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("socket parent dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	sockInfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if sockInfo.Mode().Perm() != 0o666 {
		t.Errorf("socket file mode = %o, want 0666", sockInfo.Mode().Perm())
	}
}

func TestResolveAvailableContainerRuntimeFailClosed(t *testing.T) {
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		return "", "binary not found", errors.New("executable file not found in $PATH")
	}

	_, err := resolveAvailableContainerRuntimeForOS(context.Background(), RuntimeAuto, "windows")
	if !errors.Is(err, ErrNoContainerRuntime) {
		t.Fatalf("expected ErrNoContainerRuntime on windows with no runtime, got: %v", err)
	}

	// Verify Tier 1 PostureContained on Windows still fails closed with ErrUnsupportedOS,
	// while PostureContainer resolves to OwnerOCIContainer.
	if _, err := ResolveSandboxOwner("", PostureContained, "windows"); !errors.Is(err, ErrUnsupportedOS) {
		t.Fatalf("ResolveSandboxOwner(contained, windows) = %v, want ErrUnsupportedOS", err)
	}
	owner, err := ResolveSandboxOwner("", PostureContainer, "windows")
	if err != nil || owner != OwnerOCIContainer {
		t.Fatalf("ResolveSandboxOwner(container, windows) = (%q, %v), want (%q, nil)", owner, err, OwnerOCIContainer)
	}
}

func TestDevcontainerPolicyGating(t *testing.T) {
	ws := t.TempDir()
	dcDir := filepath.Join(ws, ".devcontainer")
	if err := os.MkdirAll(dcDir, 0o750); err != nil {
		t.Fatal(err)
	}

	// Safe devcontainer with JSONC comments and trailing commas.
	safeJSONC := `{
		// Standard devcontainer comment
		"name": "safe-dev",
		"image": "mcr.microsoft.com/devcontainers/go:1-1.23",
		"workspaceFolder": "/workspaces/app",
		"remoteEnv": {
			"APP_MODE": "sandbox",
		},
	}`
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(safeJSONC), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := ResolveDevcontainer(ws, true, false)
	if err != nil {
		t.Fatalf("safe devcontainer rejected: %v", err)
	}
	if res.Image != "mcr.microsoft.com/devcontainers/go:1-1.23" || res.WorkspaceFolder != "/workspaces/app" {
		t.Errorf("unexpected devcontainer resolution: %+v", res)
	}
	if res.Env["APP_MODE"] != "sandbox" {
		t.Errorf("expected APP_MODE=sandbox, got %+v", res.Env)
	}

	// Privileged devcontainer must fail closed without BreakGlassDevcontainer.
	privJSON := `{"name":"priv","image":"ubuntu:24.04","privileged":true}`
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(privJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveDevcontainer(ws, true, false); err == nil {
		t.Fatal("privileged devcontainer was allowed in strict mode")
	}

	// Hard-blocked capabilities (e.g. SYS_PTRACE) remain refused even with breakGlass.
	hardCapJSON := `{"name":"ptrace","image":"ubuntu:24.04","capAdd":["SYS_PTRACE"]}`
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(hardCapJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveDevcontainer(ws, true, true); err == nil {
		t.Fatal("hard-blocked capAdd SYS_PTRACE devcontainer was allowed even with breakGlass")
	}

	// Strict-blocked fields (e.g. containerEnv) are rejected without breakGlass and allowed with breakGlass.
	softJSON := `{"name":"soft","image":"ubuntu:24.04","containerEnv":{"EXTRA":"1"}}`
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(softJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveDevcontainer(ws, true, false); err == nil {
		t.Fatal("containerEnv devcontainer was allowed in strict mode")
	}
	if _, err := ResolveDevcontainer(ws, true, true); err != nil {
		t.Fatalf("containerEnv devcontainer should be allowed with breakGlass: %v", err)
	}
}

func TestReadOnlyAndWritableRootsInSeatbeltAndBwrap(t *testing.T) {
	ws := t.TempDir()
	extra := t.TempDir()

	// ReadOnly Seatbelt profile must not allow writes to WorktreeRoot.
	roProfile, err := BuildSeatbeltProfile(WorkspaceSpec{
		WorktreeRoot: ws,
		ReadOnly:     true,
		EgressMode:   EgressDenyAll,
	})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(ReadOnly): %v", err)
	}
	// The profile holds each path as an SBPL string, which escapes the
	// backslashes of a Windows path: matching the raw path missed every root
	// there, and the read-only check above it passed vacuously.
	wsSubpath := "(subpath " + mustSBPLString(t, ws) + ")"
	extraSubpath := "(subpath " + mustSBPLString(t, extra) + ")"
	if strings.Contains(roProfile, wsSubpath) {
		t.Errorf("read-only seatbelt profile should not allow writes to worktree %q", ws)
	}

	// Workspace-write with extra WritableRoots must include both roots.
	rwProfile, err := BuildSeatbeltProfile(WorkspaceSpec{
		WorktreeRoot:  ws,
		WritableRoots: []string{extra},
		EgressMode:    EgressDenyAll,
	})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(WritableRoots): %v", err)
	}
	if !strings.Contains(rwProfile, wsSubpath) || !strings.Contains(rwProfile, extraSubpath) {
		t.Errorf("workspace-write seatbelt profile missing worktree or extra writable root")
	}

	// ReadOnly bwrap args must not --bind WorktreeRoot.
	roBwrap, err := BuildBwrapArgs(WorkspaceSpec{
		WorktreeRoot: ws,
		ReadOnly:     true,
		EgressMode:   EgressDenyAll,
	})
	if err != nil {
		t.Fatalf("BuildBwrapArgs(ReadOnly): %v", err)
	}
	if slices.Contains(roBwrap, "--bind") {
		t.Errorf("read-only bwrap args should not contain --bind: %v", roBwrap)
	}
}

func TestDetectOuterContainerAndCurrentIsolationPosture(t *testing.T) {
	oldMarker := outerContainerMarkerPresent
	t.Cleanup(func() { outerContainerMarkerPresent = oldMarker })
	outerContainerMarkerPresent = func() bool { return false }

	t.Setenv("WAYLODE_SANDBOX_OWNER", "")
	t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
	t.Setenv("WAYLODE_CONTAINER_RUNTIME", "")

	if owner, ok := DetectOuterContainer(); ok || owner != OwnerNone {
		t.Fatalf("expected no outer container, got (%q, %v)", owner, ok)
	}
	if got := CurrentIsolationPosture(); got != PostureNative {
		t.Fatalf("CurrentIsolationPosture() = %q, want %q", got, PostureNative)
	}

	t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureContained))
	if got := CurrentIsolationPosture(); got != PostureContained {
		t.Fatalf("CurrentIsolationPosture() = %q, want %q", got, PostureContained)
	}

	// The environment alone never establishes an outer container: a caller that
	// believed it would skip its own wrapper.
	t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureContainer))
	t.Setenv("WAYLODE_CONTAINER_RUNTIME", string(RuntimeAppleContainer))
	if owner, ok := DetectOuterContainer(); ok || owner != OwnerNone {
		t.Fatalf("environment alone was taken as an outer container: (%q, %v)", owner, ok)
	}
	for _, owner := range []string{string(OwnerOCIContainer), string(OwnerAppleMicroVM), string(OwnerRemoteContainer)} {
		t.Setenv("WAYLODE_SANDBOX_OWNER", owner)
		if got, ok := DetectOuterContainer(); ok {
			t.Fatalf("WAYLODE_SANDBOX_OWNER=%s alone was taken as an outer container (%q)", owner, got)
		}
	}
	t.Setenv("WAYLODE_SANDBOX_OWNER", "")

	// With the runtime's own marker at the filesystem root, the environment
	// names the kind of boundary.
	outerContainerMarkerPresent = func() bool { return true }
	if owner, ok := DetectOuterContainer(); !ok || owner != OwnerAppleMicroVM {
		t.Fatalf("expected OwnerAppleMicroVM, got (%q, %v)", owner, ok)
	}
	if got := CurrentIsolationPosture(); got != PostureContainer {
		t.Fatalf("CurrentIsolationPosture() = %q, want %q", got, PostureContainer)
	}
}

func TestIsolationPolicyJSONWireCompatibility(t *testing.T) {
	p := IsolationPolicy{
		Posture: PostureContainer,
		Runtime: RuntimeDocker,
		Egress: EgressPolicy{
			Mode:            EgressAllowlist,
			AllowedDomains:  []string{"api.github.com"},
			DenyRawIPs:      true,
			EnforcedByProxy: true,
		},
		Limits:            ResourceLimits{MemoryMiB: 2048, CPUs: 2, PidsLimit: 512},
		WritableRoots:     []string{"/tmp/out"},
		AllowDevcontainer: true,
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal IsolationPolicy: %v", err)
	}
	// EnforcedByProxy must stay omitted from JSON (`json:"-"`).
	if strings.Contains(string(raw), "EnforcedByProxy") || strings.Contains(string(raw), "enforced_by_proxy") {
		t.Fatalf("EnforcedByProxy leaked into JSON: %s", string(raw))
	}
}

// A .dockerenv or run/.containerenv inside the workspace (the process's working
// directory) is not the runtime's marker at the filesystem root.
func TestDetectOuterContainerIgnoresWorkspaceMarkerFiles(t *testing.T) {
	for _, m := range outerContainerMarkers {
		if _, err := os.Lstat(m); err == nil {
			t.Skipf("this host is inside a container (%s exists)", m)
		}
	}
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".dockerenv"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "run"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "run", ".containerenv"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(ws)
	t.Setenv("WAYLODE_SANDBOX_OWNER", string(OwnerOCIContainer))
	t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureContainer))
	if owner, ok := DetectOuterContainer(); ok {
		t.Fatalf("workspace marker files plus environment were taken as an outer container (%q)", owner)
	}
}

func TestContainerImageMustBeExplicitAndPinnedOrLocal(t *testing.T) {
	ws := t.TempDir()
	spec := ContainerSpec{WorktreeRoot: ws, Egress: EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true}}
	if _, err := buildContainerRunArgsForOS(RuntimeDocker, spec, "", []string{"true"}, "linux"); !errors.Is(err, errNoContainerImage) {
		t.Fatalf("an empty image was not refused: %v", err)
	}

	tagged := spec
	tagged.Image = "alpine:3.20"
	args, err := buildContainerRunArgsForOS(RuntimeDocker, tagged, "", []string{"true"}, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--pull=never") || slices.Index(args, "--pull=never") > slices.Index(args, "alpine:3.20") {
		t.Fatalf("a tag-only image may be pulled: %v", args)
	}

	pinned := spec
	pinned.Image = "alpine@sha256:" + strings.Repeat("ab", 32)
	args, err = buildContainerRunArgsForOS(RuntimeDocker, pinned, "", []string{"true"}, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, "--pull=never") {
		t.Fatalf("a digest-pinned image was barred from pulling: %v", args)
	}

	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	var inspected []string
	present := false
	containerExecRunner = func(_ context.Context, binary string, a []string) (string, string, error) {
		if binary != "docker" {
			return "", "not found", errors.New("not found")
		}
		if len(a) > 1 && a[0] == "image" && a[1] == "inspect" {
			inspected = append(inspected, a[2])
			if present {
				return "[]", "", nil
			}
			return "", "No such image", errors.New("exit status 1")
		}
		return "27.0.0", "", nil
	}
	for _, s := range []ContainerSpec{spec} {
		s.Runtime = RuntimeDocker
		if _, err := WrapContainerCommand(context.Background(), s, []string{"true"}); !errors.Is(err, errNoContainerImage) {
			t.Fatalf("WrapContainerCommand with no image: %v", err)
		}
	}
	tagged.Runtime = RuntimeDocker
	if _, err := WrapContainerCommand(context.Background(), tagged, []string{"true"}); err == nil || !strings.Contains(err.Error(), "not present locally") {
		t.Fatalf("an absent tag-only image was not refused: %v", err)
	}
	present = true
	w, err := WrapContainerCommand(context.Background(), tagged, []string{"true"})
	if err != nil {
		t.Fatalf("a locally present image was refused: %v", err)
	}
	_ = w.Close()
	pinned.Runtime = RuntimeDocker
	present = false
	inspected = nil
	w, err = WrapContainerCommand(context.Background(), pinned, []string{"true"})
	if err != nil {
		t.Fatalf("a digest-pinned image was refused: %v", err)
	}
	_ = w.Close()
	if len(inspected) != 0 {
		t.Fatalf("a digest-pinned image was probed locally: %v", inspected)
	}
}

// The container runtime's -v source is a POSIX path on every host the bridge
// supports, so the socket path is checked with POSIX rules, never the build
// host's filepath rules (on Windows, filepath would call "/tmp/x" relative).
func TestValidatePOSIXSocketPathUsesPOSIXRules(t *testing.T) {
	got, err := validatePOSIXSocketPath("  /tmp/manvi-px-1/../manvi-px-2/p.sock ")
	if err != nil {
		t.Fatalf("absolute POSIX path refused: %v", err)
	}
	if got != "/tmp/manvi-px-2/p.sock" {
		t.Fatalf("cleaned path = %q, want /tmp/manvi-px-2/p.sock", got)
	}
	for _, bad := range []string{"", "   ", "relative/p.sock", "/tmp/p\x00.sock", `C:\tmp\p.sock`} {
		if _, err := validatePOSIXSocketPath(bad); err == nil {
			t.Errorf("validatePOSIXSocketPath(%q) accepted a path that is not an absolute POSIX path", bad)
		}
	}
}

func TestBuildContainerRunArgs_MasksRepoSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("masks with /dev/null; on Windows BuildContainerRunArgs refuses and asks for WrapContainerCommand")
	}
	ws := t.TempDir()
	envFile := filepath.Join(ws, ".env")
	secretsDir := filepath.Join(ws, "secrets")
	nestedDir := filepath.Join(secretsDir, "nested")
	keyFile := filepath.Join(secretsDir, "key.pem")
	nestedEnv := filepath.Join(nestedDir, ".env")

	if err := os.MkdirAll(nestedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("PRIVATE KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedEnv, []byte("NESTED=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extraRoot := t.TempDir()
	extraSecret := filepath.Join(extraRoot, "extra.pem")
	if err := os.WriteFile(extraSecret, []byte("EXTRA KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := ContainerSpec{
		WorktreeRoot:    ws,
		WritableRoots:   []string{extraRoot},
		Image:           "alpine:3.20",
		Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		RepoSecretDirs:  []string{nestedDir, secretsDir},
		RepoSecretFiles: []string{envFile, keyFile, nestedEnv, extraSecret, filepath.Join(ws, "nonexistent.env")},
	}

	args, err := BuildContainerRunArgs(RuntimeDocker, spec, "", []string{"sh", "-c", "cat /workspace/.env"})
	if err != nil {
		t.Fatalf("BuildContainerRunArgs: %v", err)
	}

	// Secret directory must be masked with a read-only empty tmpfs mount.
	wantTmpfs := "type=tmpfs,destination=/workspace/secrets,readonly"
	tmpfsIdx := slices.Index(args, wantTmpfs)
	if tmpfsIdx < 1 || args[tmpfsIdx-1] != "--mount" {
		t.Errorf("missing --mount %q in %v", wantTmpfs, args)
	}

	// Top-level .env must be masked with a read-only /dev/null or empty-file mount.
	foundEnvMask := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--volume" && strings.HasSuffix(args[i+1], ":/workspace/.env:ro") {
			foundEnvMask = true
			break
		}
	}
	if !foundEnvMask {
		t.Errorf("missing read-only mask for /workspace/.env in %v", args)
	}

	// Extra writable root secret file must also be masked.
	wantExtraSuffix := ":" + filepath.ToSlash(filepath.Clean(extraSecret)) + ":ro"
	foundExtraMask := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--volume" && strings.HasSuffix(args[i+1], wantExtraSuffix) {
			foundExtraMask = true
			break
		}
	}
	if !foundExtraMask {
		t.Errorf("missing read-only mask for extra writable root secret %q in %v", wantExtraSuffix, args)
	}

	// Nested entries inside /workspace/secrets must be skipped because /workspace/secrets is already masked.
	for _, skipped := range []string{"/workspace/secrets/nested/.env", "/workspace/secrets/key.pem", "/workspace/secrets/nested"} {
		for _, a := range args {
			if strings.Contains(a, skipped) {
				t.Errorf("nested secret %q should have been skipped (parent /workspace/secrets is masked), got arg %q in %v", skipped, a, args)
			}
		}
	}

	// ReadOnly workspaces must still mask secrets so untrusted workloads cannot read them.
	roSpec := ContainerSpec{
		WorktreeRoot:    ws,
		ReadOnly:        true,
		Image:           "alpine:3.20",
		Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		RepoSecretDirs:  []string{secretsDir},
		RepoSecretFiles: []string{envFile},
	}
	roArgs, err := BuildContainerRunArgs(RuntimeDocker, roSpec, "", []string{"cat", "/workspace/.env"})
	if err != nil {
		t.Fatalf("BuildContainerRunArgs(ReadOnly): %v", err)
	}
	if !slices.Contains(roArgs, wantTmpfs) {
		t.Errorf("ReadOnly workspace missing secret tmpfs %q in %v", wantTmpfs, roArgs)
	}
	if !slices.Contains(roArgs, "/dev/null:/workspace/.env:ro") {
		t.Errorf("ReadOnly workspace missing secret file mask in %v", roArgs)
	}

	// Ephemeral empty mask file is honored on non-Linux, and Windows without a mask file fails closed.
	maskFile, err := createEphemeralEmptyMaskFile()
	if err != nil {
		t.Fatalf("createEphemeralEmptyMaskFile: %v", err)
	}
	info, err := os.Stat(maskFile.Path)
	if err != nil {
		t.Fatalf("stat ephemeral mask file: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("ephemeral mask file size = %d, want 0", info.Size())
	}
	nonLinuxSpec := roSpec
	nonLinuxSpec.secretFileMaskPath = maskFile.Path
	darwinArgs, err := buildContainerRunArgsForOS(RuntimeDocker, nonLinuxSpec, "", []string{"true"}, "darwin")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS(darwin, maskFile): %v", err)
	}
	if !slices.Contains(darwinArgs, maskFile.Path+":/workspace/.env:ro") {
		t.Errorf("darwin args missing ephemeral mask mount %q in %v", maskFile.Path+":/workspace/.env:ro", darwinArgs)
	}
	if err := maskFile.Close(); err != nil {
		t.Fatalf("maskFile.Close: %v", err)
	}
	if _, err := os.Stat(maskFile.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ephemeral mask file still exists after Close: %v", err)
	}
	if err := maskFile.Close(); err != nil {
		t.Errorf("second maskFile.Close returned error: %v", err)
	}
	if _, err := buildContainerRunArgsForOS(RuntimeDocker, roSpec, "", []string{"true"}, "windows"); err == nil {
		t.Error("expected windows BuildContainerRunArgs without ephemeral mask file to fail closed")
	}

	// Requirement 6: fail closed on symlinks, intermediate symlinks, relative paths,
	// paths outside mounted roots, and unsafe container path characters.
	outsideFile := filepath.Join(t.TempDir(), "outside.env")
	if err := os.WriteFile(outsideFile, []byte("OUT=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commaFile := filepath.Join(ws, "bad,secret.env")
	if err := os.WriteFile(commaFile, []byte("COMMA=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	failCases := []struct {
		name  string
		files []string
		dirs  []string
		want  string
	}{
		{
			name:  "relative secret file",
			files: []string{".env"},
			want:  "must be an absolute path",
		},
		{
			name:  "secret file outside mounted roots",
			files: []string{outsideFile},
			want:  "outside mounted roots",
		},
		{
			name:  "unsafe comma in destination path",
			files: []string{commaFile},
			want:  "unsafe character",
		},
	}

	if runtime.GOOS != "windows" {
		symFile := filepath.Join(ws, "link.env")
		if err := os.Symlink(envFile, symFile); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(ws, "link-secrets")
		if err := os.Symlink(secretsDir, symDir); err != nil {
			t.Fatal(err)
		}
		failCases = append(failCases,
			struct {
				name  string
				files []string
				dirs  []string
				want  string
			}{
				name:  "symlink secret file",
				files: []string{symFile},
				want:  "refusing symlink secret path",
			},
			struct {
				name  string
				files []string
				dirs  []string
				want  string
			}{
				name: "symlink secret dir",
				dirs: []string{symDir},
				want: "refusing symlink secret path",
			},
			struct {
				name  string
				files []string
				dirs  []string
				want  string
			}{
				name:  "intermediate symlink traversal",
				files: []string{filepath.Join(symDir, "key.pem")},
				want:  "traverses a symlink",
			},
		)
	}

	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			badSpec := ContainerSpec{
				WorktreeRoot:    ws,
				Image:           "alpine:3.20",
				Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
				RepoSecretFiles: tc.files,
				RepoSecretDirs:  tc.dirs,
			}
			_, err := BuildContainerRunArgs(RuntimeDocker, badSpec, "", []string{"true"})
			if err == nil {
				t.Fatalf("expected fail-closed error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error for %s = %q, want substring %q", tc.name, err.Error(), tc.want)
			}
		})
	}
}

func TestWrapContainerCommand_AutoDiscoversSecrets(t *testing.T) {
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	envFile := filepath.Join(ws, ".env")
	secretsDir := filepath.Join(ws, "secrets")
	nestedDir := filepath.Join(secretsDir, "nested")
	keyFile := filepath.Join(secretsDir, "key.pem")
	nestedEnv := filepath.Join(nestedDir, ".env")
	normalFile := filepath.Join(ws, "main.go")

	if err := os.MkdirAll(nestedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("API_KEY=top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("PRIVATE KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedEnv, []byte("NESTED=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(normalFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"sh", "-c", "cat /workspace/.env"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(SecretDiscoveryMerge): %v", err)
	}
	defer func() {
		if cErr := wrapped.Close(); cErr != nil {
			t.Errorf("wrapped.Close: %v", cErr)
		}
	}()

	wantTmpfs := "type=tmpfs,destination=/workspace/secrets,readonly"
	tmpfsIdx := slices.Index(wrapped.Argv, wantTmpfs)
	if tmpfsIdx < 1 || wrapped.Argv[tmpfsIdx-1] != "--mount" {
		t.Errorf("missing auto-discovered --mount %q in %v", wantTmpfs, wrapped.Argv)
	}

	foundEnvMask := false
	for i := 0; i+1 < len(wrapped.Argv); i++ {
		if wrapped.Argv[i] == "--volume" && strings.HasSuffix(wrapped.Argv[i+1], ":/workspace/.env:ro") {
			foundEnvMask = true
			break
		}
	}
	if !foundEnvMask {
		t.Errorf("missing auto-discovered read-only mask for /workspace/.env in %v", wrapped.Argv)
	}

	// Normal source files must not be masked, and nested entries under secrets/ must be skipped.
	for _, unexpected := range []string{"/workspace/main.go", "/workspace/secrets/key.pem", "/workspace/secrets/nested/.env"} {
		for _, a := range wrapped.Argv {
			if strings.Contains(a, unexpected) {
				t.Errorf("unexpected mount arg %q containing %q in %v", a, unexpected, wrapped.Argv)
			}
		}
	}

	// In SecretDiscoveryMerge (default), explicit RepoSecretFiles merges with auto-discovered secrets/ dir.
	mergedWrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:        ws,
		Runtime:             RuntimeDocker,
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		SecretDiscoveryMode: SecretDiscoveryMerge,
		RepoSecretFiles:     []string{envFile},
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(SecretDiscoveryMerge with explicit RepoSecretFiles): %v", err)
	}
	defer func() { _ = mergedWrapped.Close() }()
	if !slices.Contains(mergedWrapped.Argv, wantTmpfs) {
		t.Errorf("SecretDiscoveryMerge with explicit RepoSecretFiles must still auto-discover secrets/ dir: %v", mergedWrapped.Argv)
	}

	// In SecretDiscoveryExplicitOnly, explicit secret lists bypass auto-discovery rescanning.
	explicitWrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:        ws,
		Runtime:             RuntimeDocker,
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		SecretDiscoveryMode: SecretDiscoveryExplicitOnly,
		RepoSecretFiles:     []string{envFile},
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(SecretDiscoveryExplicitOnly): %v", err)
	}
	defer func() { _ = explicitWrapped.Close() }()
	if slices.Contains(explicitWrapped.Argv, wantTmpfs) {
		t.Errorf("SecretDiscoveryExplicitOnly should not trigger auto-discovery of secrets/ dir: %v", explicitWrapped.Argv)
	}
}

func findWorkspaceVolumeSource(t *testing.T, argv []string, workspaceFolder string) (src string, readonly bool) {
	t.Helper()
	for i := 0; i < len(argv)-1; i++ {
		if argv[i] != "--volume" {
			continue
		}
		s, dst, ro := parseBindMountSpec(argv[i+1])
		if dst == workspaceFolder {
			return s, ro
		}
	}
	t.Fatalf("no --volume mount targeting %q found in argv: %v", workspaceFolder, argv)
	return "", false
}

func TestWrapContainerCommand_StagesSecretFreeWorkspace(t *testing.T) {
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	if realWS, err := filepath.EvalSymlinks(ws); err == nil {
		ws = realWS
	}
	mainPath := filepath.Join(ws, "main.go")
	envPath := filepath.Join(ws, ".env")
	secretsDir := filepath.Join(ws, "secrets")
	keyPath := filepath.Join(secretsDir, "key.pem")

	if err := os.WriteFile(mainPath, []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("API_SECRET=top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("-----BEGIN PRIVATE KEY-----\nSECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}

	stagedDir, ro := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	if ro {
		t.Fatalf("expected rw workspace mount, got ro")
	}
	if stagedDir == ws {
		t.Fatalf("mounted source path %q must be a staged directory, not WorktreeRoot %q", stagedDir, ws)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(stagedDir)
		if statErr != nil {
			t.Fatalf("stat staged dir %q: %v", stagedDir, statErr)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("staged dir mode = %o, want 0700", info.Mode().Perm())
		}
	}

	// Secret file and secret directory must not exist in the staged directory.
	if _, err := os.Lstat(filepath.Join(stagedDir, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged directory leaked .env: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagedDir, "secrets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged directory leaked secrets/: %v", err)
	}

	// Non-secret file must be staged and editable.
	stagedMain := filepath.Join(stagedDir, "main.go")
	gotStagedMain, err := os.ReadFile(stagedMain)
	if err != nil {
		t.Fatalf("read staged main.go: %v", err)
	}
	if string(gotStagedMain) != "package main\nfunc main() {}\n" {
		t.Fatalf("staged main.go content = %q", string(gotStagedMain))
	}

	const updatedMain = "package main\nfunc main() { println(\"updated\") }\n"
	if err := os.WriteFile(stagedMain, []byte(updatedMain), 0o600); err != nil {
		t.Fatalf("write staged main.go: %v", err)
	}

	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped.Close(): %v", err)
	}

	// Staged directory must be removed on Close.
	if _, err := os.Lstat(stagedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged directory still exists after Close(): %v", err)
	}

	// Host main.go must reflect the edit while host secrets remain untouched.
	gotHostMain, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read host main.go: %v", err)
	}
	if string(gotHostMain) != updatedMain {
		t.Fatalf("host main.go = %q, want %q", string(gotHostMain), updatedMain)
	}
	gotEnv, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read host .env: %v", err)
	}
	if string(gotEnv) != "API_SECRET=top-secret\n" {
		t.Fatalf("host .env was altered: %q", string(gotEnv))
	}
	gotKey, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read host secrets/key.pem: %v", err)
	}
	if string(gotKey) != "-----BEGIN PRIVATE KEY-----\nSECRET\n" {
		t.Fatalf("host secrets/key.pem was altered: %q", string(gotKey))
	}
}

func TestWrapContainerCommand_ExcludesSecretSymlinksAndBlocksSecretOverwrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "secrets", "key.pem"), []byte("ORIG-KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlinks targeting secrets must be excluded from the staged copy;
	// a benign relative symlink to app.txt is preserved.
	if err := os.Symlink(".env", filepath.Join(ws, "link-env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("secrets", "key.pem"), filepath.Join(ws, "link-key")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app.txt", filepath.Join(ws, "link-app")); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}

	stagedDir, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	if _, err := os.Lstat(filepath.Join(stagedDir, "link-env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink targeting .env was not excluded: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagedDir, "link-key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink targeting secrets/key.pem was not excluded: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagedDir, "link-app")); err != nil {
		t.Fatalf("benign symlink link-app was unexpectedly excluded: %v", err)
	}

	// Simulate a container attempting to overwrite .env and create secrets/key.pem
	// while also making a valid edit to app.txt.
	if err := os.WriteFile(filepath.Join(stagedDir, ".env"), []byte("SECRET=clobbered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stagedDir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagedDir, "secrets", "key.pem"), []byte("CLOBBERED\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagedDir, "app.txt"), []byte("updated\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	closeErr := wrapped.Close()
	if closeErr == nil {
		t.Fatalf("expected Close() to report refusal when container writes to secret paths")
	}
	if _, err := os.Lstat(stagedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged dir was not cleaned up after sync refusal: %v", err)
	}

	// Host secrets must remain completely unchanged.
	if got, err := os.ReadFile(filepath.Join(ws, ".env")); err != nil || string(got) != "SECRET=original\n" {
		t.Fatalf("host .env = (%q, %v), want original", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "secrets", "key.pem")); err != nil || string(got) != "ORIG-KEY\n" {
		t.Fatalf("host secrets/key.pem = (%q, %v), want ORIG-KEY", string(got), err)
	}
	// Non-secret edit still synced.
	if got, err := os.ReadFile(filepath.Join(ws, "app.txt")); err != nil || string(got) != "updated\n" {
		t.Fatalf("host app.txt = (%q, %v), want updated", string(got), err)
	}
}

func TestWrapContainerCommand_SyncBackRejectsUnsafeSymlinksAndProtectsGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitHooks := filepath.Join(ws, ".git", "hooks")
	if err := os.MkdirAll(gitHooks, 0o700); err != nil {
		t.Fatal(err)
	}
	preCommit := filepath.Join(gitHooks, "pre-commit")
	if err := execfiletest.WriteFile(preCommit, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		GitDir:       filepath.Join(ws, ".git"),
		GitCommonDir: filepath.Join(ws, ".git"),
		HooksPath:    gitHooks,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}

	stagedDir, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	// .git must not be staged into the container workspace.
	if _, err := os.Lstat(filepath.Join(stagedDir, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".git should not be staged: %v", err)
	}

	// Container creates escaping symlinks and tries to write into .git/hooks.
	if err := os.Symlink(outsideFile, filepath.Join(stagedDir, "escape-abs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside.txt", filepath.Join(stagedDir, "escape-rel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git/hooks/pre-commit", filepath.Join(stagedDir, "escape-git")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stagedDir, ".git", "hooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := execfiletest.WriteFile(filepath.Join(stagedDir, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\necho pwned\n")); err != nil {
		t.Fatal(err)
	}

	if err := wrapped.Close(); err == nil {
		t.Fatalf("expected Close() to reject unsafe symlinks and .git writes during sync-back")
	}

	for _, name := range []string{"escape-abs", "escape-rel", "escape-git"} {
		if _, err := os.Lstat(filepath.Join(ws, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unsafe symlink %q was synced to WorktreeRoot: %v", name, err)
		}
	}
	gotHook, err := os.ReadFile(preCommit)
	if err != nil || string(gotHook) != "#!/bin/sh\nexit 0\n" {
		t.Fatalf("host .git/hooks/pre-commit was modified: (%q, %v)", string(gotHook), err)
	}
}

func TestWrapContainerCommand_StagingDiskBoundFailsClosed(t *testing.T) {
	oldRunner := containerExecRunner
	oldMaxBytes := maxStagedWorkspaceBytes
	t.Cleanup(func() {
		containerExecRunner = oldRunner
		maxStagedWorkspaceBytes = oldMaxBytes
	})
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}
	maxStagedWorkspaceBytes = 64

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "big.bin"), make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"true"})
	if err == nil {
		_ = wrapped.Close()
		t.Fatalf("expected WrapContainerCommand to fail closed when staging disk bound is exceeded")
	}
	if !strings.Contains(err.Error(), "disk limit") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWrapContainerCommand_ReadOnlySkipsSyncBack(t *testing.T) {
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	hostFile := filepath.Join(ws, "readme.txt")
	if err := os.WriteFile(hostFile, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		ReadOnly:     true,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}

	stagedDir, ro := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	if !ro {
		t.Fatalf("expected ro workspace mount for ReadOnly spec")
	}
	if err := os.WriteFile(filepath.Join(stagedDir, "readme.txt"), []byte("modified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped.Close(): %v", err)
	}
	if got, err := os.ReadFile(hostFile); err != nil || string(got) != "original\n" {
		t.Fatalf("ReadOnly container modified host file: (%q, %v)", string(got), err)
	}
}

func TestBuildContainerRunArgs_ProtectsLinkedWorktreeGitPointer(t *testing.T) {
	base := t.TempDir()
	mainGit := filepath.Join(base, "main", ".git")
	wtAdmin := filepath.Join(mainGit, "worktrees", "wt")
	if err := os.MkdirAll(wtAdmin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtAdmin, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0o750); err != nil {
		t.Fatal(err)
	}
	pointerPath := filepath.Join(wt, ".git")
	if err := os.WriteFile(pointerPath, []byte("gitdir: ../main/.git/worktrees/wt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	args, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: wt,
		GitDir:       wtAdmin,
		GitCommonDir: mainGit,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"git", "status"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS: %v", err)
	}

	wantPointerRO := pointerPath + ":/workspace/.git:ro"
	if !slices.Contains(args, wantPointerRO) {
		t.Errorf("missing read-only .git pointer overlay %q in %v", wantPointerRO, args)
	}

	// ReadOnly workspace mode must not add redundant .git overlays.
	roArgs, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: wt,
		ReadOnly:     true,
		GitDir:       wtAdmin,
		GitCommonDir: mainGit,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"git", "status"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS(ReadOnly): %v", err)
	}
	if slices.Contains(roArgs, wantPointerRO) {
		t.Errorf("ReadOnly workspace mode should not add redundant overlay %q in %v", wantPointerRO, roArgs)
	}

	// WrapContainerCommand stages a .git-free workspace copy instead of
	// bind-mounting the linked worktree directly, so the host .git pointer
	// file is excluded from the container mount and protected on Close().
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, a []string) (string, string, error) {
		if binary != "docker" {
			return "", "not found", errors.New("not found")
		}
		if len(a) > 1 && a[0] == "image" && a[1] == "inspect" {
			return "[]", "", nil
		}
		return "27.0.0", "", nil
	}
	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: wt,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"git", "status"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(linked worktree): %v", err)
	}
	stagedDir, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	resolvedWT := wt
	if realWT, err := filepath.EvalSymlinks(wt); err == nil {
		resolvedWT = realWT
	}
	if stagedDir == wt || stagedDir == resolvedWT {
		t.Fatalf("WrapContainerCommand mounted WorktreeRoot %q directly instead of staging", stagedDir)
	}
	if _, statErr := os.Lstat(filepath.Join(stagedDir, ".git")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("staged workspace must exclude linked worktree .git pointer file (lstat err=%v)", statErr)
	}
	if err := os.WriteFile(filepath.Join(stagedDir, ".git"), []byte("gitdir: /evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wrapped.Close(); err == nil {
		t.Errorf("expected Close() to refuse syncing .git pointer overwrite back to host worktree")
	}
	if got, err := os.ReadFile(pointerPath); err != nil || string(got) != "gitdir: ../main/.git/worktrees/wt\n" {
		t.Errorf("host .git pointer file was modified: (%q, %v)", string(got), err)
	}
}

func TestBuildContainerRunArgs_ProtectsAbsentGitHooksAndConfigWorktree(t *testing.T) {
	repo := t.TempDir()
	dotGit := filepath.Join(repo, ".git")
	if err := os.MkdirAll(dotGit, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotGit, "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Ensure .git/hooks, .git/modules, and .git/config.worktree do not exist.
	for _, absent := range []string{"hooks", "modules", "config.worktree"} {
		_ = os.RemoveAll(filepath.Join(dotGit, absent))
	}

	args, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: repo,
		GitDir:       dotGit,
		GitCommonDir: dotGit,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"sh", "-c", "true"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS: %v", err)
	}

	wantDotGitRO := dotGit + ":/workspace/.git:ro"
	if !slices.Contains(args, wantDotGitRO) {
		t.Errorf("missing read-only .git overlay %q in %v", wantDotGitRO, args)
	}
	// Must not create placeholder directories/files on the host filesystem.
	for _, absent := range []string{"hooks", "modules", "config.worktree"} {
		if _, statErr := os.Lstat(filepath.Join(dotGit, absent)); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("host path .git/%s must not be created (lstat err=%v)", absent, statErr)
		}
	}

	// Absent custom HooksPath inside WorktreeRoot must fail closed without creating it.
	absentHooks := filepath.Join(repo, ".githooks")
	if _, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: repo,
		GitDir:       dotGit,
		GitCommonDir: dotGit,
		HooksPath:    absentHooks,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"sh", "-c", "true"}, "linux"); err == nil {
		t.Fatalf("expected fail-closed error for absent custom HooksPath %q, got nil", absentHooks)
	}
	if _, statErr := os.Lstat(absentHooks); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("host HooksPath %q must not be created (lstat err=%v)", absentHooks, statErr)
	}

	// Symlinked custom HooksPath inside WorktreeRoot must also fail closed.
	if runtime.GOOS != "windows" {
		outsideTarget := t.TempDir()
		symlinkHooks := filepath.Join(repo, ".symlink-hooks")
		if err := os.Symlink(outsideTarget, symlinkHooks); err != nil {
			t.Fatal(err)
		}
		if _, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
			WorktreeRoot: repo,
			GitDir:       dotGit,
			GitCommonDir: dotGit,
			HooksPath:    symlinkHooks,
			Image:        "alpine:3.20",
			Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		}, "", []string{"sh", "-c", "true"}, "linux"); err == nil {
			t.Fatalf("expected fail-closed error for symlinked custom HooksPath %q, got nil", symlinkHooks)
		}
	}
}

func TestValidateContainerMounts_RejectsEnclosingWritableMount(t *testing.T) {
	repo := t.TempDir()
	dotGit := filepath.Join(repo, ".git")
	if err := os.MkdirAll(dotGit, 0o750); err != nil {
		t.Fatal(err)
	}

	// Enclosing writable mount without a matching read-only overlay of .git must be rejected.
	if err := ValidateContainerMounts([]string{repo + ":/workspace:rw"}, dotGit); err == nil {
		t.Fatal("expected enclosing writable mount without RO .git overlay to be rejected, got nil")
	} else if !strings.Contains(err.Error(), "security violation") {
		t.Errorf("expected security violation error, got: %v", err)
	}

	// Partial overlay covering only .git/hooks does not protect gitCommonDir (.git).
	if err := ValidateContainerMounts([]string{
		repo + ":/workspace:rw",
		filepath.Join(dotGit, "hooks") + ":/workspace/.git/hooks:ro",
	}, dotGit); err == nil {
		t.Fatal("expected enclosing writable mount with only .git/hooks RO overlay to be rejected, got nil")
	}

	// RO overlay mounted at an unrelated container destination does not shadow /workspace/.git.
	if err := ValidateContainerMounts([]string{
		repo + ":/workspace:rw",
		dotGit + ":/elsewhere/.git:ro",
	}, dotGit); err == nil {
		t.Fatal("expected enclosing writable mount with mismatched RO overlay destination to be rejected, got nil")
	}

	// Direct writable mount of gitCommonDir or a child inside it is still rejected even if an RO overlay exists.
	if err := ValidateContainerMounts([]string{
		filepath.Join(dotGit, "hooks") + ":/hooks:rw",
	}, dotGit); err == nil {
		t.Fatal("expected writable mount inside gitCommonDir to be rejected")
	}

	// Matching read-only overlay of gitCommonDir at /workspace/.git is allowed.
	if err := ValidateContainerMounts([]string{
		repo + ":/workspace:rw",
		dotGit + ":/workspace/.git:ro",
	}, dotGit); err != nil {
		t.Errorf("expected enclosing writable mount with matching RO .git overlay to be allowed, got: %v", err)
	}
}

func TestContainerSpecDenyReadAndDenyWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path semantics")
	}
	ws := t.TempDir()
	outside := t.TempDir()

	denyReadFile := filepath.Join(ws, "secrets", "api.key")
	denyReadDir := filepath.Join(ws, "vault")
	denyWriteFile := filepath.Join(ws, "config", "prod.yaml")
	denyWriteDir := filepath.Join(ws, "locked")
	overlapFile := filepath.Join(ws, "both.txt")
	outsideFile := filepath.Join(outside, "host.txt")

	for _, dir := range []string{filepath.Dir(denyReadFile), denyReadDir, filepath.Dir(denyWriteFile), denyWriteDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{denyReadFile, denyWriteFile, overlapFile, outsideFile} {
		if err := os.WriteFile(f, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	symlinkEscape := filepath.Join(ws, "link-escape")
	if err := os.Symlink(outsideFile, symlinkEscape); err != nil {
		t.Fatal(err)
	}

	args, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: ws,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		DenyRead:     []string{"secrets/api.key", denyReadDir, "both.txt"},
		DenyWrite:    []string{"config/prod.yaml", denyWriteDir, "both.txt"},
	}, "", []string{"sh", "-c", "true"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS: %v", err)
	}

	realWS := resolveExistingPrefix(ws)
	for _, want := range []string{
		"/dev/null:/workspace/secrets/api.key:ro",
		"/dev/null:/workspace/both.txt:ro",
		"/workspace/vault:ro",
		filepath.Join(realWS, "config", "prod.yaml") + ":/workspace/config/prod.yaml:ro",
		filepath.Join(realWS, "locked") + ":/workspace/locked:ro",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("container args missing %q:\n%v", want, args)
		}
	}
	// Verify --tmpfs precedes /workspace/vault:ro.
	tmpfsIdx := slices.Index(args, "--tmpfs")
	if tmpfsIdx < 0 || tmpfsIdx+1 >= len(args) || args[tmpfsIdx+1] != "/workspace/vault:ro" {
		t.Errorf("expected --tmpfs /workspace/vault:ro in args: %v", args)
	}
	// Overlapping DenyRead+DenyWrite file must not be re-exposed via bind mount.
	if slices.Contains(args, filepath.Join(realWS, "both.txt")+":/workspace/both.txt:ro") {
		t.Errorf("overlapping DenyRead+DenyWrite file was re-exposed by DenyWrite mount: %v", args)
	}

	// ReadOnly workspace already enforces DenyWrite inside WorktreeRoot.
	if _, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: ws,
		ReadOnly:     true,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		DenyWrite:    []string{"config/prod.yaml"},
	}, "", []string{"sh", "-c", "true"}, "linux"); err != nil {
		t.Fatalf("ReadOnly container with in-workspace DenyWrite should succeed, got: %v", err)
	}

	// Fail-closed cases for container deny enforcement.
	badCases := []struct {
		name      string
		denyRead  []string
		denyWrite []string
	}{
		{"outside-deny-read", []string{outsideFile}, nil},
		{"outside-deny-write", nil, []string{outsideFile}},
		{"worktree-root-deny-read", []string{ws}, nil},
		{"absent-deny-read", []string{"missing.txt"}, nil},
		{"absent-deny-write", nil, []string{"missing.txt"}},
		{"symlink-deny-read", []string{"link-escape"}, nil},
		{"nul-byte", []string{"bad\x00file"}, nil},
		{"glob-syntax", nil, []string{"config/*.yaml"}},
		{"colon-separator", []string{"bad:name"}, nil},
	}
	for _, tc := range badCases {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			_, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
				WorktreeRoot: ws,
				Image:        "alpine:3.20",
				Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
				DenyRead:     tc.denyRead,
				DenyWrite:    tc.denyWrite,
			}, "", []string{"sh", "-c", "true"}, "linux")
			if err == nil {
				t.Errorf("buildContainerRunArgsForOS(%s) succeeded, want fail-closed error", tc.name)
			}
		})
	}
}

func mustSBPLString(t *testing.T, s string) string {
	t.Helper()
	q, err := sbplString(s)
	if err != nil {
		t.Fatalf("sbplString(%q): %v", s, err)
	}
	return q
}

func TestBuildContainerRunArgs_ProtectsStandaloneConfigWorktree(t *testing.T) {
	base := t.TempDir()
	// Standalone repo with absent .git/hooks and .git/modules and existing .git/config.worktree:
	// .git must be overlaid read-only (blocking creation of absent hooks/modules) and
	// .git/config.worktree must be overlaid read-only without creating host directories.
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

	standaloneArgs, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot: standalone,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"sh", "-c", "true"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS(standalone absent hooks): %v", err)
	}
	for _, want := range []string{
		standaloneGit + ":/workspace/.git:ro",
		filepath.Join(standaloneGit, "config") + ":/workspace/.git/config:ro",
		filepath.Join(standaloneGit, "config.worktree") + ":/workspace/.git/config.worktree:ro",
	} {
		if !slices.Contains(standaloneArgs, want) {
			t.Errorf("standalone repo missing read-only overlay %q in %v", want, standaloneArgs)
		}
	}
	for _, absent := range []string{
		filepath.Join(standaloneGit, "hooks"),
		filepath.Join(standaloneGit, "modules"),
	} {
		if _, statErr := os.Lstat(absent); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("host path %s must not be created (lstat err=%v)", absent, statErr)
		}
	}
}

func TestWrapContainerCommand_SecretDiscoveryModeMergesWorktreeAndWritableRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an extra writable root is mounted at its host path, which must be a POSIX path")
	}
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(base, "worktree")
	extraRoot := filepath.Join(base, "extra-writable")
	for _, d := range []string{ws, extraRoot} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	wsEnv := filepath.Join(ws, ".env")
	extraEnv := filepath.Join(extraRoot, ".env")
	explicitFile := filepath.Join(ws, "custom-secret.txt")
	for _, f := range []string{wsEnv, extraEnv, explicitFile} {
		if err := os.WriteFile(f, []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hasMaskedDest := func(argv []string, containerDest string) bool {
		suffix := ":" + containerDest + ":ro"
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "--volume" && strings.HasSuffix(argv[i+1], suffix) {
				return true
			}
		}
		return false
	}

	// Zero-value SecretDiscoveryMode (SecretDiscoveryMerge) must discover .env
	// in both WorktreeRoot and WritableRoots alongside explicit RepoSecretFiles.
	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:    ws,
		WritableRoots:   []string{extraRoot},
		Runtime:         RuntimeDocker,
		Image:           "alpine:3.20",
		Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		RepoSecretFiles: []string{explicitFile},
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(zero-value merge): %v", err)
	}
	defer func() { _ = wrapped.Close() }()

	if !hasMaskedDest(wrapped.Argv, "/workspace/.env") {
		t.Errorf("zero-value merge missed /workspace/.env mask in %v", wrapped.Argv)
	}
	if !hasMaskedDest(wrapped.Argv, "/workspace/custom-secret.txt") {
		t.Errorf("zero-value merge missed explicit /workspace/custom-secret.txt mask in %v", wrapped.Argv)
	}
	if !hasMaskedDest(wrapped.Argv, extraEnv) {
		t.Errorf("zero-value merge missed WritableRoots .env mask %q in %v", extraEnv, wrapped.Argv)
	}

	// SecretDiscoveryExplicitOnly skips walking WorktreeRoot and WritableRoots.
	explicitOnly, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:        ws,
		WritableRoots:       []string{extraRoot},
		Runtime:             RuntimeDocker,
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		RepoSecretFiles:     []string{explicitFile},
		SecretDiscoveryMode: SecretDiscoveryExplicitOnly,
	}, []string{"true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(explicit_only): %v", err)
	}
	defer func() { _ = explicitOnly.Close() }()

	if !hasMaskedDest(explicitOnly.Argv, "/workspace/custom-secret.txt") {
		t.Errorf("explicit_only missed explicit /workspace/custom-secret.txt mask in %v", explicitOnly.Argv)
	}
	if hasMaskedDest(explicitOnly.Argv, "/workspace/.env") {
		t.Errorf("explicit_only unexpectedly masked /workspace/.env in %v", explicitOnly.Argv)
	}
	if hasMaskedDest(explicitOnly.Argv, extraEnv) {
		t.Errorf("explicit_only unexpectedly masked WritableRoots .env %q in %v", extraEnv, explicitOnly.Argv)
	}

	// Unknown SecretDiscoveryMode must fail closed with an explicit error.
	if badWrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:        ws,
		Runtime:             RuntimeDocker,
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		SecretDiscoveryMode: SecretDiscoveryMode("unknown"),
	}, []string{"true"}); err == nil {
		_ = badWrapped.Close()
		t.Fatalf("expected error for unknown SecretDiscoveryMode")
	}
}

func collectVolumeMounts(argv []string) []string {
	var out []string
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--volume" {
			out = append(out, argv[i+1])
		}
	}
	return out
}

func TestContainerMountPlanner_V212OverlappingWritableRoots(t *testing.T) {
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	parent := t.TempDir()
	if realParent, err := filepath.EvalSymlinks(parent); err == nil {
		parent = realParent
	}
	ws := filepath.Join(parent, "repo")
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	subEnv := filepath.Join(sub, ".env")
	if err := os.WriteFile(subEnv, []byte("SUB_SECRET=leak\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "app.go"), []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	writableRoots := []string{sub}
	if runtime.GOOS != "windows" {
		subAlias := filepath.Join(parent, "sub-alias")
		if err := os.Symlink(sub, subAlias); err != nil {
			t.Fatal(err)
		}
		wsAlias := filepath.Join(parent, "ws-alias")
		if err := os.Symlink(ws, wsAlias); err != nil {
			t.Fatal(err)
		}
		writableRoots = append(writableRoots, subAlias, wsAlias)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:  ws,
		WritableRoots: writableRoots,
		Runtime:       RuntimeDocker,
		Image:         "alpine:3.20",
		Egress:        EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(overlapping WritableRoots): %v", err)
	}
	defer func() { _ = wrapped.Close() }()

	mounts := collectVolumeMounts(wrapped.Argv)
	stagedWS, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	for _, m := range mounts {
		src, dst, _ := parseBindMountSpec(m)
		if isPathWithin(src, ws) {
			t.Errorf("V2-12 regression: unstaged host worktree path mounted in %q (ws=%q)", m, ws)
		}
		if dst == filepath.ToSlash(sub) {
			t.Errorf("V2-12 regression: overlapping worktree subdir was mounted separately at %q", m)
		}
	}
	if _, err := os.Lstat(filepath.Join(stagedWS, "sub", ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged workspace leaked sub/.env: %v", err)
	}
	foundSubEnvMask := false
	for _, m := range mounts {
		if strings.HasSuffix(m, ":/workspace/sub/.env:ro") {
			foundSubEnvMask = true
			break
		}
	}
	if !foundSubEnvMask {
		t.Errorf("missing secret mask for /workspace/sub/.env in mounts %v", mounts)
	}

	// Parent directory enclosing WorktreeRoot must be rejected fail-closed.
	if _, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:  ws,
		WritableRoots: []string{parent},
		Runtime:       RuntimeDocker,
		Image:         "alpine:3.20",
		Egress:        EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"true"}); err == nil || !strings.Contains(err.Error(), "encloses worktree root") {
		t.Fatalf("expected parent-directory WritableRoots overlap to fail closed, got: %v", err)
	}

	if runtime.GOOS != "windows" {
		parentAlias := filepath.Join(t.TempDir(), "parent-alias")
		if err := os.Symlink(parent, parentAlias); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildContainerRunArgs(RuntimeDocker, ContainerSpec{
			WorktreeRoot:  ws,
			WritableRoots: []string{parentAlias},
			Image:         "alpine:3.20",
			Egress:        EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		}, "", []string{"true"}); err == nil || !strings.Contains(err.Error(), "encloses worktree root") {
			t.Fatalf("expected symlinked parent-directory WritableRoots overlap to fail closed, got: %v", err)
		}
	}
}

func TestContainerMountPlanner_V213DenyWriteUsesStagedCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	if realWS, err := filepath.EvalSymlinks(ws); err == nil {
		ws = realWS
	}
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("ROOT_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".env"), []byte("SUB_SECRET=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "ok.txt"), []byte("safe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.env", filepath.Join(sub, "link-to-secret")); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		DenyWrite:    []string{"sub"},
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(DenyWrite): %v", err)
	}
	defer func() { _ = wrapped.Close() }()

	stagedWS, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	mounts := collectVolumeMounts(wrapped.Argv)

	wantStagedSubRO := filepath.Join(stagedWS, "sub") + ":/workspace/sub:ro"
	if !slices.Contains(mounts, wantStagedSubRO) {
		t.Fatalf("expected DenyWrite to bind staged subdir %q, got mounts: %v", wantStagedSubRO, mounts)
	}
	for _, m := range mounts {
		src, _, _ := parseBindMountSpec(m)
		if isPathWithin(src, ws) {
			t.Errorf("V2-13 regression: DenyWrite bind-mounted unstaged host path %q (ws=%q)", m, ws)
		}
	}

	// Verify the staged subdirectory stripped both .env and link-to-secret while keeping ok.txt.
	if _, err := os.Lstat(filepath.Join(stagedWS, "sub", "ok.txt")); err != nil {
		t.Errorf("staged sub/ok.txt missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagedWS, "sub", ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged sub/.env was not excluded: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagedWS, "sub", "link-to-secret")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged sub/link-to-secret was not excluded: %v", err)
	}
}

func TestWrapContainerCommand_MultiRootStagingSyncBackAndSharedBudgets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an extra writable root is mounted at its host path, which must be a POSIX path")
	}
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	extra := t.TempDir()
	if realWS, err := filepath.EvalSymlinks(ws); err == nil {
		ws = realWS
	}
	if realExtra, err := filepath.EvalSymlinks(extra); err == nil {
		extra = realExtra
	}
	extraNested := filepath.Join(extra, "nested")
	if err := os.MkdirAll(extraNested, 0o750); err != nil {
		t.Fatal(err)
	}

	wsMain := filepath.Join(ws, "main.go")
	wsEnv := filepath.Join(ws, ".env")
	extraNote := filepath.Join(extra, "note.txt")
	extraSecret := filepath.Join(extra, "creds.pem")
	if err := os.WriteFile(wsMain, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsEnv, []byte("WS_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraNote, []byte("initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraSecret, []byte("EXTRA_PRIVATE_KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:  ws,
		WritableRoots: []string{extraNested, extra},
		Runtime:       RuntimeDocker,
		Image:         "alpine:3.20",
		Egress:        EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand(multi-root): %v", err)
	}

	stagedWS, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	stagedExtra, extraRO := findWorkspaceVolumeSource(t, wrapped.Argv, filepath.ToSlash(extra))
	if extraRO {
		t.Fatalf("expected rw mount for extra writable root")
	}
	if stagedExtra == extra || stagedExtra == stagedWS {
		t.Fatalf("extra writable root was not staged into its own isolated dir: stagedExtra=%q extra=%q stagedWS=%q", stagedExtra, extra, stagedWS)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(stagedExtra)
		if statErr != nil {
			t.Fatalf("stat stagedExtra: %v", statErr)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("stagedExtra mode = %o, want 0700", info.Mode().Perm())
		}
	}

	// Verify nested extra root was deduplicated (no separate mount for extra/nested).
	mounts := collectVolumeMounts(wrapped.Argv)
	for _, m := range mounts {
		src, dst, _ := parseBindMountSpec(m)
		if isPathWithin(src, ws) || isPathWithin(src, extra) {
			t.Errorf("unstaged host path mounted in %q", m)
		}
		if dst == filepath.ToSlash(extraNested) {
			t.Errorf("nested extra writable root should have collapsed into parent extra root: %q", m)
		}
	}

	// Secrets in both roots must be excluded from staging.
	if _, err := os.Lstat(filepath.Join(stagedWS, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stagedWS leaked .env: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagedExtra, "creds.pem")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stagedExtra leaked creds.pem: %v", err)
	}

	// Edit non-secret files in both staged roots and verify sync-back + cleanup.
	if err := os.WriteFile(filepath.Join(stagedWS, "main.go"), []byte("package main // edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagedExtra, "note.txt"), []byte("updated-extra\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped.Close(): %v", err)
	}
	if _, err := os.Lstat(stagedWS); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stagedWS still exists after Close: %v", err)
	}
	if _, err := os.Lstat(stagedExtra); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stagedExtra still exists after Close: %v", err)
	}
	if got, err := os.ReadFile(wsMain); err != nil || string(got) != "package main // edited\n" {
		t.Errorf("host ws main.go = (%q, %v), want edited", string(got), err)
	}
	if got, err := os.ReadFile(extraNote); err != nil || string(got) != "updated-extra\n" {
		t.Errorf("host extra note.txt = (%q, %v), want updated-extra", string(got), err)
	}
	if got, err := os.ReadFile(extraSecret); err != nil || string(got) != "EXTRA_PRIVATE_KEY\n" {
		t.Errorf("host extra creds.pem was altered: (%q, %v)", string(got), err)
	}

	// Shared byte budget across WorktreeRoot and WritableRoots must fail closed.
	oldMaxBytes := maxStagedWorkspaceBytes
	t.Cleanup(func() { maxStagedWorkspaceBytes = oldMaxBytes })
	maxStagedWorkspaceBytes = 64
	if err := os.WriteFile(filepath.Join(ws, "a.bin"), make([]byte, 40), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra, "b.bin"), make([]byte, 40), 0o600); err != nil {
		t.Fatal(err)
	}
	if w, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:  ws,
		WritableRoots: []string{extra},
		Runtime:       RuntimeDocker,
		Image:         "alpine:3.20",
		Egress:        EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, []string{"true"}); err == nil {
		_ = w.Close()
		t.Fatal("expected shared staging byte budget across WorktreeRoot + WritableRoots to fail closed")
	} else if !strings.Contains(err.Error(), "disk limit") {
		t.Fatalf("unexpected error for shared byte budget: %v", err)
	}
}

func TestResolveContainerSecretPath_MasksAllMatchingMounts(t *testing.T) {
	ws := t.TempDir()
	if realWS, err := filepath.EvalSymlinks(ws); err == nil {
		ws = realWS
	}
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(sub, ".env")
	if err := os.WriteFile(secretFile, []byte("S=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := []plannedContainerRoot{
		{
			hostRoot:      ws,
			canonHostRoot: ws,
			containerRoot: "/workspace",
		},
		{
			hostRoot:      sub,
			canonHostRoot: sub,
			containerRoot: "/alt/sub",
		},
	}

	_, dests, _, exists, err := resolveContainerSecretPath(secretFile, roots)
	if err != nil {
		t.Fatalf("resolveContainerSecretPath: %v", err)
	}
	if !exists {
		t.Fatal("expected secretFile to exist")
	}
	if !slices.Contains(dests, "/workspace/sub/.env") || !slices.Contains(dests, "/alt/sub/.env") {
		t.Fatalf("expected secretFile to map to both container destinations, got %v", dests)
	}
}

func TestValidateContainerMounts_RejectsStagedWorktreeLeaks(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	sub := filepath.Join(ws, "sub")
	staged := t.TempDir()
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}

	// Staging active with empty gitCommonDir must still reject any raw host mount
	// touching WorktreeRoot (both rw and ro, direct, subdir, or enclosing parent).
	badMounts := [][]string{
		{ws + ":/workspace:rw"},
		{ws + ":/workspace:ro"},
		{staged + ":/workspace:rw", sub + ":/workspace/sub:ro"},
		{staged + ":/workspace:rw", sub + ":" + filepath.ToSlash(sub) + ":rw"},
		{staged + ":/workspace:rw", parent + ":/parent:ro"},
	}
	for _, mounts := range badMounts {
		if err := ValidateContainerMounts(mounts, "", ws); err == nil {
			t.Errorf("ValidateContainerMounts(%v, \"\", ws) = nil, want security violation", mounts)
		} else if !strings.Contains(err.Error(), "security violation") {
			t.Errorf("ValidateContainerMounts(%v) error = %q, want security violation", mounts, err.Error())
		}
	}

	// Mounts strictly from the staged directory and /dev/null must be allowed.
	goodMounts := []string{
		staged + ":/workspace:rw",
		filepath.Join(staged, "sub") + ":/workspace/sub:ro",
		"/dev/null:/workspace/.env:ro",
	}
	if err := ValidateContainerMounts(goodMounts, "", ws); err != nil {
		t.Errorf("ValidateContainerMounts(staged mounts) = %v, want nil", err)
	}
}

func TestBuildContainerRunArgs_OverlappingWritableRootsAndParentRejection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink and path semantics")
	}
	base := t.TempDir()
	ws := filepath.Join(base, "worktree")
	sub := filepath.Join(ws, "sub")
	external := filepath.Join(base, "external-cache")
	staged := filepath.Join(base, "staged")
	stagedExternal := filepath.Join(base, "staged-external")
	for _, dir := range []string{sub, external, staged, stagedExternal} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	subEnv := filepath.Join(sub, ".env")
	if err := os.WriteFile(subEnv, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wsAlias := filepath.Join(base, "ws-alias")
	if err := os.Symlink(ws, wsAlias); err != nil {
		t.Fatal(err)
	}
	subAlias := filepath.Join(base, "sub-alias")
	if err := os.Symlink(sub, subAlias); err != nil {
		t.Fatal(err)
	}
	parentAlias := filepath.Join(t.TempDir(), "parent-alias")
	if err := os.Symlink(base, parentAlias); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(ws, "escape-link")
	if err := os.Symlink(external, escapeLink); err != nil {
		t.Fatal(err)
	}

	// V2-12: Worktree subdirectory and symlink aliases in WritableRoots must be
	// skipped (no raw host bind mount), while non-overlapping external roots
	// remain mounted from their staged copy (never the raw host path while
	// staging is active).
	args, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot:        ws,
		stagedWorktreeRoot:  staged,
		stagedWritableRoots: map[string]string{resolveExistingPrefix(external): stagedExternal},
		WritableRoots:       []string{sub, wsAlias, subAlias, external},
		RepoSecretFiles:     []string{subEnv},
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"sh", "-c", "true"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS(overlapping WritableRoots): %v", err)
	}

	for _, forbiddenMount := range []string{
		sub + ":" + sub + ":rw",
		wsAlias + ":" + wsAlias + ":rw",
		subAlias + ":" + subAlias + ":rw",
	} {
		if slices.Contains(args, forbiddenMount) {
			t.Errorf("overlapping WritableRoots produced raw host mount %q in %v", forbiddenMount, args)
		}
	}
	if !slices.Contains(args, stagedExternal+":"+external+":rw") {
		t.Errorf("expected staged external WritableRoots mount %q in %v", stagedExternal+":"+external+":rw", args)
	}
	if slices.Contains(args, external+":"+external+":rw") {
		t.Errorf("staging active but external WritableRoot mounted from raw host path in %v", args)
	}
	if !slices.Contains(args, "/dev/null:/workspace/sub/.env:ro") {
		t.Errorf("expected secret mask for /workspace/sub/.env in %v", args)
	}

	// Parent directory of WorktreeRoot (directly or via symlink alias) must fail closed.
	for _, tc := range []struct {
		name    string
		root    string
		wantErr string
	}{
		{"direct-parent", base, "encloses worktree root"},
		{"symlink-parent", parentAlias, "encloses worktree root"},
		{"escape-symlink-inside-worktree", escapeLink, "traverses a symlink outside worktree root"},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			_, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
				WorktreeRoot:       ws,
				stagedWorktreeRoot: staged,
				WritableRoots:      []string{tc.root},
				Image:              "alpine:3.20",
				Egress:             EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
			}, "", []string{"sh", "-c", "true"}, "linux")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("buildContainerRunArgsForOS(%s=%q) err = %v, want fail-closed error containing %q", tc.name, tc.root, err, tc.wantErr)
			}
		})
	}
}

func TestBuildContainerRunArgs_MultiRootSecretMasking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink and path semantics")
	}
	base := t.TempDir()
	ws := filepath.Join(base, "worktree")
	extReal := filepath.Join(base, "ext-real")
	extSecretsDir := filepath.Join(extReal, "secrets")
	for _, dir := range []string{ws, extSecretsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	extEnv := filepath.Join(extReal, ".env")
	if err := os.WriteFile(extEnv, []byte("TOKEN=topsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	extAlias := filepath.Join(base, "ext-alias")
	if err := os.Symlink(extReal, extAlias); err != nil {
		t.Fatal(err)
	}

	// Both extReal and extAlias are external non-worktree mounts pointing to the same
	// directory. Every mounted container destination for the secret file and secret dir
	// must receive a mask.
	args, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot:    ws,
		WritableRoots:   []string{extReal, extAlias},
		RepoSecretFiles: []string{extEnv},
		RepoSecretDirs:  []string{extSecretsDir},
		Image:           "alpine:3.20",
		Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"sh", "-c", "true"}, "linux")
	if err != nil {
		t.Fatalf("buildContainerRunArgsForOS(multi-root secrets): %v", err)
	}

	// The unified planner collapses the alias into a single writable mount, so
	// the secret file and secret dir — named through extReal, whichever spelling
	// the planner kept — must be masked at every mounted destination.
	var mountedExtDests []string
	for _, m := range collectVolumeMounts(args) {
		_, dst, ro := parseBindMountSpec(m)
		if !ro && (dst == filepath.ToSlash(extReal) || dst == filepath.ToSlash(extAlias)) {
			mountedExtDests = append(mountedExtDests, dst)
		}
	}
	if len(mountedExtDests) != 1 {
		t.Fatalf("expected aliased external roots to collapse into one writable mount, got %v in %v", mountedExtDests, args)
	}
	for _, dst := range mountedExtDests {
		wantFile := "/dev/null:" + path.Join(dst, ".env") + ":ro"
		if !slices.Contains(args, wantFile) {
			t.Errorf("missing multi-root secret file mask %q in %v", wantFile, args)
		}
		wantDir := "type=tmpfs,destination=" + path.Join(dst, "secrets") + ",readonly"
		if !slices.Contains(args, wantDir) {
			t.Errorf("missing multi-root secret dir mask %q in %v", wantDir, args)
		}
	}
}

func TestWrapContainerCommand_StagedDenyWriteAndOverlappingWritableRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink and path semantics")
	}
	oldRunner := containerExecRunner
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, args []string) (string, string, error) {
		if binary != "docker" {
			return "", "not found", errors.New("not found")
		}
		if len(args) > 1 && args[0] == "image" && args[1] == "inspect" {
			return "[]", "", nil
		}
		return "27.0.0", "", nil
	}

	base := t.TempDir()
	ws := filepath.Join(base, "worktree")
	sub := filepath.Join(ws, "sub")
	secretsDir := filepath.Join(ws, "secrets")
	for _, dir := range []string{sub, secretsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	hostSecret := filepath.Join(ws, ".env")
	if err := os.WriteFile(hostSecret, []byte("API_KEY=real-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretsDir, "key.pem"), []byte("PRIVATE KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "safe.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// V2-13: Symlink inside DenyWrite directory pointing to a repository secret.
	secretLink := filepath.Join(sub, "leak-env")
	if err := os.Symlink(hostSecret, secretLink); err != nil {
		t.Fatal(err)
	}

	subAlias := filepath.Join(base, "sub-alias")
	if err := os.Symlink(sub, subAlias); err != nil {
		t.Fatal(err)
	}

	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:        ws,
		WritableRoots:       []string{sub, subAlias},
		DenyWrite:           []string{"sub", "secrets"},
		Runtime:             RuntimeDocker,
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		SecretDiscoveryMode: SecretDiscoveryMerge,
	}, []string{"sh", "-c", "true"})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}
	t.Cleanup(func() { _ = wrapped.Close() })

	stagedDir, _ := findWorkspaceVolumeSource(t, wrapped.Argv, "/workspace")
	realWS := resolveExistingPrefix(ws)

	// V2-12: No raw host mount for sub or subAlias.
	for _, forbidden := range []string{
		sub + ":" + sub + ":rw",
		filepath.Join(realWS, "sub") + ":" + filepath.Join(realWS, "sub") + ":rw",
		subAlias + ":" + subAlias + ":rw",
	} {
		if slices.Contains(wrapped.Argv, forbidden) {
			t.Errorf("WrapContainerCommand mounted overlapping WritableRoot %q in %v", forbidden, wrapped.Argv)
		}
	}

	// V2-13: DenyWrite on "sub" must bind stagedDir/sub:/workspace/sub:ro, NOT real host sub.
	wantStagedSubRO := filepath.Join(stagedDir, "sub") + ":/workspace/sub:ro"
	if !slices.Contains(wrapped.Argv, wantStagedSubRO) {
		t.Errorf("expected staged DenyWrite mount %q in %v", wantStagedSubRO, wrapped.Argv)
	}
	for _, bad := range []string{
		sub + ":/workspace/sub:ro",
		filepath.Join(realWS, "sub") + ":/workspace/sub:ro",
	} {
		if slices.Contains(wrapped.Argv, bad) {
			t.Errorf("DenyWrite bound unstaged host directory %q in %v", bad, wrapped.Argv)
		}
	}
	// Verify the secret symlink was stripped from the staged DenyWrite directory.
	if _, statErr := os.Lstat(filepath.Join(stagedDir, "sub", "leak-env")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("expected secret symlink to be absent from staged DenyWrite dir, lstat err=%v", statErr)
	}

	// Stripped secret directory in DenyWrite must NOT bind the real host secrets dir.
	for _, bad := range []string{
		secretsDir + ":/workspace/secrets:ro",
		filepath.Join(realWS, "secrets") + ":/workspace/secrets:ro",
	} {
		if slices.Contains(wrapped.Argv, bad) {
			t.Errorf("DenyWrite re-exposed stripped secret directory %q in %v", bad, wrapped.Argv)
		}
	}

	// Unmasked path stripped from stagedWorktreeRoot must fail closed rather than binding real host path.
	unmaskedHostDir := filepath.Join(ws, "stripped-only")
	if err := os.MkdirAll(unmaskedHostDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := buildContainerRunArgsForOS(RuntimeDocker, ContainerSpec{
		WorktreeRoot:       ws,
		stagedWorktreeRoot: stagedDir,
		DenyWrite:          []string{"stripped-only"},
		Image:              "alpine:3.20",
		Egress:             EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
	}, "", []string{"sh", "-c", "true"}, "linux"); err == nil {
		t.Errorf("expected fail-closed error when DenyWrite path is absent from stagedWorktreeRoot and unmasked")
	}

	// WrapContainerCommand must also reject a parent directory in WritableRoots.
	if _, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot:        ws,
		WritableRoots:       []string{base},
		Runtime:             RuntimeDocker,
		Image:               "alpine:3.20",
		Egress:              EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
		SecretDiscoveryMode: SecretDiscoveryMerge,
	}, []string{"sh", "-c", "true"}); err == nil {
		t.Errorf("WrapContainerCommand accepted parent directory %q in WritableRoots, want fail-closed error", base)
	}
}

func TestResolveContainerSecretPath_MultiRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink and path semantics")
	}
	base := t.TempDir()
	rootA := filepath.Join(base, "root-a")
	subDir := filepath.Join(rootA, "sub")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(subDir, ".env")
	if err := os.WriteFile(secretFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := []plannedContainerRoot{
		{hostRoot: rootA, canonHostRoot: resolveExistingPrefix(rootA), mountSource: rootA, containerRoot: "/workspace"},
		{hostRoot: subDir, canonHostRoot: resolveExistingPrefix(subDir), mountSource: subDir, containerRoot: "/mnt/sub"},
	}
	_, dests, info, exists, err := resolveContainerSecretPath(secretFile, roots)
	if err != nil {
		t.Fatalf("resolveContainerSecretPath: %v", err)
	}
	if !exists || info == nil || info.IsDir() {
		t.Fatalf("expected existing regular file, got exists=%v info=%v", exists, info)
	}
	want := []string{"/workspace/sub/.env", "/mnt/sub/.env"}
	if !slices.Equal(dests, want) {
		t.Errorf("resolveContainerSecretPath dests = %v, want %v", dests, want)
	}

	// Broken symlink and invalid mount separators in WritableRoots must fail closed.
	brokenLink := filepath.Join(base, "broken-link")
	if err := os.Symlink(filepath.Join(base, "does-not-exist"), brokenLink); err != nil {
		t.Fatal(err)
	}
	for _, badRoot := range []string{"relative/path", "/tmp/bad:colon", "/tmp/bad,comma", brokenLink} {
		if _, err := planContainerMounts(ContainerSpec{WorktreeRoot: rootA, WritableRoots: []string{badRoot}}); err == nil {
			t.Errorf("planContainerMounts(WritableRoots=%q) succeeded, want fail-closed error", badRoot)
		}
	}
}

func TestWorkspaceFolderValidationAndMountParsing(t *testing.T) {
	t.Run("rejects adversarial and invalid workspaceFolder values", func(t *testing.T) {
		ws := t.TempDir()
		dcDir := filepath.Join(ws, ".devcontainer")
		if err := os.MkdirAll(dcDir, 0o750); err != nil {
			t.Fatal(err)
		}
		dcPath := filepath.Join(dcDir, "devcontainer.json")

		cases := []struct {
			name            string
			workspaceFolder string
		}{
			{name: "V3-06_comma_mount_injection", workspaceFolder: "/workspace,source=/,type=bind,destination=/host"},
			{name: "V3-07_colon_ro_injection", workspaceFolder: "/workspace:ro"},
			{name: "V3-08_root_path", workspaceFolder: "/"},
			{name: "V3-09_reserved_manvi_proxy", workspaceFolder: "/run/manvi-proxy"},
			{name: "reserved_manvi_proxy_child", workspaceFolder: "/run/manvi-proxy/sub"},
			{name: "reserved_proc", workspaceFolder: "/proc"},
			{name: "reserved_proc_child", workspaceFolder: "/proc/self"},
			{name: "reserved_sys", workspaceFolder: "/sys"},
			{name: "reserved_dev", workspaceFolder: "/dev"},
			{name: "reserved_etc", workspaceFolder: "/etc"},
			{name: "reserved_run", workspaceFolder: "/run"},
			{name: "control_char_newline", workspaceFolder: "/workspace\n"},
			{name: "control_char_nul", workspaceFolder: "/workspace\x00"},
			{name: "control_char_del", workspaceFolder: "/workspace\x7f"},
			{name: "dotdot_segment", workspaceFolder: "/workspaces/../app"},
			{name: "relative_path", workspaceFolder: "workspaces/app"},
			{name: "root_via_dotslash", workspaceFolder: "/."},
			{name: "whitespace_only", workspaceFolder: "   "},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				payload, err := json.Marshal(map[string]any{
					"name":            "adversarial",
					"image":           "alpine:3.20",
					"workspaceFolder": tc.workspaceFolder,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dcPath, payload, 0o600); err != nil {
					t.Fatal(err)
				}

				if _, err := ResolveDevcontainer(ws, true, false); err == nil {
					t.Errorf("ResolveDevcontainer(workspaceFolder=%q) succeeded, want non-nil error", tc.workspaceFolder)
				}

				if _, err := BuildContainerRunArgs(RuntimeDocker, ContainerSpec{
					WorktreeRoot:    ws,
					Image:           "alpine:3.20",
					WorkspaceFolder: tc.workspaceFolder,
					Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
				}, "", []string{"sh", "-c", "true"}); err == nil {
					t.Errorf("BuildContainerRunArgs(workspaceFolder=%q) succeeded, want non-nil error", tc.workspaceFolder)
				}
			})
		}
	})

	t.Run("accepts standard custom workspaceFolder values", func(t *testing.T) {
		ws := t.TempDir()
		dcDir := filepath.Join(ws, ".devcontainer")
		if err := os.MkdirAll(dcDir, 0o750); err != nil {
			t.Fatal(err)
		}
		dcPath := filepath.Join(dcDir, "devcontainer.json")

		for _, folder := range []string{"/workspace", "/workspaces/app", "/app", "/dev-workspace"} {
			payload, err := json.Marshal(map[string]any{
				"name":            "valid",
				"image":           "alpine:3.20",
				"workspaceFolder": folder,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dcPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}

			res, err := ResolveDevcontainer(ws, true, false)
			if err != nil {
				t.Fatalf("ResolveDevcontainer(workspaceFolder=%q) failed: %v", folder, err)
			}
			if res.WorkspaceFolder != folder {
				t.Errorf("ResolveDevcontainer WorkspaceFolder = %q, want %q", res.WorkspaceFolder, folder)
			}

			if _, err := BuildContainerRunArgs(RuntimeDocker, ContainerSpec{
				WorktreeRoot:    ws,
				Image:           "alpine:3.20",
				WorkspaceFolder: folder,
				Egress:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
			}, "", []string{"sh", "-c", "true"}); err != nil {
				t.Errorf("BuildContainerRunArgs(workspaceFolder=%q) failed: %v", folder, err)
			}
		}
	})

	t.Run("parseBindMountSpec fails closed on extra colon segments and mixed rw", func(t *testing.T) {
		cases := []struct {
			spec         string
			wantSrc      string
			wantDst      string
			wantReadOnly bool
		}{
			{spec: "/host/repo:/workspace:ro", wantSrc: "/host/repo", wantDst: "/workspace", wantReadOnly: true},
			{spec: "/host/repo:/workspace:rw", wantSrc: "/host/repo", wantDst: "/workspace", wantReadOnly: false},
			{spec: "/host/repo:/workspace:ro:rw", wantSrc: "/host/repo", wantDst: "/workspace", wantReadOnly: false},
			{spec: "/host/repo:/workspace:ro,rw", wantSrc: "/host/repo", wantDst: "/workspace", wantReadOnly: false},
			{spec: `C:\repo:/workspace:ro`, wantSrc: `C:\repo`, wantDst: "/workspace", wantReadOnly: true},
			{spec: `C:\repo:/workspace:ro:rw`, wantSrc: `C:\repo`, wantDst: "/workspace", wantReadOnly: false},
		}
		for _, tc := range cases {
			src, dst, ro := parseBindMountSpec(tc.spec)
			if src != tc.wantSrc || dst != tc.wantDst || ro != tc.wantReadOnly {
				t.Errorf("parseBindMountSpec(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.spec, src, dst, ro, tc.wantSrc, tc.wantDst, tc.wantReadOnly)
			}
		}

		// ValidateContainerMounts must reject a writable git-common-dir mount disguised with :ro:rw.
		repo := t.TempDir()
		gitDir := filepath.Join(repo, ".git")
		if err := os.MkdirAll(gitDir, 0o750); err != nil {
			t.Fatal(err)
		}
		malformedMount := repo + ":/workspace:ro:rw"
		if err := ValidateContainerMounts([]string{malformedMount}, gitDir); err == nil {
			t.Errorf("ValidateContainerMounts(%q) succeeded, want fail-closed error", malformedMount)
		}
	})
}


func TestContainerEgressValidationFailClosed(t *testing.T) {
	oldRunner := containerExecRunner
	oldBridge := containerProxyBridgeResolver
	t.Cleanup(func() {
		containerExecRunner = oldRunner
		containerProxyBridgeResolver = oldBridge
	})

	execCalls := 0
	containerExecRunner = func(_ context.Context, binary string, _ []string) (string, string, error) {
		execCalls++
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	fakeBridge := filepath.Join(t.TempDir(), "manvi-proxy-bridge")
	if err := execfiletest.WriteFile(fakeBridge, []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	containerProxyBridgeResolver = func(context.Context, string, ...string) (string, error) {
		return fakeBridge, nil
	}

	ws := t.TempDir()
	baseSpec := func(ep EgressPolicy) ContainerSpec {
		return ContainerSpec{
			WorktreeRoot:    ws,
			Runtime:         RuntimeDocker,
			Image:           "alpine:3.20",
			Egress:          ep,
			ProxySocketPath: "/tmp/manvi-px-egress-test/p.sock",
			ProxyBridgePath: fakeBridge,
		}
	}

	invalidCases := []struct {
		name    string
		policy  EgressPolicy
		wantSub string
	}{
		{
			name:    "V3-03_EgressOpen_DenyRawIPs",
			policy:  EgressPolicy{Mode: EgressOpen, DenyRawIPs: true},
			wantSub: "DenyRawIPs cannot be enforced in open egress mode",
		},
		{
			name:    "V3-04_EgressAllowlist_EmptyDomains",
			policy:  EgressPolicy{Mode: EgressAllowlist, EnforcedByProxy: true},
			wantSub: "at least one allowed domain",
		},
		{
			name:    "V3-05_DefaultIsolationPolicy_Egress",
			policy:  DefaultIsolationPolicy().Egress,
			wantSub: "DenyRawIPs cannot be enforced in open egress mode",
		},
		{
			name:    "EgressAllowlist_EnforcedByProxy_False",
			policy:  EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.github.com"}, EnforcedByProxy: false},
			wantSub: "EnforcedByProxy",
		},
		{
			name:    "UnknownMode",
			policy:  EgressPolicy{Mode: EgressMode("unrestricted")},
			wantSub: "invalid egress policy mode",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err == nil {
				t.Fatalf("precondition failed: EgressPolicy.Validate() returned nil for %+v", tc.policy)
			}

			spec := baseSpec(tc.policy)

			args, err := BuildContainerRunArgs(RuntimeDocker, spec, "", []string{"true"})
			if err == nil {
				t.Fatalf("BuildContainerRunArgs(%+v) = %v, nil; want fail-closed validation error", tc.policy, args)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("BuildContainerRunArgs error = %q, want substring %q", err.Error(), tc.wantSub)
			}

			execCalls = 0
			wrapped, err := WrapContainerCommand(context.Background(), spec, []string{"true"})
			if err == nil {
				_ = wrapped.Close()
				t.Fatalf("WrapContainerCommand(%+v) succeeded with argv %v; want fail-closed validation error", tc.policy, wrapped.Argv)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("WrapContainerCommand error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if execCalls != 0 {
				t.Errorf("WrapContainerCommand invoked container runtime %d time(s) before rejecting invalid egress policy", execCalls)
			}
		})
	}

	// V3-05 parity: DefaultIsolationPolicy().Egress must fail closed in both
	// Tier 1 (resolveWorkspaceEgress) and Tier 2 container entrypoints.
	t.Run("V3-05_Tier1_Tier2_Parity", func(t *testing.T) {
		defaultEgress := DefaultIsolationPolicy().Egress
		_, tier1Err := resolveWorkspaceEgress(WorkspaceSpec{
			WorktreeRoot: ws,
			EgressPolicy: &defaultEgress,
		})
		if tier1Err == nil {
			t.Fatal("expected Tier 1 resolveWorkspaceEgress to reject DefaultIsolationPolicy().Egress")
		}
		_, runArgsErr := BuildContainerRunArgs(RuntimeDocker, baseSpec(defaultEgress), "", []string{"true"})
		if runArgsErr == nil {
			t.Fatal("expected BuildContainerRunArgs to reject DefaultIsolationPolicy().Egress")
		}
		_, wrapErr := WrapContainerCommand(context.Background(), baseSpec(defaultEgress), []string{"true"})
		if wrapErr == nil {
			t.Fatal("expected WrapContainerCommand to reject DefaultIsolationPolicy().Egress")
		}
		if runArgsErr.Error() != tier1Err.Error() || wrapErr.Error() != tier1Err.Error() {
			t.Errorf("Tier 1 / Tier 2 error mismatch: tier1=%q build=%q wrap=%q", tier1Err, runArgsErr, wrapErr)
		}
	})

	// Valid egress policies must continue to succeed.
	t.Run("ValidPolicies", func(t *testing.T) {
		validCases := []struct {
			name            string
			policy          EgressPolicy
			wantNetworkNone bool
		}{
			{
				name:            "EmptyDefaultsToDenyAll",
				policy:          EgressPolicy{},
				wantNetworkNone: true,
			},
			{
				name:            "DenyAll",
				policy:          EgressPolicy{Mode: EgressDenyAll, DenyRawIPs: true},
				wantNetworkNone: true,
			},
			{
				name:            "OpenExplicitAllowRawIPs",
				policy:          EgressPolicy{Mode: EgressOpen, DenyRawIPs: false},
				wantNetworkNone: false,
			},
			{
				name:            "AllowlistEnforcedByProxy",
				policy:          EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.github.com"}, DenyRawIPs: true, EnforcedByProxy: true},
				wantNetworkNone: true,
			},
		}

		for _, tc := range validCases {
			t.Run(tc.name, func(t *testing.T) {
				args, err := buildContainerRunArgsForOS(RuntimeDocker, baseSpec(tc.policy), "", []string{"true"}, "linux")
				if err != nil {
					t.Fatalf("buildContainerRunArgsForOS(%+v): %v", tc.policy, err)
				}
				hasNetworkNone := slices.Contains(args, "--network=none")
				if hasNetworkNone != tc.wantNetworkNone {
					t.Errorf("has --network=none = %v, want %v (args=%v)", hasNetworkNone, tc.wantNetworkNone, args)
				}
			})
		}
	})
}
