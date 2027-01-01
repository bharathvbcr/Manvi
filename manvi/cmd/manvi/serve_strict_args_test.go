package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestServeInlineFlagSyntaxCoreSocketAndHostResources(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "profile.sqlite")
	mgPath := filepath.Join(dir, "mg.sock")
	listenPath := filepath.Join(dir, "serve.sock")
	modA := filepath.Join(dir, "mod-a.json")
	modB := filepath.Join(dir, "mod-b.json")
	ledgerPath := filepath.Join(dir, "nonces.json")
	stateFile := filepath.Join(dir, "host-resource-state.json")

	seed1 := make([]byte, ed25519.SeedSize)
	seed2 := make([]byte, ed25519.SeedSize)
	for i := range seed1 {
		seed1[i] = byte(i + 1)
		seed2[i] = byte(i + 33)
	}
	pub1 := ed25519.NewKeyFromSeed(seed1).Public().(ed25519.PublicKey)
	pub2 := ed25519.NewKeyFromSeed(seed2).Public().(ed25519.PublicKey)

	args := []string{
		"--posture=devcouncil",
		"--workbench-db=" + dbPath,
		"--legacy-workbench-crud",
		"--memguard-socket=" + mgPath,
		"--listen=" + listenPath,
		"--idle-exit=3m",
		"--schedules",
		"--allow-verification-exec",
		"--module=" + modA,
		"--module", modB,
		"--approval-public-key=" + base64.StdEncoding.EncodeToString(pub1),
		"--approval-public-key", hex.EncodeToString(pub2),
		"--approval-nonce-ledger=" + ledgerPath,
		"--host-resource-state-file=" + stateFile,
		"--host-resource-disk-path=" + dir,
		"--host-resource-poll-interval=5s",
		"--host-resource-state-max-age=15s",
		"--host-resource-enter-samples=4",
		"--host-resource-exit-samples=7",
		"--host-resource-pressure-elevated=2",
		"--host-resource-pressure-severe=4",
		"--host-resource-load1-per-cpu-elevated=2.5",
		"--host-resource-mem-avail-elevated-mib=4096",
		"--host-resource-mem-avail-severe-mib=1536",
		"--host-resource-swap-used-elevated-mib=2048",
		"--host-resource-disk-free-elevated-gib=20",
		"--host-resource-disk-free-severe-gib=5",
	}

	opts, help, err := parseServeArgs(args, defaultServeOptions())
	if err != nil || help {
		t.Fatalf("parseServeArgs failed: help=%v err=%v", help, err)
	}
	if opts.posture != serve.PostureDevCouncil {
		t.Errorf("posture = %q, want %q", opts.posture, serve.PostureDevCouncil)
	}
	if opts.workbenchDB != dbPath {
		t.Errorf("workbenchDB = %q, want %q", opts.workbenchDB, dbPath)
	}
	if !opts.legacyWorkbenchCRUD || !opts.schedules || !opts.allowVerificationExec {
		t.Errorf("boolean flags not set: legacy=%v schedules=%v allowVerify=%v",
			opts.legacyWorkbenchCRUD, opts.schedules, opts.allowVerificationExec)
	}
	if opts.memguardSocket != mgPath {
		t.Errorf("memguardSocket = %q, want %q", opts.memguardSocket, mgPath)
	}
	if opts.listenPath != listenPath {
		t.Errorf("listenPath = %q, want %q", opts.listenPath, listenPath)
	}
	if opts.idleExit != 3*time.Minute {
		t.Errorf("idleExit = %v, want 3m", opts.idleExit)
	}
	if !slices.Equal(opts.moduleDeclPaths, []string{modA, modB}) {
		t.Errorf("moduleDeclPaths = %q, want [%q %q]", opts.moduleDeclPaths, modA, modB)
	}
	if len(opts.approvalPubKeys) != 2 || !pub1.Equal(opts.approvalPubKeys[0]) || !pub2.Equal(opts.approvalPubKeys[1]) {
		t.Errorf("approvalPubKeys mismatch: len=%d", len(opts.approvalPubKeys))
	}
	if opts.approvalNonceLedger != ledgerPath {
		t.Errorf("approvalNonceLedger = %q, want %q", opts.approvalNonceLedger, ledgerPath)
	}

	hr := opts.hostResourceCfg
	if hr.StateFile != stateFile ||
		hr.DiskPath != filepath.Clean(dir) ||
		hr.PollInterval != 5*time.Second ||
		hr.StateMaxAge != 15*time.Second ||
		hr.EnterSamples != 4 ||
		hr.ExitSamples != 7 ||
		hr.Thresholds.PressureLevelElevated != 2 ||
		hr.Thresholds.PressureLevelSevere != 4 ||
		hr.Thresholds.Load1PerCPUElevated != 2.5 ||
		hr.Thresholds.MemAvailElevatedMiB != 4096 ||
		hr.Thresholds.MemAvailSevereMiB != 1536 ||
		hr.Thresholds.SwapUsedElevatedMiB != 2048 ||
		hr.Thresholds.DiskFreeElevatedGiB != 20 ||
		hr.Thresholds.DiskFreeSevereGiB != 5 {
		t.Errorf("unexpected host resource config: %+v", hr)
	}

	// Inline --attach=... also parses cleanly.
	attachPath := filepath.Join(dir, "attach.sock")
	attachOpts, help, err := parseServeArgs([]string{"--attach=" + attachPath}, defaultServeOptions())
	if err != nil || help || attachOpts.attachPath != attachPath {
		t.Fatalf("parseServeArgs(--attach=...) = (%+v, %v, %v), want attachPath=%q", attachOpts, help, err, attachPath)
	}

	// Direct helpers takeSocketFlags and applyHostResourceFlag also support inline syntax.
	gotListen, _, gotIdle, rest, err := takeSocketFlags([]string{"--listen=" + listenPath, "--idle-exit=2m", "--posture=host"})
	if err != nil || gotListen != listenPath || gotIdle != 2*time.Minute || !slices.Equal(rest, []string{"--posture=host"}) {
		t.Fatalf("takeSocketFlags inline = (%q, %v, %q, %v)", gotListen, gotIdle, rest, err)
	}
	var directHR serve.HostResourceConfig
	if next, handled, err := applyHostResourceFlag([]string{"--host-resource-poll-interval=7s"}, 0, &directHR); err != nil || !handled || next != 0 || directHR.PollInterval != 7*time.Second {
		t.Fatalf("applyHostResourceFlag inline = (%d, %v, %v, %v)", next, handled, err, directHR.PollInterval)
	}
}

