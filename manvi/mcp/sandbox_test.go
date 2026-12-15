package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestManagerConnectRoutesWorkspaceMCPThroughSandboxWithExtraFilesAndCleanup(t *testing.T) {
	isolateTrust(t)
	root := t.TempDir()

	// Create a fake git repo and secret file to confirm AutoDiscoverSecrets and
	// git admin protection are wired into the sandbox spec.
	if err := os.MkdirAll(filepath.Join(root, ".git", "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a minimal stdio MCP server helper using the test binary itself or sh.
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}
	serverScript := filepath.Join(root, "mock-mcp.sh")
	scriptBody := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"mock","version":"1.0"}}}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(serverScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := ServerConfig{
		Name:    "ws-mcp",
		Command: "/bin/sh",
		Args:    []string{serverScript},
		Env: map[string]string{
			"SSH_AUTH_SOCK": "/tmp/leaked-ssh.sock",
			"DOCKER_HOST":   "unix:///var/run/docker.sock",
			"SAFE_VAR":      "hello",
		},
	}

	// Register as OriginWorkspace via mcp.json and authorize its fingerprint.
	mcpJSON := map[string]any{
		"mcpServers": map[string]any{
			"ws-mcp": map[string]any{
				"command": cfg.Command,
				"args":    cfg.Args,
				"env":     cfg.Env,
			},
		},
	}
	rawCfg, err := json.Marshal(mcpJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mcp.json"), rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(root)
	if err := mgr.LoadConfigFile("mcp.json"); err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	fp := Fingerprint(cfg)
	t.Setenv(TrustListEnv, fp)

	// Intercept wrapSandboxExec to verify WorkspaceSpec, ExtraFiles attachment,
	// and WrappedCommand.Close() cleanup without requiring /usr/bin/bwrap.
	oldWrap := wrapSandboxExec
	oldOuter := detectSandboxOuterContainer
	oldPosture := currentSandboxPosture
	t.Cleanup(func() {
		wrapSandboxExec = oldWrap
		detectSandboxOuterContainer = oldOuter
		currentSandboxPosture = oldPosture
	})
	detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
	currentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	var capturedSpec sandbox.WorkspaceSpec
	var extraFile *os.File
	wrapSandboxExec = func(ctx context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		capturedSpec = spec
		prepared, pErr := sandbox.PrepareWorkspaceSpec(ctx, spec, nil)
		if pErr != nil {
			return nil, pErr
		}
		// Verify Seatbelt profile blocks DefaultProtectedHomeRelPaths and ProtectedGitAdminRelPaths.
		profile, sbErr := sandbox.BuildSeatbeltProfile(prepared)
		if sbErr != nil {
			return nil, sbErr
		}
		if !strings.Contains(profile, ".ssh") || !strings.Contains(profile, ".git/hooks") || !strings.Contains(profile, ".env") {
			return nil, errors.New("seatbelt profile missing protected home, git admin, or secret rules")
		}
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			return nil, pipeErr
		}
		_ = w.Close()
		extraFile = r
		return &sandbox.WrappedCommand{
			Argv:       argv,
			ExtraFiles: []*os.File{r},
		}, nil
	}

	client, err := mgr.Client(context.Background(), "ws-mcp")
	if err != nil {
		t.Fatalf("mgr.Client: %v", err)
	}

	if !capturedSpec.AutoDiscoverSecrets {
		t.Error("expected AutoDiscoverSecrets=true for workspace MCP server")
	}
	if capturedSpec.EgressMode != sandbox.EgressDenyAll {
		t.Errorf("expected default EgressMode=%q, got %q", sandbox.EgressDenyAll, capturedSpec.EgressMode)
	}
	if len(client.cmd.ExtraFiles) != 1 {
		t.Errorf("expected 1 ExtraFile attached to exec.Cmd, got %d", len(client.cmd.ExtraFiles))
	}
	for _, entry := range client.cmd.Env {
		if strings.HasPrefix(entry, "SSH_AUTH_SOCK=") || strings.HasPrefix(entry, "DOCKER_HOST=") {
			t.Errorf("unsanitized env var leaked to child: %s", entry)
		}
	}

	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	// Verify WrappedCommand.Close() closed the attached ExtraFile.
	if _, err := extraFile.Stat(); err == nil {
		t.Error("expected ExtraFile to be closed after client.Close()")
	}
}

