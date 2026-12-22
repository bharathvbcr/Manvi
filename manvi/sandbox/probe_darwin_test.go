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
	p := filepath.Join(t.TempDir(), "sandbox-exec-stub")
	if err := execfiletest.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n")); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbeLauncherDarwinFailsWhenExecutableExitsNonZero(t *testing.T) {
	stub := writeProbeScript(t, `echo "sandbox-exec: sandbox_apply: Operation not permitted" >&2; exit 1`)
	saved := seatbeltLookup
	t.Cleanup(func() { seatbeltLookup = saved })
	seatbeltLookup = func() (string, error) { return stub, nil }

	err := ProbeLauncher(t.Context())
	if err == nil {
		t.Fatal("ProbeLauncher succeeded for executable launcher that exited non-zero; want error")
	}
	if !strings.Contains(err.Error(), "sandbox_apply: Operation not permitted") {
		t.Fatalf("ProbeLauncher error = %q; want stderr detail", err)
	}
}

func TestProbeLauncherDarwinPassesFixedArgsOnSuccess(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	stub := writeProbeScript(t, `printf '%s\n' "$@" > "`+argsFile+`"; exit 0`)
	saved := seatbeltLookup
	t.Cleanup(func() { seatbeltLookup = saved })
	seatbeltLookup = func() (string, error) { return stub, nil }

	if err := ProbeLauncher(t.Context()); err != nil {
		t.Fatalf("ProbeLauncher failed for succeeding stub: %v", err)
	}
	got, err := os.ReadFile(argsFile) // #nosec G304 -- test-created temp file
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"-p", "(version 1)(allow default)", "true"}, "\n") + "\n"
	if string(got) != want {
		t.Fatalf("ProbeLauncher args =\n%q\nwant:\n%q", string(got), want)
	}
}

func TestProbeLauncherDarwinHonorsContextTimeout(t *testing.T) {
	stub := writeProbeScript(t, `sleep 10`)
	saved := seatbeltLookup
	t.Cleanup(func() { seatbeltLookup = saved })
	seatbeltLookup = func() (string, error) { return stub, nil }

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

func TestProbeLauncherDarwinPropagatesLookupFailure(t *testing.T) {
	wantErr := errors.New("sandbox: /usr/bin/sandbox-exec is missing")
	saved := seatbeltLookup
	t.Cleanup(func() { seatbeltLookup = saved })
	seatbeltLookup = func() (string, error) { return "", wantErr }

	err := ProbeLauncher(t.Context())
	if !errors.Is(err, wantErr) {
		t.Fatalf("ProbeLauncher error = %v; want %v", err, wantErr)
	}
}
