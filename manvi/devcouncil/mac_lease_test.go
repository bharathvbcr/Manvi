package devcouncil

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

	// Verify Manvi's acquire request encodes identically to the v1 contract.
	acqReq := macLeaseRequest{
		V:          macLeaseProtocolVersion,
		Op:         "acquire",
		Class:      "heavy",
		Priority:   "gate",
		Holder:     "manvi:verify",
		PID:        4242,
		Wait:       true,
		TimeoutSec: 600,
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
	}
	for _, tc := range cases {
		if got := macLeaseClass(tc.cmd); got != tc.want {
			t.Errorf("macLeaseClass(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestMacLeaseSanitizedEnvAndForgeRouteEnvOmitWaylodeShimWhenBrokerActive(t *testing.T) {
	shimDir := filepath.Join(t.TempDir(), "lease-bin")
	if err := os.Mkdir(shimDir, 0o755); err != nil {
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
			_, acquired, note, err := reg.acquireMacLease(context.Background(), "go test ./...", "gate", "manvi:test")
			if err == nil {
				t.Fatalf("expected error for untrusted socket %q, got nil (acquired=%v note=%q)", tc.sock, acquired, note)
			}
			var retryErr *macLeaseRetryableError
			if !errors.As(err, &retryErr) || !retryErr.Retryable() {
				t.Fatalf("expected retryable error, got %T: %v", err, err)
			}
			if acquired {
				t.Fatalf("expected acquired=false for rejected socket")
			}
		})
	}
}