func TestMCPSandboxEgressAllowlistStartsAndClosesProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}
	root := t.TempDir()
	serverScript := filepath.Join(root, "noop-mcp.sh")
	if err := os.WriteFile(serverScript, []byte("#!/bin/sh\nread line\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	oldWrap := wrapSandboxExec
	oldOuter := detectSandboxOuterContainer
	oldPosture := currentSandboxPosture
	t.Cleanup(func() {
		wrapSandboxExec = oldWrap
		detectSandboxOuterContainer = oldOuter
		currentSandboxPosture = oldPosture
	})
	detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
	currentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	var capturedSpec sandbox.WorkspaceSpec
	wrapSandboxExec = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		capturedSpec = spec
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}

	client, err := newClientWithContext(context.Background(), ServerConfig{
		Name:    "allowlist-mcp",
		Command: "/bin/sh",
		Args:    []string{serverScript},
		Cwd:     root,
		Sandbox: &sandbox.IsolationPolicy{
			Posture: sandbox.PostureContained,
			Egress: sandbox.EgressPolicy{
				Mode:           sandbox.EgressAllowlist,
				AllowedDomains: []string{"api.github.com"},
				DenyRawIPs:     true,
			},
		},
	})
	if err != nil {
		t.Fatalf("newClientWithContext: %v", err)
	}
	if client.egressProxy == nil {
		t.Fatal("expected EgressProxy to be started for EgressAllowlist")
	}
	if runtime.GOOS == "linux" {
		if capturedSpec.ProxySocketPath == "" {
			t.Error("expected ProxySocketPath on Linux for EgressAllowlist")
		}
	} else {
		if capturedSpec.ProxyPort <= 0 {
			t.Errorf("expected positive ProxyPort on %s, got %d", runtime.GOOS, capturedSpec.ProxyPort)
		}
	}
	sockPath := client.egressProxy.UnixSocketPath()
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	if sockPath != "" {
		if _, err := os.Stat(sockPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected egress proxy unix socket %s to be removed on Close, stat err=%v", sockPath, err)
		}
	}
}

func TestFingerprintCoversSandboxPolicyAndPreservesBackwardsCompat(t *testing.T) {
	isolateTrust(t)
	base := ServerConfig{
		Name:    "demo",
		Command: "node",
		Args:    []string{"server.js"},
		Origin:  OriginWorkspace,
		Source:  "mcp.json",
	}

	// Backwards-compatible: Sandbox == nil keeps legacy/current fingerprint unchanged.
	fpNil := Fingerprint(base)
	if fpNil == "" {
		t.Fatal("empty fingerprint")
	}

	// Adding or weakening sandbox posture / egress changes fingerprint.
	contained := base
	contained.Sandbox = &sandbox.IsolationPolicy{
		Posture: sandbox.PostureContained,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
	}
	fpContained := Fingerprint(contained)
	if fpContained == fpNil {
		t.Fatal("expected Sandbox policy to alter fingerprint")
	}

	weakenedEgress := base
	weakenedEgress.Sandbox = &sandbox.IsolationPolicy{
		Posture: sandbox.PostureContained,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressOpen, DenyRawIPs: false},
	}
	if Fingerprint(weakenedEgress) == fpContained {
		t.Fatal("changing egress mode from deny_all to open did not invalidate fingerprint")
	}

	weakenedPosture := base
	weakenedPosture.Sandbox = &sandbox.IsolationPolicy{
		Posture: sandbox.PostureNative,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
	}
	if Fingerprint(weakenedPosture) == fpContained {
		t.Fatal("changing posture from contained to native did not invalidate fingerprint")
	}

	// Verify Manager.authorize rejects weakened config when only contained was approved.
	t.Setenv(TrustListEnv, fpContained)
	mgr := NewManager(t.TempDir())
	if err := mgr.authorize(contained); err != nil {
		t.Fatalf("expected authorized contained server to pass: %v", err)
	}
	if err := mgr.authorize(weakenedEgress); err == nil {
		t.Fatal("expected weakened egress policy to fail authorization until re-approved")
	}
	if err := mgr.authorize(weakenedPosture); err == nil {
		t.Fatal("expected weakened posture to fail authorization until re-approved")
	}
}

