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

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestManagerConnectRoutesWorkspaceMCPThroughSandboxWithExtraFilesAndCleanup(t *testing.T) {
	isolateTrust(t)
	root := t.TempDir()

	// Create a fake git repo and secret file to confirm SecretDiscoveryMerge and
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
	if err := execfiletest.WriteFile(serverScript, []byte(scriptBody)); err != nil {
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
		// Containment is opt-in: the declaration asks for it.
		Sandbox: &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{Posture: sandbox.PostureContained}},
	}

	// Register as OriginWorkspace via mcp.json and authorize its fingerprint.
	mcpJSON := map[string]any{
		"mcpServers": map[string]any{
			"ws-mcp": map[string]any{
				"command": cfg.Command,
				"args":    cfg.Args,
				"env":     cfg.Env,
				"sandbox": map[string]any{"posture": "contained"},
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

	if capturedSpec.SecretDiscoveryMode != sandbox.SecretDiscoveryMerge {
		t.Errorf("expected SecretDiscoveryMode=%q for workspace MCP server, got %q", sandbox.SecretDiscoveryMerge, capturedSpec.SecretDiscoveryMode)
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
	if err := execfiletest.WriteFile(serverScript, []byte("#!/bin/sh\nread line\n")); err != nil {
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
		Sandbox: &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
			Posture: sandbox.PostureContained,
			Egress: sandbox.EgressPolicy{
				Mode:           sandbox.EgressAllowlist,
				AllowedDomains: []string{"api.github.com"},
				DenyRawIPs:     true,
			},
		}},
	})
	if err != nil {
		t.Fatalf("newClientWithContext: %v", err)
	}
	if client.egressProxy == nil {
		t.Fatal("expected EgressProxy to be started for EgressAllowlist")
	}
	if capturedSpec.ProxyPort <= 0 {
		t.Errorf("expected positive ProxyPort on %s, got %d", runtime.GOOS, capturedSpec.ProxyPort)
	}
	wantProxyURL := client.egressProxy.URL()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		wantEntry := key + "=" + wantProxyURL
		found := false
		for _, entry := range client.cmd.Env {
			if entry == wantEntry {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected %q in MCP child env on %s", wantEntry, runtime.GOOS)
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
	contained.Sandbox = &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
		Posture: sandbox.PostureContained,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
	}}
	fpContained := Fingerprint(contained)
	if fpContained == fpNil {
		t.Fatal("expected Sandbox policy to alter fingerprint")
	}

	weakenedEgress := base
	weakenedEgress.Sandbox = &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
		Posture: sandbox.PostureContained,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressOpen, DenyRawIPs: false},
	}}
	if Fingerprint(weakenedEgress) == fpContained {
		t.Fatal("changing egress mode from deny_all to open did not invalidate fingerprint")
	}

	weakenedPosture := base
	weakenedPosture.Sandbox = &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
		Posture: sandbox.PostureNative,
		Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
	}}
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
		t.Run(string(parent)+"/explicit-native", func(t *testing.T) {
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
				Sandbox: &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
					Posture: sandbox.PostureNative,
					Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressOpen},
				}},
			})
			if err == nil || !strings.Contains(err.Error(), "monotonic containment") {
				t.Fatalf("expected monotonic containment refusal for parent=%s child=native, got: %v", parent, err)
			}
		})

		t.Run(string(parent)+"/nil-sandbox", func(t *testing.T) {
			detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) {
				if parent == sandbox.PostureContainer {
					return sandbox.OwnerOCIContainer, true
				}
				return sandbox.OwnerNone, false
			}
			currentSandboxPosture = func() sandbox.IsolationPosture { return parent }

			_, err := newClientWithContext(context.Background(), ServerConfig{
				Name:    "uncontained-nil",
				Command: "/nonexistent-binary-for-monotonic-check",
				Sandbox: nil,
			})
			if err == nil || !strings.Contains(err.Error(), "monotonic containment") {
				t.Fatalf("expected monotonic containment refusal for parent=%s Sandbox=nil, got: %v", parent, err)
			}
			if strings.Contains(err.Error(), "fork/exec") {
				t.Fatalf("nil-sandbox launch bypassed monotonic check and reached fork/exec: %v", err)
			}
		})
	}
}

