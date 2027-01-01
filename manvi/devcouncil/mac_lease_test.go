package devcouncil

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry/workloadid"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestMacLeaseForgeSchedV1ContractFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "forge_sched_lease_v1_contract.json"))
	if err != nil {
		t.Fatalf("read contract fixture: %v", err)
	}
	var fixture struct {
		ProtocolVersion         int            `json:"protocol_version"`
		AcquireRequest          map[string]any `json:"acquire_request"`
		AcquireGrantResponse    map[string]any `json:"acquire_grant_response"`
		AcquireRefusedResponse  map[string]any `json:"acquire_refused_response"`
		RenewRequest            map[string]any `json:"renew_request"`
		RenewResponse           map[string]any `json:"renew_response"`
		RenewRefusedResponse    map[string]any `json:"renew_refused_response"`
		ReleaseRequest          map[string]any `json:"release_request"`
		ReleaseResponse         map[string]any `json:"release_response"`
		VersionMismatchResponse map[string]any `json:"version_mismatch_response"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal contract fixture: %v", err)
	}
	if fixture.ProtocolVersion != macLeaseProtocolVersion {
		t.Fatalf("fixture protocol_version = %d, want %d", fixture.ProtocolVersion, macLeaseProtocolVersion)
	}
	if len(fixture.RenewRequest) == 0 || len(fixture.RenewResponse) == 0 || len(fixture.RenewRefusedResponse) == 0 {
		t.Fatalf("contract fixture missing renew_request, renew_response, or renew_refused_response")
	}
	if _, ok := fixture.AcquireRequest["ttl_sec"]; !ok {
		t.Fatalf("contract fixture acquire_request missing ttl_sec")
	}

	// Verify Manvi's acquire request (including ttl_sec) encodes identically to the v1 contract.
	acqReq := macLeaseRequest{
		V:          macLeaseProtocolVersion,
		Op:         "acquire",
		Class:      "heavy",
		Priority:   "gate",
		Holder:     "manvi:verify",
		PID:        4242,
		Wait:       true,
		TimeoutSec: 600,
		TTLSec:     60,
	}
	acqBytes, err := json.Marshal(acqReq)
	if err != nil {
		t.Fatalf("marshal acquire request: %v", err)
	}
	var gotAcq map[string]any
	if err := json.Unmarshal(acqBytes, &gotAcq); err != nil {
		t.Fatalf("unmarshal acquire request: %v", err)
	}
	for k, want := range fixture.AcquireRequest {
		if gotAcq[k] != want {
			t.Errorf("acquire request field %q = %#v, want %#v", k, gotAcq[k], want)
		}
	}

	// Verify Manvi's renew request encodes identically to the v1 contract.
	renReq := macLeaseRequest{
		V:      macLeaseProtocolVersion,
		Op:     "renew",
		ID:     "lease-20261215-120000-1",
		TTLSec: 60,
	}
	renBytes, err := json.Marshal(renReq)
	if err != nil {
		t.Fatalf("marshal renew request: %v", err)
	}
	var gotRen map[string]any
	if err := json.Unmarshal(renBytes, &gotRen); err != nil {
		t.Fatalf("unmarshal renew request: %v", err)
	}
	for k, want := range fixture.RenewRequest {
		if gotRen[k] != want {
			t.Errorf("renew request field %q = %#v, want %#v", k, gotRen[k], want)
		}
	}

	// Verify Manvi's release request encodes identically to the v1 contract.
	relReq := macLeaseRequest{
		V:  macLeaseProtocolVersion,
		Op: "release",
		ID: "lease-20261215-120000-1",
	}
	relBytes, err := json.Marshal(relReq)
	if err != nil {
		t.Fatalf("marshal release request: %v", err)
	}
	var gotRel map[string]any
	if err := json.Unmarshal(relBytes, &gotRel); err != nil {
		t.Fatalf("unmarshal release request: %v", err)
	}
	for k, want := range fixture.ReleaseRequest {
		if gotRel[k] != want {
			t.Errorf("release request field %q = %#v, want %#v", k, gotRel[k], want)
		}
	}

	// Verify Manvi decodes forge-sched's full grant response (including server-side
	// fields like tier, sizing, acquired_at that Manvi does not need to declare).
	grantBytes, err := json.Marshal(fixture.AcquireGrantResponse)
	if err != nil {
		t.Fatalf("marshal fixture grant: %v", err)
	}
	var grant macLeaseResponse
	if err := json.Unmarshal(grantBytes, &grant); err != nil {
		t.Fatalf("decode grant response: %v", err)
	}
	if grant.V != 1 || !grant.OK || grant.Lease == nil || grant.Lease.ID != "lease-20261215-120000-1" {
		t.Fatalf("unexpected decoded grant: %+v", grant)
	}

	// Verify refusal response decoding.
	refusedBytes, err := json.Marshal(fixture.AcquireRefusedResponse)
	if err != nil {
		t.Fatalf("marshal fixture refusal: %v", err)
	}
	var refused macLeaseResponse
	if err := json.Unmarshal(refusedBytes, &refused); err != nil {
		t.Fatalf("decode refusal response: %v", err)
	}
	if refused.V != 1 || refused.OK || refused.Code != 75 || refused.Error != "queue full" {
		t.Fatalf("unexpected decoded refusal: %+v", refused)
	}

	// Verify renew response decoding.
	renRespBytes, err := json.Marshal(fixture.RenewResponse)
	if err != nil {
		t.Fatalf("marshal fixture renew response: %v", err)
	}
	var renResp macLeaseResponse
	if err := json.Unmarshal(renRespBytes, &renResp); err != nil {
		t.Fatalf("decode renew response: %v", err)
	}
	if renResp.V != 1 || !renResp.OK || renResp.Lease == nil || renResp.Lease.ID != "lease-20261215-120000-1" {
		t.Fatalf("unexpected decoded renew response: %+v", renResp)
	}

	// Verify renew refusal response decoding.
	renRefBytes, err := json.Marshal(fixture.RenewRefusedResponse)
	if err != nil {
		t.Fatalf("marshal fixture renew refusal: %v", err)
	}
	var renRef macLeaseResponse
	if err := json.Unmarshal(renRefBytes, &renRef); err != nil {
		t.Fatalf("decode renew refusal response: %v", err)
	}
	if renRef.V != 1 || renRef.OK || renRef.Code != 75 || !strings.Contains(renRef.Error, "unknown lease") {
		t.Fatalf("unexpected decoded renew refusal: %+v", renRef)
	}

	// Verify release response decoding.
	relRespBytes, err := json.Marshal(fixture.ReleaseResponse)
	if err != nil {
		t.Fatalf("marshal fixture release response: %v", err)
	}
	var relResp macLeaseResponse
	if err := json.Unmarshal(relRespBytes, &relResp); err != nil {
		t.Fatalf("decode release response: %v", err)
	}
	if relResp.V != 1 || !relResp.OK || !relResp.Released {
		t.Fatalf("unexpected decoded release response: %+v", relResp)
	}
}

func TestMacLeaseClassClassification(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"go build ./...", "heavy"},
		{"go build -race ./cmd/manvi", "heavy"},
		{"cargo build --release", "heavy"},
		{"cargo build --workspace", "heavy"},
		{"cargo test", "heavy"},
		{"go test ./...", "heavy"},
		{"go test -race ./devcouncil", "heavy"},
		{"./verify.sh", "heavy"},
		{"go build ./cmd/manvi", "light"},
		{"go test ./devcouncil", "light"},
		{"cargo clippy", "light"},
		{"echo hello", "light"},
		// The classifier cannot parse these, which must not size them as light.
		{"(cd crates && cargo build -q)", "heavy"},
		{"(cd manvi && go test -race ./...) || exit 1", "heavy"},
		{"out=$(cargo test 2>&1); echo $out", "heavy"},
		{"cargo test --workspace | tee out.log", "heavy"},
		{"./verify.sh || true", "heavy"},
		{"cargo clippy && sudo cargo test", "heavy"},
		{"(cd manvi && go test ./devcouncil)", "light"},
	}
	for _, tc := range cases {
		if got := macLeaseClass(tc.cmd); got != tc.want {
			t.Errorf("macLeaseClass(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestMacLeaseSanitizedEnvAndForgeRouteEnvOmitWaylodeShimWhenBrokerActive(t *testing.T) {
	shimDir := filepath.Join(t.TempDir(), "lease-bin")
	if err := os.Mkdir(shimDir, 0o750); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	sock := filepath.Join(t.TempDir(), "mac-lease.sock")
	oldSock := filepath.Join(t.TempDir(), "old-lease.sock")

	t.Setenv("WAYLODE_LEASE_BIN", shimDir)
	t.Setenv("GITPULSE_LEASE_BIN", shimDir)
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("MANVI_LEASE_SOCK", sock)
	t.Setenv("FORGE_MAC_LEASE_SOCK", oldSock)

	checkNoShim := func(t *testing.T, label string, env []string) {
		t.Helper()
		for _, kv := range env {
			if strings.HasPrefix(kv, "WAYLODE_LEASE_BIN=") || strings.HasPrefix(kv, "GITPULSE_LEASE_BIN=") {
				t.Errorf("%s forwarded legacy shim env %s when host broker is active", label, kv)
			}
			if strings.HasPrefix(kv, "PATH=") {
				p := strings.TrimPrefix(kv, "PATH=")
				for _, entry := range filepath.SplitList(p) {
					if filepath.Clean(entry) == filepath.Clean(shimDir) {
						t.Errorf("%s kept WAYLODE_LEASE_BIN %q on PATH (%q) when host broker is active", label, shimDir, p)
					}
				}
			}
		}
	}

	checkNoShim(t, "sanitizedEnv", sanitizedEnv(workDir))
	frEnv := forgeRouteEnvFor(workDir, true, sock)
	checkNoShim(t, "forgeRouteEnvFor", frEnv)
	if !slices.Contains(frEnv, "FORGE_MAC_LEASE_SOCK="+sock) {
		t.Errorf("forgeRouteEnvFor did not forward selected FORGE_MAC_LEASE_SOCK=%s: %v", sock, frEnv)
	}
	if !slices.Contains(frEnv, "MANVI_LEASE_SOCK="+sock) {
		t.Errorf("forgeRouteEnvFor did not forward selected MANVI_LEASE_SOCK=%s: %v", sock, frEnv)
	}
	if slices.Contains(frEnv, "FORGE_MAC_LEASE_SOCK="+oldSock) {
		t.Errorf("forgeRouteEnvFor kept stale inherited FORGE_MAC_LEASE_SOCK=%s alongside %s", oldSock, sock)
	}

	// Explicitly empty inherited FORGE_MAC_LEASE_SOCK must still be overridden by brokerSock.
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")
	frEnv2 := forgeRouteEnvFor(workDir, true, sock)
	if !slices.Contains(frEnv2, "FORGE_MAC_LEASE_SOCK="+sock) {
		t.Errorf("forgeRouteEnvFor failed to override empty FORGE_MAC_LEASE_SOCK with %s", sock)
	}

	// Backward compatibility: when host broker is NOT active, sanitizedEnv still prepends WAYLODE_LEASE_BIN.
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")
	t.Setenv("PATH", "/usr/bin"+string(os.PathListSeparator)+"/bin")
	legacyEnv := sanitizedEnv(workDir)
	foundShim := false
	for _, kv := range legacyEnv {
		if strings.HasPrefix(kv, "PATH=") {
			parts := filepath.SplitList(strings.TrimPrefix(kv, "PATH="))
			if len(parts) > 0 && parts[0] == shimDir {
				foundShim = true
			}
		}
	}
	if !foundShim {
		t.Fatalf("legacy fallback without host broker did not preserve WAYLODE_LEASE_BIN on PATH")
	}
}

func TestMacLeaseRejectsRelativeAndInRootSocket(t *testing.T) {
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	root := t.TempDir()
	cases := []struct {
		name string
		sock string
	}{
		{"relative", "relative/lease.sock"},
		{"inside_root", filepath.Join(root, "lease.sock")},
		{"nested_inside_root", filepath.Join(root, "sub", "lease.sock")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := &Registry{deps: Deps{Root: root, LeaseBrokerSock: tc.sock}}
			lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:test")
			if err == nil {
				t.Fatalf("expected error for untrusted socket %q, got nil (acquired=%v note=%q)", tc.sock, lease.acquired, lease.degradedNote)
			}
			var retryErr *macLeaseRetryableError
			if !errors.As(err, &retryErr) || !retryErr.Retryable() {
				t.Fatalf("expected retryable error, got %T: %v", err, err)
			}
			if lease.acquired {
				t.Fatalf("expected acquired=false for rejected socket")
			}
		})
	}
}

func TestMacLeaseAcquireSendsTTLRenewsPast2xTTLAndStopsOnRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	origTTL := macLeaseTTL
	origRenew := macLeaseRenewInterval
	macLeaseTTL = 1 * time.Second
	macLeaseRenewInterval = 250 * time.Millisecond
	t.Cleanup(func() {
		macLeaseTTL = origTTL
		macLeaseRenewInterval = origRenew
	})

	dir, err := os.MkdirTemp("", "manvi-ttl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "lease.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}

	var (
		mu                 sync.Mutex
		gotAcquireTTL      int
		leaseID            = "lease-20261219-010000-abcdef"
		expiresAt          time.Time
		active             bool
		renewCount         int
		released           bool
		renewsAfterRelease int
		expiredOnRenew     bool
	)

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req macLeaseRequest
				if err := json.Unmarshal(line, &req, json.RejectUnknownMembers(true)); err != nil {
					out, _ := json.Marshal(macLeaseResponse{V: 1, OK: false, Code: 2, Error: err.Error()})
					_, _ = c.Write(append(out, '\n'))
					return
				}
				var resp macLeaseResponse
				now := time.Now()
				mu.Lock()
				switch req.Op {
				case "acquire":
					gotAcquireTTL = req.TTLSec
					ttl := time.Duration(req.TTLSec) * time.Second
					active = true
					expiresAt = now.Add(ttl)
					resp = macLeaseResponse{
						V:  1,
						OK: true,
						Lease: &macLeaseGrant{
							ID:     leaseID,
							Class:  req.Class,
							Slot:   "heavy-1",
							Holder: req.Holder,
							PID:    req.PID,
						},
					}
				case "renew":
					if released {
						renewsAfterRelease++
						resp = macLeaseResponse{V: 1, OK: false, Code: 75, Error: "unknown lease"}
					} else if !active || req.ID != leaseID || !now.Before(expiresAt) {
						active = false
						expiredOnRenew = true
						resp = macLeaseResponse{V: 1, OK: false, Code: 75, Error: "lease expired"}
					} else {
						renewCount++
						ttl := time.Duration(req.TTLSec) * time.Second
						if ttl <= 0 {
							ttl = time.Second
						}
						expiresAt = now.Add(ttl)
						resp = macLeaseResponse{
							V:  1,
							OK: true,
							Lease: &macLeaseGrant{
								ID:    leaseID,
								Class: "heavy",
								Slot:  "heavy-1",
							},
						}
					}
				case "release":
					if active && req.ID == leaseID {
						active = false
						released = true
						resp = macLeaseResponse{V: 1, OK: true, Released: true}
					} else {
						resp = macLeaseResponse{V: 1, OK: false, Code: 75, Error: "unknown lease"}
					}
				default:
					resp = macLeaseResponse{V: 1, OK: false, Code: 2, Error: "unknown op"}
				}
				mu.Unlock()
				out, _ := json.Marshal(resp)
				_, _ = c.Write(append(out, '\n'))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-srvDone
	})

	reg := &Registry{deps: Deps{Root: t.TempDir(), LeaseBrokerSock: sock}}
	lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:verify")
	if err != nil || !lease.acquired || lease.degradedNote != "" {
		t.Fatalf("acquireMacLease failed: acquired=%v note=%q err=%v", lease.acquired, lease.degradedNote, err)
	}

	// Simulate a command running longer than 2x the 1s TTL.
	time.Sleep(2300 * time.Millisecond)

	mu.Lock()
	ttlSeen := gotAcquireTTL
	stillActive := active && time.Now().Before(expiresAt)
	renewsSoFar := renewCount
	hadExpired := expiredOnRenew
	mu.Unlock()

	if ttlSeen != 1 {
		t.Fatalf("acquire ttl_sec = %d, want 1", ttlSeen)
	}
	if !stillActive || hadExpired {
		t.Fatalf("lease expired prematurely while renewal loop was running (stillActive=%v hadExpired=%v renews=%d)", stillActive, hadExpired, renewsSoFar)
	}
	if renewsSoFar < 4 {
		t.Fatalf("expected >= 4 renewals over 2.3s at 250ms interval, got %d", renewsSoFar)
	}
	if lease.lossErr() != nil {
		t.Fatalf("expected nil lease lossErr during healthy renewal, got %v", lease.lossErr())
	}

	// Stop renewal and release cleanly.
	lease.release()

	// Wait longer than one renew interval to verify the renewal ticker stopped before release.
	time.Sleep(400 * time.Millisecond)

	mu.Lock()
	wasReleased := released
	stillHeld := active
	lateRenews := renewsAfterRelease
	mu.Unlock()

	if !wasReleased || stillHeld {
		t.Fatalf("expected clean release on exit (released=%v active=%v)", wasReleased, stillHeld)
	}
	if lateRenews != 0 {
		t.Fatalf("expected 0 renew calls after release, got %d", lateRenews)
	}
}

func TestMacLeaseFallsBackCleanlyWhenOlderBrokerRejectsTTLSec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	dir, err := os.MkdirTemp("", "manvi-legacy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "lease.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		attempts    int
		sawRenew    bool
		wasReleased bool
	)

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req macLeaseRequest
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				var resp macLeaseResponse
				mu.Lock()
				switch req.Op {
				case "acquire":
					attempts++
					if req.TTLSec > 0 {
						resp = macLeaseResponse{V: 1, OK: false, Code: 2, Error: `bad request: json: cannot unmarshal: unknown member "ttl_sec"`}
					} else {
						resp = macLeaseResponse{
							V:  1,
							OK: true,
							Lease: &macLeaseGrant{
								ID:    "lease-legacy-1",
								Class: req.Class,
								Slot:  "heavy-1",
							},
						}
					}
				case "renew":
					sawRenew = true
					resp = macLeaseResponse{V: 1, OK: false, Code: 2, Error: `unknown op "renew"`}
				case "release":
					wasReleased = true
					resp = macLeaseResponse{V: 1, OK: true, Released: true}
				}
				mu.Unlock()
				out, _ := json.Marshal(resp)
				_, _ = c.Write(append(out, '\n'))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-srvDone
	})

	reg := &Registry{deps: Deps{Root: t.TempDir(), LeaseBrokerSock: sock}}
	lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:verify")
	if err != nil || !lease.acquired {
		t.Fatalf("expected fallback acquire to succeed, got acquired=%v err=%v", lease.acquired, err)
	}
	lease.release()

	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("expected 2 acquire attempts (with ttl_sec then fallback), got %d", attempts)
	}
	if sawRenew {
		t.Fatal("expected no renew requests after falling back to legacy broker")
	}
	if !wasReleased {
		t.Fatal("expected release to be sent")
	}
}

func TestMacLeaseBackgroundRenewFailureSurfacesDegradedWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	origTTL := macLeaseTTL
	origRenew := macLeaseRenewInterval
	macLeaseTTL = 1 * time.Second
	macLeaseRenewInterval = 40 * time.Millisecond
	t.Cleanup(func() {
		macLeaseTTL = origTTL
		macLeaseRenewInterval = origRenew
	})

	cases := []struct {
		name     string
		code     int
		errMsg   string
		wantCode string
	}{
		{name: "broker_code_75", code: 75, errMsg: "unknown lease after broker restart", wantCode: "75"},
		{name: "broker_code_2", code: 2, errMsg: "lease renewal is not supported", wantCode: "2"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "manvi-renew-fail")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			sock := filepath.Join(dir, "lease.sock")
			ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(sock, 0o600); err != nil {
				_ = ln.Close()
				t.Fatal(err)
			}

			const leaseID = "lease-20261229-120000-deadbe"
			renewHit := make(chan struct{}, 1)

			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						defer func() { _ = c.Close() }()
						line, err := bufio.NewReader(c).ReadBytes('\n')
						if err != nil {
							return
						}
						var req macLeaseRequest
						if err := json.Unmarshal(line, &req); err != nil {
							return
						}
						var resp macLeaseResponse
						switch req.Op {
						case "acquire":
							resp = macLeaseResponse{
								V:  1,
								OK: true,
								Lease: &macLeaseGrant{
									ID:     leaseID,
									Class:  req.Class,
									Slot:   "heavy-1",
									Holder: req.Holder,
									PID:    req.PID,
								},
							}
						case "renew":
							select {
							case renewHit <- struct{}{}:
							default:
							}
							resp = macLeaseResponse{V: 1, OK: false, Code: tc.code, Error: tc.errMsg}
						case "release":
							resp = macLeaseResponse{V: 1, OK: false, Code: 75, Error: "unknown lease"}
						}
						out, _ := json.Marshal(resp)
						_, _ = c.Write(append(out, '\n'))
					}(conn)
				}
			}()
			t.Cleanup(func() {
				_ = ln.Close()
				<-srvDone
			})

			reg := &Registry{deps: Deps{
				Root:            t.TempDir(),
				ExecContainment: ContainmentOff,
				LeaseBrokerSock: sock,
			}}

			// 1. Direct acquireMacLease exposes the renewal failure as the lease context's cause.
			lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:verify")
			if err != nil || !lease.acquired || lease.degradedNote != "" {
				t.Fatalf("acquireMacLease failed: acquired=%v note=%q err=%v", lease.acquired, lease.degradedNote, err)
			}
			select {
			case <-renewHit:
			case <-time.After(2 * time.Second):
				lease.release()
				t.Fatal("timed out waiting for background renew call")
			}
			select {
			case <-lease.ctx.Done():
			case <-time.After(2 * time.Second):
				t.Error("the lease context was not cancelled by the refused renewal")
			}
			lease.release()
			warn := fmt.Sprint(lease.lossErr())
			for _, want := range []string{leaseID, tc.wantCode, tc.errMsg} {
				if !strings.Contains(warn, want) {
					t.Errorf("lease loss = %q, want substring %q", warn, want)
				}
			}

			// 2. runVerifyCommand appends the renewal warning to report.Degraded.
			report := PathReport{Verdict: VerdictPassed}
			reg.runVerifyCommand(context.Background(), "sleep 5", &report)
			joined := strings.Join(report.Degraded, "\n")
			for _, want := range []string{leaseID, tc.wantCode, tc.errMsg} {
				if !strings.Contains(joined, want) {
					t.Errorf("runVerifyCommand report.Degraded = %q, want substring %q", joined, want)
				}
			}
		})
	}
}

func initCleanGitRepoForLeaseTest(t *testing.T, name string) (repoDir, subDir, headSHA string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), name)
	subDir = filepath.Join(repoDir, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "main.go"), []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // test helper invokes literal git binary with fixed test args
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial")
	headSHA = strings.ToLower(runGit("rev-parse", "HEAD"))
	return repoDir, subDir, headSHA
}

// startIdentityBroker serves lease requests with handler on a socket outside any
// repository, and returns the socket.
func startIdentityBroker(t *testing.T, handler func(raw map[string]any, req macLeaseRequest) macLeaseResponse) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "manvi-wid")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "lease.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var raw map[string]any
				_ = json.Unmarshal(line, &raw)
				var req macLeaseRequest
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				resp := handler(raw, req)
				out, _ := json.Marshal(resp)
				_, _ = c.Write(append(out, '\n'))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return sock
}

func TestMacLeaseSendsWorkloadIdentityAndRetriesUnknownMembers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")

	t.Run("clean_checkout_root_and_subdir_and_dirty_omits_sha_and_dedupe_key", func(t *testing.T) {
		repoDir, subDir, headSHA := initCleanGitRepoForLeaseTest(t, "Manvi")
		const cmd = "go test ./..."

		var (
			mu      sync.Mutex
			acqs    []macLeaseRequest
			rawAcqs []map[string]any
		)
		sock := startIdentityBroker(t, func(raw map[string]any, req macLeaseRequest) macLeaseResponse {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "acquire":
				acqs = append(acqs, req)
				rawAcqs = append(rawAcqs, raw)
				return macLeaseResponse{V: 1, OK: true, Lease: &macLeaseGrant{ID: "lease-1", Class: req.Class}}
			case "release":
				return macLeaseResponse{V: 1, OK: true, Released: true}
			default:
				return macLeaseResponse{V: 1, OK: true}
			}
		})

		// Clean checkout at repo root.
		regRoot := &Registry{deps: Deps{Root: repoDir, LeaseBrokerSock: sock}}
		lease, err := regRoot.acquireMacLease(context.Background(), cmd, "gate", "manvi:verify")
		if err != nil || !lease.acquired {
			t.Fatalf("root acquire failed: acq=%v err=%v", lease.acquired, err)
		}
		lease.release()

		// Clean checkout in subdirectory.
		regSub := &Registry{deps: Deps{Root: subDir, LeaseBrokerSock: sock}}
		lease, err = regSub.acquireMacLease(context.Background(), cmd, "adhoc", "manvi:exec")
		if err != nil || !lease.acquired {
			t.Fatalf("subdir acquire failed: acq=%v err=%v", lease.acquired, err)
		}
		lease.release()

		// Dirty checkout: sha and dedupe_key must be omitted.
		if err := os.WriteFile(filepath.Join(subDir, "main.go"), []byte("package sub\n// dirty\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		lease, err = regSub.acquireMacLease(context.Background(), cmd, "gate", "manvi:verify")
		if err != nil || !lease.acquired {
			t.Fatalf("dirty acquire failed: acq=%v err=%v", lease.acquired, err)
		}
		lease.release()

		mu.Lock()
		defer mu.Unlock()
		if len(acqs) != 3 {
			t.Fatalf("got %d acquire requests, want 3", len(acqs))
		}

		wantRootKey := workloadid.Spec{Repo: "Manvi", SHA: headSHA, Shell: cmd}.WorkloadDigest()
		if acqs[0].Repo != "Manvi" || acqs[0].SHA != headSHA || acqs[0].Subdir != "" || acqs[0].DedupeKey != wantRootKey {
			t.Fatalf("root acquire identity = %+v, want repo=Manvi sha=%s subdir='' dedupe_key=%s", acqs[0], headSHA, wantRootKey)
		}

		wantSubKey := workloadid.Spec{Repo: "Manvi", SHA: headSHA, Subdir: "pkg/sub", Shell: cmd}.WorkloadDigest()
		if acqs[1].Repo != "Manvi" || acqs[1].SHA != headSHA || acqs[1].Subdir != "pkg/sub" || acqs[1].DedupeKey != wantSubKey {
			t.Fatalf("subdir acquire identity = %+v, want repo=Manvi sha=%s subdir='pkg/sub' dedupe_key=%s", acqs[1], headSHA, wantSubKey)
		}

		if acqs[2].Repo != "Manvi" || acqs[2].SHA != "" || acqs[2].Subdir != "" || acqs[2].DedupeKey != "" {
			t.Fatalf("dirty acquire identity = %+v, want repo=Manvi with empty sha/subdir/dedupe_key", acqs[2])
		}
		if _, hasSHA := rawAcqs[2]["sha"]; hasSHA {
			t.Fatalf("dirty wire request included sha field: %v", rawAcqs[2])
		}
		if _, hasKey := rawAcqs[2]["dedupe_key"]; hasKey {
			t.Fatalf("dirty wire request included dedupe_key field: %v", rawAcqs[2])
		}
	})

	t.Run("retries_cleanly_when_broker_rejects_identity_fields_and_keeps_ttl", func(t *testing.T) {
		repoDir, _, _ := initCleanGitRepoForLeaseTest(t, "Manvi")
		var (
			mu       sync.Mutex
			attempts int
			lastReq  macLeaseRequest
		)
		sock := startIdentityBroker(t, func(_ map[string]any, req macLeaseRequest) macLeaseResponse {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "acquire":
				attempts++
				lastReq = req
				if req.Repo != "" || req.SHA != "" || req.Subdir != "" || req.DedupeKey != "" {
					return macLeaseResponse{V: 1, OK: false, Code: 2, Error: `bad request: json: cannot unmarshal: unknown member "repo"`}
				}
				return macLeaseResponse{V: 1, OK: true, Lease: &macLeaseGrant{ID: "lease-no-id", Class: req.Class}}
			case "release":
				return macLeaseResponse{V: 1, OK: true, Released: true}
			default:
				return macLeaseResponse{V: 1, OK: true}
			}
		})

		reg := &Registry{deps: Deps{Root: repoDir, LeaseBrokerSock: sock}}
		lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:verify")
		if err != nil || !lease.acquired {
			t.Fatalf("acquire failed: acq=%v err=%v", lease.acquired, err)
		}
		lease.release()

		mu.Lock()
		defer mu.Unlock()
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2", attempts)
		}
		if lastReq.TTLSec <= 0 {
			t.Fatalf("expected ttl_sec to remain set when only identity fields were rejected, got %d", lastReq.TTLSec)
		}
	})

	t.Run("retries_cleanly_when_broker_rejects_both_ttl_and_identity_fields", func(t *testing.T) {
		repoDir, _, _ := initCleanGitRepoForLeaseTest(t, "Manvi")
		var (
			mu       sync.Mutex
			attempts int
			sawRenew bool
		)
		sock := startIdentityBroker(t, func(_ map[string]any, req macLeaseRequest) macLeaseResponse {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "acquire":
				attempts++
				if req.TTLSec > 0 {
					return macLeaseResponse{V: 1, OK: false, Code: 2, Error: `bad request: json: cannot unmarshal: unknown member "ttl_sec"`}
				}
				if req.Repo != "" || req.SHA != "" || req.Subdir != "" || req.DedupeKey != "" {
					return macLeaseResponse{V: 1, OK: false, Code: 2, Error: `bad request: json: cannot unmarshal: unknown member "repo"`}
				}
				return macLeaseResponse{V: 1, OK: true, Lease: &macLeaseGrant{ID: "lease-ancient", Class: req.Class}}
			case "renew":
				sawRenew = true
				return macLeaseResponse{V: 1, OK: false, Code: 2, Error: `unknown op "renew"`}
			case "release":
				return macLeaseResponse{V: 1, OK: true, Released: true}
			default:
				return macLeaseResponse{V: 1, OK: true}
			}
		})

		reg := &Registry{deps: Deps{Root: repoDir, LeaseBrokerSock: sock}}
		lease, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:verify")
		if err != nil || !lease.acquired {
			t.Fatalf("acquire failed: acq=%v err=%v", lease.acquired, err)
		}
		lease.release()

		mu.Lock()
		defer mu.Unlock()
		if attempts != 3 {
			t.Fatalf("attempts = %d, want 3 (ttl_sec rejected, then repo rejected, then granted)", attempts)
		}
		if sawRenew {
			t.Fatal("expected no renew requests after falling back without ttl_sec")
		}
	})
}

// The identity lookup runs git before every leased command, on the host and
// outside containment. What the repository can make that git run must not see the
// operator's credentials, a git the repository carries must not be the one that
// runs, and an inherited GIT_DIR must not make it describe another repository.
func TestMacLeaseIdentityUsesTheHardenedGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	t.Setenv("MANVI_LEASE_SOCK", "")
	t.Setenv("FORGE_MAC_LEASE_SOCK", "")
	acquire := func(t *testing.T, root string) macLeaseRequest {
		t.Helper()
		var (
			mu  sync.Mutex
			got macLeaseRequest
		)
		sock := startIdentityBroker(t, func(_ map[string]any, req macLeaseRequest) macLeaseResponse {
			if req.Op != "acquire" {
				return macLeaseResponse{V: 1, OK: true, Released: true}
			}
			mu.Lock()
			defer mu.Unlock()
			got = req
			return macLeaseResponse{V: 1, OK: true, Lease: &macLeaseGrant{ID: "lease-1", Class: req.Class}}
		})
		reg := &Registry{deps: Deps{Root: root, LeaseBrokerSock: sock}}
		lease, err := reg.acquireMacLease(t.Context(), "go test ./...", "gate", "manvi:verify")
		if err != nil || !lease.acquired {
			t.Fatalf("acquire failed: acq=%v err=%v", lease.acquired, err)
		}
		lease.release()
		mu.Lock()
		defer mu.Unlock()
		return got
	}
	readBack := func(path string) ([]byte, error) {
		return os.ReadFile(path) //nolint:gosec // G304: a file this test made in its own temporary folders
	}
	script := func(t *testing.T, path, body string) {
		t.Helper()
		if err := execfiletest.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n")); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a clean filter sees no credentials", func(t *testing.T) {
		repo, sub, sha := initCleanGitRepoForLeaseTest(t, "Manvi")
		outside := t.TempDir()
		seen := filepath.Join(outside, "seen")
		filter := filepath.Join(outside, "filter")
		script(t, filter, `printf 'key=%s\n' "$ANTHROPIC_API_KEY" >> '`+seen+`'; exec cat`)
		for _, args := range [][]string{{"config", "filter.x.clean", filter}, {"config", "core.trustctime", "false"}} {
			if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil { //nolint:gosec // fixed test args
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(repo, ".git", "info", "attributes"), []byte("*.go filter=x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Same bytes, another time: status has to read the file again.
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(sub, "main.go"), old, old); err != nil {
			t.Fatal(err)
		}
		index, err := readBack(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
		if got := acquire(t, repo); got.SHA != sha {
			t.Errorf("identity = %+v, want sha %s", got, sha)
		}
		raw, err := readBack(seen)
		if err != nil {
			t.Fatalf("the filter did not run, so this proves nothing: %v", err)
		}
		if strings.Contains(string(raw), "sk-secret") {
			t.Errorf("the repository's filter read the provider key: %q", raw)
		}
		after, err := readBack(filepath.Join(repo, ".git", "index"))
		if err != nil || !slices.Equal(index, after) {
			t.Errorf("reading the identity rewrote the index (err=%v)", err)
		}
	})

	t.Run("a git inside the repository or a lease shim is not run", func(t *testing.T) {
		repo, _, sha := initCleanGitRepoForLeaseTest(t, "Manvi")
		outside := t.TempDir()
		ran := filepath.Join(outside, "ran")
		inRepo, shim := filepath.Join(repo, ".git", "bin"), filepath.Join(outside, "shim")
		for _, dir := range []string{inRepo, shim} {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			script(t, filepath.Join(dir, "git"), "echo '"+dir+"' >> '"+ran+"'; exit 1")
		}
		t.Setenv("WAYLODE_LEASE_BIN", shim)
		t.Setenv("PATH", strings.Join([]string{inRepo, shim, os.Getenv("PATH")}, string(os.PathListSeparator)))
		if got := acquire(t, repo); got.Repo != "Manvi" || got.SHA != sha {
			t.Errorf("identity = %+v, want Manvi at %s", got, sha)
		}
		if raw, err := readBack(ran); err == nil {
			t.Errorf("ran the git in %s", raw)
		}
	})

	t.Run("an inherited GIT_DIR does not name another repository", func(t *testing.T) {
		repo, _, sha := initCleanGitRepoForLeaseTest(t, "Manvi")
		other, _, _ := initCleanGitRepoForLeaseTest(t, "Other")
		t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
		t.Setenv("GIT_WORK_TREE", other)
		if got := acquire(t, repo); got.Repo != "Manvi" || got.SHA != sha {
			t.Errorf("identity = %+v, want Manvi at %s", got, sha)
		}
	})
}