func TestServeEmptyInlineValuesReturnMissingValueError(t *testing.T) {
	for _, fl := range clidocs.ServeFlags {
		if fl.Value == "" {
			continue
		}
		flag := fl.Flag()
		t.Run(flag+"=", func(t *testing.T) {
			err := serveCommand(io.Discard, nil, []string{flag + "="})
			if err == nil {
				t.Fatalf("serveCommand(%q) succeeded, want missing-value error", flag+"=")
			}
			if !strings.Contains(err.Error(), "requires a value") || !strings.Contains(err.Error(), flag) {
				t.Errorf("serveCommand(%q) err = %q, want missing-value error naming %s", flag+"=", err.Error(), flag)
			}
			if strings.Contains(err.Error(), "unknown argument") || strings.Contains(err.Error(), "unknown option") {
				t.Errorf("serveCommand(%q) err = %q, must not report unknown option/argument", flag+"=", err.Error())
			}
		})
	}
}

func TestServeAttachCompatibilityAndHelpWithInlineSyntax(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "serve.sock")
	otherSock := filepath.Join(t.TempDir(), "other.sock")
	db := filepath.Join(t.TempDir(), "profile.sqlite")

	for _, helpArg := range []string{"--help", "-h", "help"} {
		t.Run("attach with "+helpArg, func(t *testing.T) {
			var out bytes.Buffer
			if err := serveCommand(&out, nil, []string{"--attach=" + sock, helpArg}); err != nil {
				t.Fatalf("serveCommand(--attach=... %s) err = %v", helpArg, err)
			}
			if out.String() != serveUsage {
				t.Errorf("serveCommand(--attach=... %s) did not print serveUsage", helpArg)
			}
		})
	}

	incompatible := []struct {
		name string
		args []string
		want string
	}{
		{"posture", []string{"--attach=" + sock, "--posture=host"}, "--attach cannot be combined"},
		{"schedules", []string{"--attach=" + sock, "--schedules"}, "--attach cannot be combined"},
		{"workbench-db", []string{"--attach=" + sock, "--workbench-db=" + db}, "--attach cannot be combined"},
		{"host-resource", []string{"--attach=" + sock, "--host-resource-poll-interval=5s"}, "--attach cannot be combined"},
		{"listen", []string{"--attach=" + sock, "--listen=" + otherSock}, "--listen and --attach cannot be used together"},
		{"idle-exit", []string{"--attach=" + sock, "--idle-exit=5m"}, "--idle-exit applies to --listen"},
		{"positional", []string{"--attach=" + sock, "extra"}, "--attach cannot be combined"},
	}
	for _, tc := range incompatible {
		t.Run("reject "+tc.name, func(t *testing.T) {
			err := serveCommand(io.Discard, nil, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("serveCommand(%v) = %v, want error containing %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestServeRejectsDuplicateSingleUseFlagsInMixedForms(t *testing.T) {
	dir := t.TempDir()
	dbA := filepath.Join(dir, "a.sqlite")
	dbB := filepath.Join(dir, "b.sqlite")
	sockA := filepath.Join(dir, "a.sock")
	sockB := filepath.Join(dir, "b.sock")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "workbench-db space then equals",
			args: []string{"--workbench-db", dbA, "--workbench-db=" + dbB},
			want: "--workbench-db must be supplied only once",
		},
		{
			name: "workbench-db equals then space",
			args: []string{"--workbench-db=" + dbA, "--workbench-db", dbB},
			want: "--workbench-db must be supplied only once",
		},
		{
			name: "listen space then equals",
			args: []string{"--listen", sockA, "--listen=" + sockB},
			want: "--listen must be supplied only once",
		},
		{
			name: "listen equals then space",
			args: []string{"--listen=" + sockA, "--listen", sockB},
			want: "--listen must be supplied only once",
		},
		{
			name: "attach space then equals",
			args: []string{"--attach", sockA, "--attach=" + sockB},
			want: "--attach must be supplied only once",
		},
		{
			name: "attach equals then space",
			args: []string{"--attach=" + sockA, "--attach", sockB},
			want: "--attach must be supplied only once",
		},
		{
			name: "idle-exit space then equals",
			args: []string{"--listen=" + sockA, "--idle-exit", "1m", "--idle-exit=2m"},
			want: "--idle-exit must be supplied only once",
		},
		{
			name: "idle-exit equals then space",
			args: []string{"--listen", sockA, "--idle-exit=1m", "--idle-exit", "2m"},
			want: "--idle-exit must be supplied only once",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := serveCommand(io.Discard, nil, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("serveCommand(%v) = %v, want error containing %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestServeHelpAndCLIDocsIncludeMemguardAndAllHostResourceFlags(t *testing.T) {
	wantFlags := []string{
		"--memguard-socket",
		"--host-resource-state-file",
		"--host-resource-disk-path",
		"--host-resource-poll-interval",
		"--host-resource-state-max-age",
		"--host-resource-enter-samples",
		"--host-resource-exit-samples",
		"--host-resource-pressure-elevated",
		"--host-resource-pressure-severe",
		"--host-resource-load1-per-cpu-elevated",
		"--host-resource-mem-avail-elevated-mib",
		"--host-resource-mem-avail-severe-mib",
		"--host-resource-swap-used-elevated-mib",
		"--host-resource-disk-free-elevated-gib",
		"--host-resource-disk-free-severe-gib",
	}

	registered := make(map[string]bool, len(clidocs.ServeFlags))
	for _, fl := range clidocs.ServeFlags {
		registered[fl.Flag()] = true
	}
	for _, flag := range wantFlags {
		if !registered[flag] {
			t.Errorf("clidocs.ServeFlags missing %s", flag)
		}
	}

	var out bytes.Buffer
	if err := serveCommand(&out, nil, []string{"--help"}); err != nil {
		t.Fatalf("serve --help: %v", err)
	}
	helpText := out.String()
	for _, fl := range clidocs.ServeFlags {
		if !strings.Contains(helpText, fl.Flag()) {
			t.Errorf("manvi serve --help missing %s", fl.Flag())
		}
	}
	for _, flag := range wantFlags {
		if !strings.Contains(helpText, flag) {
			t.Errorf("manvi serve --help missing required flag %s", flag)
		}
	}
}