// Probe PA-01 regression: WAYLODE_ISOLATION_POSTURE=contained (and container)
// with Sandbox: nil must return a monotonic containment refusal via the real
// sandbox.CurrentIsolationPosture() rather than reaching fork/exec.
func TestMCPMonotonicContainmentNilSandboxPA01(t *testing.T) {
	for _, posture := range []string{string(sandbox.PostureContained), string(sandbox.PostureContainer)} {
		t.Run(posture, func(t *testing.T) {
			t.Setenv("WAYLODE_ISOLATION_POSTURE", posture)
			_, err := newClientWithContext(context.Background(), ServerConfig{
				Name:    "uncontained-nil",
				Command: "/nonexistent-binary-for-monotonic-check",
				Sandbox: nil,
			})
			if err == nil || !strings.Contains(err.Error(), "monotonic containment") {
				t.Fatalf("PA-01: expected monotonic containment refusal for WAYLODE_ISOLATION_POSTURE=%s with Sandbox=nil, got: %v", posture, err)
			}
			if strings.Contains(err.Error(), "fork/exec") {
				t.Fatalf("PA-01: reached fork/exec instead of monotonic containment refusal: %v", err)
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
		// No posture named: inside an outer container it defaults to container,
		// which that boundary already provides.
		Sandbox: &SandboxConfig{},
	})
	if err != nil {
		t.Fatalf("expected inner MCP launch inside outer container to succeed without nesting: %v", err)
	}
	_ = c.Close()
}

// Containment is opt-in on a native host: a declaration with no sandbox block
// launches unwrapped for every origin without probing for an outer container,
// while still enforcing monotonic containment and sanitizing daemon-control /
// socket-forwarding environment variables.
func TestNilSandboxLaunchesAsBeforeForEveryOrigin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}
	oldWrap, oldWrapC := wrapSandboxExec, wrapSandboxContainer
	oldOuter, oldPosture := detectSandboxOuterContainer, currentSandboxPosture
	t.Cleanup(func() {
		wrapSandboxExec, wrapSandboxContainer = oldWrap, oldWrapC
		detectSandboxOuterContainer, currentSandboxPosture = oldOuter, oldPosture
	})
	wrapSandboxExec = func(context.Context, sandbox.WorkspaceSpec, []string) (*sandbox.WrappedCommand, error) {
		t.Error("a declaration with no sandbox block was wrapped in the OS sandbox")
		return nil, errors.New("unexpected")
	}
	wrapSandboxContainer = func(context.Context, sandbox.ContainerSpec, []string) (*sandbox.WrappedCommand, error) {
		t.Error("a declaration with no sandbox block was wrapped in a container")
		return nil, errors.New("unexpected")
	}
	detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) {
		t.Error("a declaration with no sandbox block probed for an outer container")
		return sandbox.OwnerNone, false
	}
	currentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	for _, origin := range []Origin{OriginWorkspace, OriginProgram} {
		t.Run(string(origin), func(t *testing.T) {
			root := t.TempDir()
			cfg := ServerConfig{
				Name:    "plain",
				Command: "/bin/sh",
				Args:    []string{"-c", "read line"},
				Cwd:     root,
				Env: map[string]string{
					"SSH_AUTH_SOCK": "/tmp/declared.sock",
					"DOCKER_HOST":   "unix:///var/run/docker.sock",
					"SAFE_VAR":      "1",
				},
				Origin: origin,
			}
			c, err := newClientWithContext(context.Background(), cfg)
			if err != nil {
				t.Fatalf("launch: %v", err)
			}
			defer func() { _ = c.Close() }()
			if c.wrapped != nil || c.egressProxy != nil {
				t.Fatal("a declaration with no sandbox block carries sandbox state")
			}
			if c.cmd.Args[0] != "/bin/sh" || len(c.cmd.ExtraFiles) != 0 {
				t.Fatalf("argv %v / extra files %d, want the declared command unwrapped", c.cmd.Args, len(c.cmd.ExtraFiles))
			}
			want := sandbox.SanitizedSandboxEnv(buildEnv(cfg, root))
			if strings.Join(c.cmd.Env, "\n") != strings.Join(want, "\n") {
				t.Fatalf("environment differs from SanitizedSandboxEnv(buildEnv):\n got %v\nwant %v", c.cmd.Env, want)
			}
			for _, entry := range c.cmd.Env {
				if strings.HasPrefix(entry, "SSH_AUTH_SOCK=") || strings.HasPrefix(entry, "DOCKER_HOST=") {
					t.Errorf("unsanitized env var leaked on nil-sandbox path: %s", entry)
				}
			}
		})
	}
}

