package main

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestSandboxSubcommandRegisteredInCLIAndDocs(t *testing.T) {
	if cliCommandHandlers["sandbox"] == nil {
		t.Fatal("sandbox handler is not registered in cliCommandHandlers")
	}
	found := false
	for _, spec := range clidocs.Commands() {
		if spec.Name == "sandbox" {
			found = true
			if spec.Prepare != clidocs.PrepareNever {
				t.Errorf("sandbox PrepareMode = %v, want PrepareNever", spec.Prepare)
			}
			break
		}
	}
	if !found {
		t.Fatal("sandbox is not registered in clidocs.Commands()")
	}
}

func TestParseSandboxCLIArgsRejectsInvalidAndConflictingFlags(t *testing.T) {
	invalidCases := []struct {
		name string
		args []string
	}{
		{"missing command", []string{"--profile", "read-only"}},
		{"posture native refused", []string{"--posture", "native", "--", "echo", "hi"}},
		{"unknown posture", []string{"--posture", "bogus", "--", "echo", "hi"}},
		{"conflicting postures", []string{"--posture", "contained", "--posture", "container", "--", "echo", "hi"}},
		{"unknown profile", []string{"--profile", "admin", "--", "echo", "hi"}},
		{"read-only with writable-root", []string{"--profile", "read-only", "--writable-root", "/tmp", "--", "echo", "hi"}},
		{"conflicting egress modes", []string{"--egress", "deny_all", "--egress", "open", "--", "echo", "hi"}},
		{"allowlist without domains", []string{"--egress", "allowlist", "--", "echo", "hi"}},
		{"deny_all with allow-domain", []string{"--egress", "deny_all", "--allow-domain", "example.com", "--", "echo", "hi"}},
		{"open with allow-domain", []string{"--egress", "open", "--allow-domain", "example.com", "--", "echo", "hi"}},
		{"devcontainer without container posture", []string{"--devcontainer", "--", "echo", "hi"}},
		{"break-glass without devcontainer", []string{"--posture", "container", "--break-glass-devcontainer", "--", "echo", "hi"}},
		{"unknown flag", []string{"--no-such-flag", "--", "echo", "hi"}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseSandboxCLIArgs(tc.args); err == nil {
				t.Errorf("parseSandboxCLIArgs(%v) succeeded, want error", tc.args)
			}
		})
	}
}

func TestSandboxCommandForwardsStdioAndPropagatesExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}

	oldWrap := cliWrapSandboxExec
	oldOuter := cliDetectSandboxOuterContainer
	oldPosture := cliCurrentSandboxPosture
	t.Cleanup(func() {
		cliWrapSandboxExec = oldWrap
		cliDetectSandboxOuterContainer = oldOuter
		cliCurrentSandboxPosture = oldPosture
	})

	cliDetectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
	cliCurrentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	var capturedSpec sandbox.WorkspaceSpec
	cliWrapSandboxExec = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		capturedSpec = spec
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}

	// Transparent stdin -> stdout, stderr, and exit 0.
	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader("hello-mcp\n")
	err := sandboxCommand(context.Background(), stdin, &stdout, &stderr, []string{
		"--profile", "read-only",
		"--workdir", t.TempDir(),
		"--", "/bin/sh", "-c", "read line; printf 'out:%s\n' \"$line\"; printf 'err:%s\n' \"$line\" >&2",
	})
	if err != nil {
		t.Fatalf("sandboxCommand(exit 0): %v", err)
	}
	if !capturedSpec.ReadOnly {
		t.Error("expected ReadOnly=true for --profile read-only")
	}
	if stdout.String() != "out:hello-mcp\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "out:hello-mcp\n")
	}
	if stderr.String() != "err:hello-mcp\n" {
		t.Errorf("stderr = %q, want %q", stderr.String(), "err:hello-mcp\n")
	}

	// Non-zero exit code propagation through answerStatus.
	stdout.Reset()
	stderr.Reset()
	code := answerStatus(&stdout, &stderr, []string{
		"sandbox",
		"--workdir", t.TempDir(),
		"--", "/bin/sh", "-c", "printf 'boom\n' >&2; exit 42",
	})
	if code != 42 {
		t.Fatalf("answerStatus exit code = %d, want 42 (stderr=%q)", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "manvi:") {
		t.Errorf("answerStatus should not emit extra manvi: line for child exit code, got: %q", stderr.String())
	}
}

func TestSandboxCommandContainerAndMonotonicContainment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test helper")
	}

	oldWrapContainer := cliWrapSandboxContainer
	oldOuter := cliDetectSandboxOuterContainer
	oldPosture := cliCurrentSandboxPosture
	t.Cleanup(func() {
		cliWrapSandboxContainer = oldWrapContainer
		cliDetectSandboxOuterContainer = oldOuter
		cliCurrentSandboxPosture = oldPosture
	})

	// Monotonic containment: container parent cannot spawn contained child.
	cliDetectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerOCIContainer, true }
	cliCurrentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureContainer }

	var out, errBuf bytes.Buffer
	err := sandboxCommand(context.Background(), strings.NewReader(""), &out, &errBuf, []string{
		"--posture", "contained",
		"--", "/bin/echo", "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "monotonic containment") {
		t.Fatalf("expected monotonic containment refusal, got: %v", err)
	}

	// Container posture routes through WrapContainerCommand with devcontainer + allowlist.
	cliDetectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
	cliCurrentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

	var capturedCSpec sandbox.ContainerSpec
	cliWrapSandboxContainer = func(_ context.Context, spec sandbox.ContainerSpec, argv []string) (*sandbox.WrappedCommand, error) {
		capturedCSpec = spec
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}

	ws := t.TempDir()
	out.Reset()
	errBuf.Reset()
	err = sandboxCommand(context.Background(), strings.NewReader(""), &out, &errBuf, []string{
		"--posture", "container",
		"--runtime", "docker",
		"--image", "alpine:3.20",
		"--devcontainer",
		"--egress", "allowlist",
		"--allow-domain", "api.github.com",
		"--workdir", ws,
		"--", "/bin/echo", "container-ok",
	})
	if err != nil {
		t.Fatalf("sandboxCommand(container): %v", err)
	}
	if capturedCSpec.Runtime != sandbox.RuntimeDocker || capturedCSpec.Image != "alpine:3.20" || !capturedCSpec.AllowDevcontainer {
		t.Errorf("unexpected ContainerSpec: %+v", capturedCSpec)
	}
	if capturedCSpec.ProxyAddr == "" {
		t.Error("expected ProxyAddr to be set for container allowlist egress")
	}
	if runtime.GOOS != "windows" && capturedCSpec.ProxySocketPath == "" {
		t.Error("expected ProxySocketPath to be set for container allowlist egress on Unix")
	}
	if strings.TrimSpace(out.String()) != "container-ok" {
		t.Errorf("stdout = %q, want container-ok", out.String())
	}

	// Help text works without spawning.
	out.Reset()
	if err := sandboxCommand(context.Background(), os.Stdin, &out, &errBuf, []string{"--help"}); err != nil {
		t.Fatalf("sandboxCommand(--help): %v", err)
	}
	if !strings.Contains(out.String(), "manvi sandbox") {
		t.Errorf("expected help text, got %q", out.String())
	}
}
