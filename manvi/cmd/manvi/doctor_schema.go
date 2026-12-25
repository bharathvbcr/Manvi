package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// Canonical schema expectations pinned to DevCouncil/protocols/schema-versions/v1.json.
const (
	expectedDCStoreSchemaVersion       = store.SchemaVersion // 12
	expectedDCStoreWorkbenchSchema     = 20
	expectedDevMapStoreSchema          = 45
	expectedDevMapCodeGraphSchema      = 2
	expectedDevMapCSRGraphVersion      = 2
	expectedDevMapExtractionSchema     = "148"
	expectedDevMapResolutionReuseEpoch = "43"

	doctorSchemaProbeTimeout   = 5 * time.Second
	doctorSchemaProbeOutputCap = 256 * 1024
)

type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		if len(p) > remain {
			_, _ = b.buf.Write(p[:remain])
			b.overflow = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.overflow = true
	}
	return len(p), nil
}

// runBoundedSchemaProbe executes binary with args under a bounded timeout and
// output cap, using os.TempDir() as the working directory so doctor never
// creates or mutates workspace state directories.
func runBoundedSchemaProbe(ctx context.Context, binary string, args ...string) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, doctorSchemaProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, binary, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = childenv.Inherit()
	stdout := &boundedBuffer{limit: doctorSchemaProbeOutputCap}
	stderr := &boundedBuffer{limit: doctorSchemaProbeOutputCap}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if probeCtx.Err() != nil {
		return nil, fmt.Errorf("%s %s timed out: %w", binary, strings.Join(args, " "), probeCtx.Err())
	}
	if stdout.overflow {
		return nil, fmt.Errorf("%s %s output exceeded %d-byte cap", binary, strings.Join(args, " "), doctorSchemaProbeOutputCap)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.buf.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.buf.String())
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return nil, fmt.Errorf("%s %s failed: %w (%s)", binary, strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("%s %s failed: %w", binary, strings.Join(args, " "), err)
	}
	return bytes.TrimSpace(stdout.buf.Bytes()), nil
}