// A workspace declaration may not use its sandbox block to grant itself more
// than the tree may: injected credentials, a devcontainer, break-glass, or a
// writable root outside the repository (including through a symbolic link).
func TestWorkspaceSandboxMayNotWidenAccess(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "cache"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	pol := func(mut func(*sandbox.IsolationPolicy)) *SandboxConfig {
		p := sandbox.IsolationPolicy{Posture: sandbox.PostureContained}
		mut(&p)
		return &SandboxConfig{IsolationPolicy: p}
	}
	refused := map[string]*SandboxConfig{
		"inject_credential_origins": pol(func(p *sandbox.IsolationPolicy) {
			p.Egress.InjectCredentialOrigins = []string{"https://api.github.com"}
		}),
		"allow_devcontainer":       pol(func(p *sandbox.IsolationPolicy) { p.AllowDevcontainer = true }),
		"break_glass_devcontainer": pol(func(p *sandbox.IsolationPolicy) { p.BreakGlassDevcontainer = true }),
		"writable_roots":           pol(func(p *sandbox.IsolationPolicy) { p.WritableRoots = []string{outside} }),
		"writable_roots.":          pol(func(p *sandbox.IsolationPolicy) { p.WritableRoots = []string{"../x"} }),
		"writable_roots ":          pol(func(p *sandbox.IsolationPolicy) { p.WritableRoots = []string{"escape"} }),
	}
	for field, sb := range refused {
		m := NewManager(root)
		err := m.register(ServerConfig{Name: "s", Command: "x", Sandbox: sb}, OriginWorkspace, "mcp.json")
		if err == nil {
			t.Errorf("a workspace declaration setting %s was accepted", field)
			continue
		}
		if want := strings.TrimRight(field, ". "); !strings.Contains(err.Error(), want) {
			t.Errorf("refusal for %s does not name it: %v", field, err)
		}
		if err := NewManager(root).RegisterServer(ServerConfig{Name: "s", Command: "x", Sandbox: sb}); err != nil {
			t.Errorf("a program declaration setting %s was refused: %v", field, err)
		}
	}
	m := NewManager(root)
	inside := pol(func(p *sandbox.IsolationPolicy) { p.WritableRoots = []string{"cache", filepath.Join(root, "cache")} })
	if err := m.register(ServerConfig{Name: "ok", Command: "x", Sandbox: inside}, OriginWorkspace, "mcp.json"); err != nil {
		t.Fatalf("writable roots inside the repository were refused: %v", err)
	}
}

// The authorization refusal shows the containment being approved, not only the
// command: posture, egress mode, allowed domains and writable roots.
func TestAuthorizationRefusalPrintsRequestedSandbox(t *testing.T) {
	isolateTrust(t)
	root := t.TempDir()
	m := NewManager(root)
	sb := &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
		Posture:       sandbox.PostureContained,
		Egress:        sandbox.EgressPolicy{Mode: sandbox.EgressAllowlist, AllowedDomains: []string{"api.example.com"}},
		WritableRoots: []string{"build-cache"},
	}}
	if err := m.register(ServerConfig{Name: "s", Command: "x", Sandbox: sb}, OriginWorkspace, "mcp.json"); err != nil {
		t.Fatal(err)
	}
	err := m.authorize(mustConfig(t, m, "s"))
	if err == nil {
		t.Fatal("an unauthorized workspace declaration was authorized")
	}
	for _, want := range []string{"posture contained", "egress allowlist", "api.example.com", "build-cache"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not show %q: %v", want, err)
		}
	}
	if err := m.register(ServerConfig{Name: "bare", Command: "x"}, OriginWorkspace, "mcp.json"); err != nil {
		t.Fatal(err)
	}
	if err := m.authorize(mustConfig(t, m, "bare")); err == nil || !strings.Contains(err.Error(), "uncontained") {
		t.Errorf("refusal for a declaration with no sandbox block does not say it runs uncontained: %v", err)
	}
}

