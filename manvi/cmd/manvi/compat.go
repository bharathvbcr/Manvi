package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	// compatProtocolVersion is the pinned dc-compat JSON-on-stdio wire version.
	compatProtocolVersion = 1

	envCompatBinary   = "DC_COMPAT_BINARY"
	compatProbeBudget = 5 * time.Second
)

// compatManifestDigest is the pinned SHA-256 hex digest of
// schema-versions/v1.json, derived at initialization time from the embedded
// @bharathvbcr/shared-contracts manifest (manvi/serve/contract_manifest.json).
// Checked against dc-compat before trusting any compatibility verdict.
var compatManifestDigest = serve.CompatManifestDigest

type compatVersionReply struct {
	OK              bool   `json:"ok"`
	ID              string `json:"id"`
	Component       string `json:"component"`
	Version         string `json:"version"`
	ProtocolVersion int    `json:"protocol_version"`
	ManifestDigest  string `json:"manifest_digest"`
}

type compatCheckRequest struct {
	ProtocolVersion int                  `json:"protocol_version"`
	TimeoutMS       int64                `json:"timeout_ms,omitempty"`
	Binaries        []compatBinaryTarget `json:"binaries"`
}

type compatBinaryTarget struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type compatFieldMismatch struct {
	Field    string `json:"field"`
	Expected any    `json:"expected"`
	Reported any    `json:"reported"`
}

type compatBinaryResult struct {
	Name          string                `json:"name"`
	Path          string                `json:"path"`
	OK            bool                  `json:"ok"`
	Status        string                `json:"status"`
	Version       string                `json:"version,omitempty"`
	Expected      map[string]any        `json:"expected"`
	Reported      map[string]any        `json:"reported"`
	Mismatches    []compatFieldMismatch `json:"mismatches"`
	MissingFields []string              `json:"missing_fields"`
	Detail        string                `json:"detail"`
	Remediation   string                `json:"remediation,omitempty"`
}

type compatCheckResponse struct {
	OK              bool                 `json:"ok"`
	ProtocolVersion int                  `json:"protocol_version"`
	ManifestDigest  string               `json:"manifest_digest"`
	VerifierVersion string               `json:"verifier_version"`
	Results         []compatBinaryResult `json:"results"`
}

func resolveCompatBinary() (string, error) {
	if override := strings.TrimSpace(os.Getenv(envCompatBinary)); override != "" {
		return override, nil
	}
	path, err := exec.LookPath("dc-compat")
	if err != nil {
		return "", fmt.Errorf("shared compatibility verifier `dc-compat` not found on PATH (expected manifest digest %s); install matching DevCouncil release", compatManifestDigest)
	}
	return path, nil
}

func runCompatCommand(ctx context.Context, bin string, stdin []byte, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, compatProbeBudget)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = os.TempDir()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("`dc-compat %s` timed out after %s", strings.Join(args, " "), compatProbeBudget)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("`dc-compat %s` failed: %s", strings.Join(args, " "), msg)
	}
	return bytes.TrimSpace(stdout.Bytes()), nil
}

func verifyCompatVerifier(ctx context.Context, bin string) error {
	raw, err := runCompatCommand(ctx, bin, nil, "--version")
	if err != nil {
		return err
	}
	var reply compatVersionReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("`dc-compat --version` returned invalid JSON: %v", err)
	}
	if !reply.OK || (reply.ID != "dc-compat" && reply.Component != "dc-compat") {
		return fmt.Errorf("`dc-compat --version` reported unexpected identity %q", reply.ID)
	}
	if reply.ProtocolVersion != compatProtocolVersion {
		return fmt.Errorf("stale `dc-compat` verifier: protocol_version=%d, expected=%d; update dc-compat", reply.ProtocolVersion, compatProtocolVersion)
	}
	if reply.ManifestDigest != compatManifestDigest {
		return fmt.Errorf("stale `dc-compat` verifier: manifest_digest=%q, expected=%q; update dc-compat to match DevCouncil v1.json", reply.ManifestDigest, compatManifestDigest)
	}
	return nil
}

// verifyCompanionBinary delegates companion binary handshake verification to
// the shared DevCouncil `dc-compat` verifier after confirming `dc-compat`'s own
// protocol version and manifest digest.
func verifyCompanionBinary(ctx context.Context, name, binaryPath string) (*compatBinaryResult, error) {
	compatBin, err := resolveCompatBinary()
	if err != nil {
		return nil, err
	}
	if err := verifyCompatVerifier(ctx, compatBin); err != nil {
		return nil, err
	}

	req := compatCheckRequest{
		ProtocolVersion: compatProtocolVersion,
		TimeoutMS:       int64(compatProbeBudget / time.Millisecond),
		Binaries: []compatBinaryTarget{
			{Name: name, Path: binaryPath},
		},
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal dc-compat request: %w", err)
	}

	raw, err := runCompatCommand(ctx, compatBin, reqBytes, "check")
	if err != nil {
		return nil, err
	}
	var resp compatCheckResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("`dc-compat check` returned invalid JSON: %v", err)
	}
	if resp.ProtocolVersion != compatProtocolVersion {
		return nil, fmt.Errorf("stale `dc-compat` response: protocol_version=%d, expected=%d", resp.ProtocolVersion, compatProtocolVersion)
	}
	if resp.ManifestDigest != compatManifestDigest {
		return nil, fmt.Errorf("stale `dc-compat` response: manifest_digest=%q, expected=%q", resp.ManifestDigest, compatManifestDigest)
	}
	if len(resp.Results) != 1 {
		return nil, fmt.Errorf("`dc-compat check` returned %d results for %s (expected 1)", len(resp.Results), name)
	}
	return &resp.Results[0], nil
}

func formatCompatDiagnostics(res *compatBinaryResult) []string {
	if res == nil {
		return nil
	}
	var lines []string
	if res.Status != "" {
		lines = append(lines, fmt.Sprintf("compatibility status: %s", res.Status))
	}
	for _, m := range res.Mismatches {
		lines = append(lines, fmt.Sprintf("schema mismatch %s: expected=%v reported=%v", m.Field, m.Expected, m.Reported))
	}
	if len(res.MissingFields) > 0 {
		lines = append(lines, fmt.Sprintf("missing schema field(s): %s", strings.Join(res.MissingFields, ", ")))
	}
	if len(res.Expected) > 0 {
		keys := make([]string, 0, len(res.Expected))
		for k := range res.Expected {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, res.Expected[k]))
		}
		lines = append(lines, "expected: "+strings.Join(parts, ", "))
	}
	if res.Remediation != "" {
		lines = append(lines, "remediation: "+res.Remediation)
	}
	return lines
}
