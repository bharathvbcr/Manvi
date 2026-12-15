package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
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

	// Verify git admin paths are overlaid read-only.
	wantHooksRO := filepath.Join(ws, ".git", "hooks") + ":/workspace/.git/hooks:ro"
	wantConfigRO := filepath.Join(ws, ".git", "config") + ":/workspace/.git/config:ro"
	if !slices.Contains(args, wantHooksRO) {
		t.Errorf("missing read-only hooks overlay %q in %v", wantHooksRO, args)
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
	t.Cleanup(func() { containerExecRunner = oldRunner })
	containerExecRunner = func(_ context.Context, binary string, args []string) (string, string, error) {
		if binary == "docker" {
			return "27.0.0", "", nil
		}
		return "", "not found", errors.New("not found")
	}

	ws := t.TempDir()
	wrapped, err := WrapContainerCommand(context.Background(), ContainerSpec{
		WorktreeRoot: ws,
		Runtime:      RuntimeDocker,
		Image:        "alpine:3.20",
		Egress:       EgressPolicy{Mode: EgressAllowlist, AllowedDomains: []string{"api.github.com"}, DenyRawIPs: true, EnforcedByProxy: true},
		ProxyAddr:    "127.0.0.1:41234",
		Env:          []string{"MY_SECRET=do-not-leak-on-argv", "SSH_AUTH_SOCK=/tmp/ssh.sock", "DOCKER_HOST=unix:///var/run/docker.sock"},
	}, []string{"sh", "-c", "echo ok"})
	if err != nil {
		t.Fatalf("WrapContainerCommand: %v", err)
	}

	joined := strings.Join(wrapped.Argv, " ")
	if strings.Contains(joined, "do-not-leak-on-argv") {
		t.Fatalf("secret leaked onto container CLI argv: %v", wrapped.Argv)
	}
	if strings.Contains(joined, "127.0.0.1:41234") || strings.Contains(joined, "host.docker.internal:41234") {
		t.Fatalf("proxy URL leaked onto container CLI argv: %v", wrapped.Argv)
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
	if !strings.Contains(content, "HTTPS_PROXY=http://host.docker.internal:41234") {
		t.Errorf("ephemeral env-file missing container proxy URL: %q", content)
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
	if strings.Contains(roProfile, "(subpath \""+ws+"\")") {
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
	if !strings.Contains(rwProfile, ws) || !strings.Contains(rwProfile, extra) {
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