// probeDCStoreSchema verifies that the resolved dcstore binary reports both
// expected schema_version (12) and workbench_schema (20) via `dcstore --version`.
func probeDCStoreSchema(ctx context.Context, binary string) error {
	raw, err := runBoundedSchemaProbe(ctx, binary, "--version")
	if err != nil {
		return err
	}
	var payload struct {
		OK              *bool  `json:"ok"`
		ID              string `json:"id"`
		Component       string `json:"component"`
		Store           string `json:"store"`
		SchemaVersion   *int   `json:"schema_version"`
		WorkbenchSchema *int   `json:"workbench_schema"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("%s --version did not return valid JSON: %w", binary, err)
	}
	if payload.OK != nil && !*payload.OK {
		return fmt.Errorf("%s --version reported ok=false", binary)
	}
	idOK := strings.EqualFold(payload.ID, "dcstore") ||
		strings.EqualFold(payload.Component, "dc-store") ||
		strings.EqualFold(payload.Store, "dc-store")
	if !idOK {
		return fmt.Errorf("%s --version reported unexpected identity (id=%q component=%q store=%q)", binary, payload.ID, payload.Component, payload.Store)
	}

	var mismatches []string
	if payload.SchemaVersion == nil {
		mismatches = append(mismatches, fmt.Sprintf("schema_version=<missing> (expected %d)", expectedDCStoreSchemaVersion))
	} else if *payload.SchemaVersion != expectedDCStoreSchemaVersion {
		mismatches = append(mismatches, fmt.Sprintf("schema_version=%d (expected %d)", *payload.SchemaVersion, expectedDCStoreSchemaVersion))
	}
	if payload.WorkbenchSchema == nil {
		mismatches = append(mismatches, fmt.Sprintf("workbench_schema=<missing> (expected %d)", expectedDCStoreWorkbenchSchema))
	} else if *payload.WorkbenchSchema != expectedDCStoreWorkbenchSchema {
		mismatches = append(mismatches, fmt.Sprintf("workbench_schema=%d (expected %d)", *payload.WorkbenchSchema, expectedDCStoreWorkbenchSchema))
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("%s schema mismatch: %s — upgrade dcstore to match", binary, strings.Join(mismatches, "; "))
	}
	return nil
}

func jsonStringOrInt(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		return s, s != ""
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}

// probeDevMapSchema verifies that the resolved devmap binary reports all five
// canonical schema fields via `devmap doctor --json`.
func probeDevMapSchema(ctx context.Context, binary string) error {
	raw, err := runBoundedSchemaProbe(ctx, binary, "doctor", "--json")
	if err != nil {
		return err
	}
	var payload struct {
		ExpectedSchemaVersion   *int            `json:"expected_schema_version"`
		CodeGraphSchemaVersion  *int            `json:"code_graph_schema_version"`
		CSRGraphVersion         *int            `json:"csr_graph_version"`
		ExtractionSchemaVersion json.RawMessage `json:"extraction_schema_version"`
		ResolutionReuseEpoch    json.RawMessage `json:"resolution_reuse_epoch"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("%s doctor --json did not return valid JSON: %w", binary, err)
	}

	var mismatches []string
	if payload.ExpectedSchemaVersion == nil {
		mismatches = append(mismatches, fmt.Sprintf("expected_schema_version=<missing> (expected %d)", expectedDevMapStoreSchema))
	} else if *payload.ExpectedSchemaVersion != expectedDevMapStoreSchema {
		mismatches = append(mismatches, fmt.Sprintf("expected_schema_version=%d (expected %d)", *payload.ExpectedSchemaVersion, expectedDevMapStoreSchema))
	}
	if payload.CodeGraphSchemaVersion == nil {
		mismatches = append(mismatches, fmt.Sprintf("code_graph_schema_version=<missing> (expected %d)", expectedDevMapCodeGraphSchema))
	} else if *payload.CodeGraphSchemaVersion != expectedDevMapCodeGraphSchema {
		mismatches = append(mismatches, fmt.Sprintf("code_graph_schema_version=%d (expected %d)", *payload.CodeGraphSchemaVersion, expectedDevMapCodeGraphSchema))
	}
	if payload.CSRGraphVersion == nil {
		mismatches = append(mismatches, fmt.Sprintf("csr_graph_version=<missing> (expected %d)", expectedDevMapCSRGraphVersion))
	} else if *payload.CSRGraphVersion != expectedDevMapCSRGraphVersion {
		mismatches = append(mismatches, fmt.Sprintf("csr_graph_version=%d (expected %d)", *payload.CSRGraphVersion, expectedDevMapCSRGraphVersion))
	}
	if got, ok := jsonStringOrInt(payload.ExtractionSchemaVersion); !ok {
		mismatches = append(mismatches, fmt.Sprintf("extraction_schema_version=<missing> (expected %q)", expectedDevMapExtractionSchema))
	} else if got != expectedDevMapExtractionSchema {
		mismatches = append(mismatches, fmt.Sprintf("extraction_schema_version=%q (expected %q)", got, expectedDevMapExtractionSchema))
	}
	if got, ok := jsonStringOrInt(payload.ResolutionReuseEpoch); !ok {
		mismatches = append(mismatches, fmt.Sprintf("resolution_reuse_epoch=<missing> (expected %q)", expectedDevMapResolutionReuseEpoch))
	} else if got != expectedDevMapResolutionReuseEpoch {
		mismatches = append(mismatches, fmt.Sprintf("resolution_reuse_epoch=%q (expected %q)", got, expectedDevMapResolutionReuseEpoch))
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("%s schema mismatch: %s — upgrade devmap to match", binary, strings.Join(mismatches, "; "))
	}
	return nil
}