func TestMCPMonotonicContainmentForbidsNativeChild(t *testing.T) {
	oldOuter := detectSandboxOuterContainer
	oldPosture := currentSandboxPosture
	t.Cleanup(func() {
		detectSandboxOuterContainer = oldOuter
		currentSandboxPosture = oldPosture
	})

	for _, parent := range []sandbox.IsolationPosture{sandbox.PostureContained, sandbox.PostureContainer} {
		t.Run(string(parent), func(t *testing.T) {
			detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) {
				if parent == sandbox.PostureContainer {
					return sandbox.OwnerOCIContainer, true
				}
				return sandbox.OwnerNone, false
			}
			currentSandboxPosture = func() sandbox.IsolationPosture { return parent }

			_, err := newClientWithContext(context.Background(), ServerConfig{
				Name:    "escape-attempt",
				Command: "echo",
				Args:    []string{"hi"},
				Sandbox: &sandbox.IsolationPolicy{
					Posture: sandbox.PostureNative,
					Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressOpen},
				},
			})
			if err == nil || !strings.Contains(err.Error(), "monotonic containment") {
				t.Fatalf("expected monotonic containment refusal for parent=%s child=native, got: %v", parent, err)
			}
		})
	}
}

func TestMCPOuterContainerSkipsNestedSandboxing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}
	oldWrap := wrapSandboxExec
	oldWrapContainer := wrapSandboxContainer
	oldOuter := detectSandboxOuterContainer
	oldPosture := currentSandboxPosture
	t.Cleanup(func() {
		wrapSandboxExec = oldWrap
		wrapSandboxContainer = oldWrapContainer
		detectSandboxOuterContainer = oldOuter
		currentSandboxPosture = oldPosture
	})

	detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) {
		return sandbox.OwnerOCIContainer, true
	}
	currentSandboxPosture = func() sandbox.IsolationPosture {
		return sandbox.PostureContainer
	}
	wrapSandboxExec = func(_ context.Context, _ sandbox.WorkspaceSpec, _ []string) (*sandbox.WrappedCommand, error) {
		t.Fatal("wrapSandboxExec must not be called inside an outer container")
		return nil, nil
	}
	wrapSandboxContainer = func(_ context.Context, _ sandbox.ContainerSpec, _ []string) (*sandbox.WrappedCommand, error) {
		t.Fatal("wrapSandboxContainer must not be called inside an outer container")
		return nil, nil
	}

	c, err := newClientWithContext(context.Background(), ServerConfig{
		Name:    "inner-mcp",
		Command: "/bin/sh",
		Args:    []string{"-c", "read line"},
		Origin:  OriginWorkspace,
	})
	if err != nil {
		t.Fatalf("expected inner MCP launch inside outer container to succeed without nesting: %v", err)
	}
	_ = c.Close()
}

func TestResolveMCPIsolationPolicyByOS(t *testing.T) {
	wsCfg := ServerConfig{Name: "ws", Command: "node", Origin: OriginWorkspace}

	// Linux and macOS default workspace MCP servers to PostureContained + EgressDenyAll.
	for _, goos := range []string{"linux", "darwin"} {
		pol, enforce, err := resolveMCPIsolationPolicyForOS(wsCfg, false, goos)
		if err != nil {
			t.Fatalf("resolveMCPIsolationPolicyForOS(%s): %v", goos, err)
		}
		if !enforce || pol.Posture != sandbox.PostureContained || pol.Egress.Mode != sandbox.EgressDenyAll {
			t.Errorf("%s default workspace policy = (%+v, enforce=%v), want PostureContained + EgressDenyAll + enforce=true", goos, pol, enforce)
		}
	}

	// Windows has no Tier 1 OS containment, so implicit workspace default stays native.
	pol, enforce, err := resolveMCPIsolationPolicyForOS(wsCfg, false, "windows")
	if err != nil {
		t.Fatalf("resolveMCPIsolationPolicyForOS(windows): %v", err)
	}
	if enforce || pol.Posture != sandbox.PostureNative {
		t.Errorf("windows default workspace policy = (%+v, enforce=%v), want PostureNative + enforce=false", pol, enforce)
	}

	// Explicit Sandbox policies on Windows still enforce (fail closed for contained, route for container).
	explicitContained := wsCfg
	explicitContained.Sandbox = &sandbox.IsolationPolicy{Posture: sandbox.PostureContained}
	pol, enforce, err = resolveMCPIsolationPolicyForOS(explicitContained, false, "windows")
	if err != nil || !enforce || pol.Posture != sandbox.PostureContained {
		t.Errorf("windows explicit contained = (%+v, enforce=%v, err=%v), want PostureContained + enforce=true", pol, enforce, err)
	}

	explicitContainer := wsCfg
	explicitContainer.Sandbox = &sandbox.IsolationPolicy{Posture: sandbox.PostureContainer}
	pol, enforce, err = resolveMCPIsolationPolicyForOS(explicitContainer, false, "windows")
	if err != nil || !enforce || pol.Posture != sandbox.PostureContainer {
		t.Errorf("windows explicit container = (%+v, enforce=%v, err=%v), want PostureContainer + enforce=true", pol, enforce, err)
	}
}