func TestMCPSandboxContainerAllowlistPassesProxySocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}
	oldWrapC := wrapSandboxContainer
	oldOuter := detectSandboxOuterContainer
	oldPosture := currentSandboxPosture
	t.Cleanup(func() {
		wrapSandboxContainer = oldWrapC
		detectSandboxOuterContainer = oldOuter
		currentSandboxPosture = oldPosture
	})

	detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
	currentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	var captured sandbox.ContainerSpec
	wrapSandboxContainer = func(_ context.Context, spec sandbox.ContainerSpec, argv []string) (*sandbox.WrappedCommand, error) {
		captured = spec
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}

	c, err := newClientWithContext(context.Background(), ServerConfig{
		Name:    "container-mcp",
		Command: "/bin/sh",
		Args:    []string{"-c", "read line"},
		Cwd:     t.TempDir(),
		Origin:  OriginProgram,
		Sandbox: &SandboxConfig{
			Image: "alpine:3.20",
			IsolationPolicy: sandbox.IsolationPolicy{
				Posture: sandbox.PostureContainer,
				Runtime: sandbox.RuntimeDocker,
				Egress: sandbox.EgressPolicy{
					Mode:           sandbox.EgressAllowlist,
					AllowedDomains: []string{"api.github.com"},
					DenyRawIPs:     true,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("newClientWithContext(container allowlist): %v", err)
	}
	defer func() { _ = c.Close() }()

	if captured.ProxySocketPath == "" {
		t.Fatal("expected ProxySocketPath to be passed to WrapContainerCommand for container EgressAllowlist")
	}
	if !captured.Egress.EnforcedByProxy {
		t.Fatal("expected Egress.EnforcedByProxy to be true")
	}
	if captured.SecretDiscoveryMode != sandbox.SecretDiscoveryMerge {
		t.Fatalf("expected SecretDiscoveryMode=%q for MCP PostureContainer, got %q", sandbox.SecretDiscoveryMerge, captured.SecretDiscoveryMode)
	}
}

func TestMCPSandboxForwardsDenyReadAndDenyWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}
	oldWrap := wrapSandboxExec
	oldWrapC := wrapSandboxContainer
	oldOuter := detectSandboxOuterContainer
	oldPosture := currentSandboxPosture
	t.Cleanup(func() {
		wrapSandboxExec = oldWrap
		wrapSandboxContainer = oldWrapC
		detectSandboxOuterContainer = oldOuter
		currentSandboxPosture = oldPosture
	})

	detectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
	currentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	wantDenyRead := []string{"secrets/token.txt", "private-dir"}
	wantDenyWrite := []string{"config/prod.yaml", "locked-dir"}

	t.Run("contained-workspace-spec", func(t *testing.T) {
		var captured sandbox.WorkspaceSpec
		wrapSandboxExec = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
			captured = spec
			return &sandbox.WrappedCommand{Argv: argv}, nil
		}

		c, err := newClientWithContext(context.Background(), ServerConfig{
			Name:    "ws-deny-mcp",
			Command: "/bin/sh",
			Args:    []string{"-c", "read line"},
			Cwd:     t.TempDir(),
			Origin:  OriginProgram,
			Sandbox: &SandboxConfig{
				IsolationPolicy: sandbox.IsolationPolicy{
					Posture:   sandbox.PostureContained,
					DenyRead:  wantDenyRead,
					DenyWrite: wantDenyWrite,
				},
			},
		})
		if err != nil {
			t.Fatalf("newClientWithContext(contained): %v", err)
		}
		defer func() { _ = c.Close() }()

		if strings.Join(captured.DenyRead, ",") != strings.Join(wantDenyRead, ",") {
			t.Errorf("WorkspaceSpec.DenyRead = %v, want %v", captured.DenyRead, wantDenyRead)
		}
		if strings.Join(captured.DenyWrite, ",") != strings.Join(wantDenyWrite, ",") {
			t.Errorf("WorkspaceSpec.DenyWrite = %v, want %v", captured.DenyWrite, wantDenyWrite)
		}
	})

	t.Run("container-spec", func(t *testing.T) {
		var captured sandbox.ContainerSpec
		wrapSandboxContainer = func(_ context.Context, spec sandbox.ContainerSpec, argv []string) (*sandbox.WrappedCommand, error) {
			captured = spec
			return &sandbox.WrappedCommand{Argv: argv}, nil
		}

		c, err := newClientWithContext(context.Background(), ServerConfig{
			Name:    "container-deny-mcp",
			Command: "/bin/sh",
			Args:    []string{"-c", "read line"},
			Cwd:     t.TempDir(),
			Origin:  OriginProgram,
			Sandbox: &SandboxConfig{
				Image: "alpine:3.20",
				IsolationPolicy: sandbox.IsolationPolicy{
					Posture:   sandbox.PostureContainer,
					Runtime:   sandbox.RuntimeDocker,
					DenyRead:  wantDenyRead,
					DenyWrite: wantDenyWrite,
				},
			},
		})
		if err != nil {
			t.Fatalf("newClientWithContext(container): %v", err)
		}
		defer func() { _ = c.Close() }()

		if strings.Join(captured.DenyRead, ",") != strings.Join(wantDenyRead, ",") {
			t.Errorf("ContainerSpec.DenyRead = %v, want %v", captured.DenyRead, wantDenyRead)
		}
		if strings.Join(captured.DenyWrite, ",") != strings.Join(wantDenyWrite, ",") {
			t.Errorf("ContainerSpec.DenyWrite = %v, want %v", captured.DenyWrite, wantDenyWrite)
		}
	})
}
