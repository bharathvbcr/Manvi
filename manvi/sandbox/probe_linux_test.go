package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func writeProbeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bwrap-stub")
	if err := execfiletest.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n")); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbeLauncherLinuxFailsWhenExecutableExitsNonZero(t *testing.T) {
	stub := writeProbeScript(t, `echo "bwrap: setting up uid map: Permission denied" >&2; exit 1`)
	saved := bwrapLookup
	t.Cleanup(func() { bwrapLookup = saved })
	bwrapLookup = func() (string, error) { return stub, nil }

	err := ProbeLauncher(t.Context())
	if err == nil {
		t.Fatal("ProbeLauncher succeeded for executable launcher that exited non-zero; want error")
	}
	if !strings.Contains(err.Error(), "setting up uid map: Permission denied") {
		t.Fatalf("ProbeLauncher error = %q; want stderr detail", err)
	}
}

func TestProbeLauncherLinuxPassesFixedArgsOnSuccess(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	stub := writeProbeScript(t, `printf '%s\n' "$@" > "`+argsFile+`"; exit 0`)
	saved := bwrapLookup
	t.Cleanup(func() { bwrapLookup = saved })
	bwrapLookup = func() (string, error) { return stub, nil }

	if err := ProbeLauncher(t.Context()); err != nil {
		t.Fatalf("ProbeLauncher failed for succeeding stub: %v", err)
	}
	got, err := os.ReadFile(argsFile) // #nosec G304 -- test-created temp file
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true"}, "\n") + "\n"
	if string(got) != want {
		t.Fatalf("ProbeLauncher args =\n%q\nwant:\n%q", string(got), want)
	}
}

func TestProbeLauncherLinuxHonorsContextTimeout(t *testing.T) {
	stub := writeProbeScript(t, `sleep 10`)
	saved := bwrapLookup
	t.Cleanup(func() { bwrapLookup = saved })
	bwrapLookup = func() (string, error) { return stub, nil }

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := ProbeLauncher(ctx)
	if err == nil {
		t.Fatal("ProbeLauncher succeeded despite context timeout; want error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("ProbeLauncher took %v; did not honor 50ms context timeout", time.Since(start))
	}
}

func TestProbeLauncherLinuxPropagatesLookupFailure(t *testing.T) {
	wantErr := errors.New("sandbox: /usr/bin/bwrap is missing")
	saved := bwrapLookup
	t.Cleanup(func() { bwrapLookup = saved })
	bwrapLookup = func() (string, error) { return "", wantErr }

	err := ProbeLauncher(t.Context())
	if !errors.Is(err, wantErr) {
		t.Fatalf("ProbeLauncher error = %v; want %v", err, wantErr)
	}
}

func TestProbeAllowlistTransportLinuxPropagatesLookupFailure(t *testing.T) {
	wantErr := errors.New("sandbox: /usr/bin/pasta is missing (install the passt package for Linux allowlist egress)")
	saved := pastaLookup
	t.Cleanup(func() { pastaLookup = saved })
	pastaLookup = func() (string, error) { return "", wantErr }

	err := ProbeAllowlistTransport(t.Context())
	if !errors.Is(err, wantErr) {
		t.Fatalf("ProbeAllowlistTransport error = %v; want %v", err, wantErr)
	}
}

func TestProbeAllowlistTransportLinuxFailsWhenExecutableExitsNonZero(t *testing.T) {
	stub := writeProbeScript(t, `echo "pasta: failed to create netns" >&2; exit 1`)
	saved := pastaLookup
	t.Cleanup(func() { pastaLookup = saved })
	pastaLookup = func() (string, error) { return stub, nil }

	err := ProbeAllowlistTransport(t.Context())
	if err == nil {
		t.Fatal("ProbeAllowlistTransport succeeded for stub that exited non-zero; want error")
	}
	if !strings.Contains(err.Error(), "failed to create netns") {
		t.Fatalf("ProbeAllowlistTransport error = %q; want stderr detail", err)
	}
}

func TestProbeAllowlistTransportLinuxPassesFixedArgsOnSuccess(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "pasta-args.txt")
	stub := writeProbeScript(t, `printf '%s\n' "$@" > "`+argsFile+`"; exit 0`)
	saved := pastaLookup
	t.Cleanup(func() { pastaLookup = saved })
	pastaLookup = func() (string, error) { return stub, nil }

	if err := ProbeAllowlistTransport(t.Context()); err != nil {
		t.Fatalf("ProbeAllowlistTransport failed for succeeding stub: %v", err)
	}
	got, err := os.ReadFile(argsFile) // #nosec G304 -- test-created temp file
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(append(buildPastaArgs(0), "--", "true"), "\n") + "\n"
	if string(got) != want {
		t.Fatalf("ProbeAllowlistTransport args =\n%q\nwant:\n%q", string(got), want)
	}
}

func TestProbeAllowlistTransportLinuxHonorsContextTimeout(t *testing.T) {
	stub := writeProbeScript(t, `sleep 10`)
	saved := pastaLookup
	t.Cleanup(func() { pastaLookup = saved })
	pastaLookup = func() (string, error) { return stub, nil }

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := ProbeAllowlistTransport(ctx)
	if err == nil {
		t.Fatal("ProbeAllowlistTransport succeeded despite context timeout; want error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("ProbeAllowlistTransport took %v; did not honor 50ms context timeout", time.Since(start))
	}
}

func TestProbeLauncherForEgressLinuxRequiresPastaOnlyForAllowlist(t *testing.T) {
	okStub := writeProbeScript(t, `exit 0`)
	savedBwrap := bwrapLookup
	savedPasta := pastaLookup
	t.Cleanup(func() {
		bwrapLookup = savedBwrap
		pastaLookup = savedPasta
	})
	bwrapLookup = func() (string, error) { return okStub, nil }

	wantPastaErr := errors.New("sandbox: /usr/bin/pasta is missing (install the passt package for Linux allowlist egress)")
	pastaLookup = func() (string, error) { return "", wantPastaErr }

	// EgressDenyAll succeeds when only bwrap is available.
	if err := ProbeLauncherForEgress(t.Context(), EgressDenyAll); err != nil {
		t.Fatalf("ProbeLauncherForEgress(EgressDenyAll) = %v, want nil", err)
	}
	// EgressAllowlist fails closed when pasta is missing.
	if err := ProbeLauncherForEgress(t.Context(), EgressAllowlist); !errors.Is(err, wantPastaErr) {
		t.Fatalf("ProbeLauncherForEgress(EgressAllowlist) = %v, want %v", err, wantPastaErr)
	}
	// EgressAllowlist succeeds when both bwrap and pasta are ready.
	pastaLookup = func() (string, error) { return okStub, nil }
	if err := ProbeLauncherForEgress(t.Context(), EgressAllowlist); err != nil {
		t.Fatalf("ProbeLauncherForEgress(EgressAllowlist, ready) = %v, want nil", err)
	}
}
