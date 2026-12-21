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
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

const (
	envCompatBinary      = "DC_COMPAT_BINARY"
	compatProbeBudget    = 5 * time.Second
	compatProbeOutputCap = 512 * 1024
)

// compatManifestDigest is the pinned SHA-256 hex digest of
// schema-versions/v1.json, derived at initialization time from the embedded
// @bharathvbcr/shared-contracts manifest (manvi/serve/contract_manifest.json).
var compatManifestDigest = serve.CompatManifestDigest

var requiredDCGrepCapabilities = []string{
	"fixed_strings",
	"include_hidden",
	"preserve_whitespace",
	"include_oversized",
	"include_symlinks",
	"precompose_unicode",
	"include_devcouncil",
	"ignore_dot_ignore",
	"include_git_tracked",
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

type manifestSchemas struct {
	devmapStoreCurrent         int64
	devmapStoreMinReader       int64
	devmapExtraction           string
	devmapCodeGraph            int64
	devmapResolutionReuseEpoch string
	devmapStackLeaseFormat     int64
	devmapHostContract         int64
	devmapCSRGraph             int64
	dcStoreSchema              int64
	dcStoreWorkbench           int64
	dcVerifySchema             int64
	dcVerifyEvidenceSchema     int64
	dcGrepSchema               int64
	devcouncilProtocol         int64
	manviDesktopProtocol       int64
	jarvisBankSchema           int64
}

func embeddedManifestDigest() string {
	return serve.SchemaVersionsDigest
}

func parseEmbeddedManifestSchemas() (*manifestSchemas, error) {
	return parseManifestSchemas(serve.EmbeddedSchemaVersionsJSON)
}

func parseManifestSchemas(raw []byte) (*manifestSchemas, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("invalid embedded schema-versions manifest JSON: %w", err)
	}
	getGroupField := func(group, key string) (json.RawMessage, error) {
		rawGroup, ok := top[group]
		if !ok {
			return nil, fmt.Errorf("manifest missing %s.%s", group, key)
		}
		var g map[string]json.RawMessage
		if err := json.Unmarshal(rawGroup, &g); err != nil {
			return nil, fmt.Errorf("manifest %s is not an object: %w", group, err)
		}
		v, ok := g[key]
		if !ok {
			return nil, fmt.Errorf("manifest missing %s.%s", group, key)
		}
		return v, nil
	}
	reqInt := func(group, key string) (int64, error) {
		v, err := getGroupField(group, key)
		if err != nil {
			return 0, err
		}
		var n int64
		if err := json.Unmarshal(v, &n); err != nil {
			return 0, fmt.Errorf("manifest missing integer %s.%s: %w", group, key, err)
		}
		return n, nil
	}
	reqStrOrInt := func(group, key string) (string, error) {
		v, err := getGroupField(group, key)
		if err != nil {
			return "", err
		}
		s, ok := jsonStringOrInt(v)
		if !ok {
			return "", fmt.Errorf("manifest %s.%s must be string or integer", group, key)
		}
		return s, nil
	}

	var err error
	m := &manifestSchemas{}
	if m.devmapStoreCurrent, err = reqInt("devmap_store", "current_schema_version"); err != nil {
		return nil, err
	}
	if m.devmapStoreMinReader, err = reqInt("devmap_store", "min_reader_schema_version"); err != nil {
		return nil, err
	}
	if m.devmapExtraction, err = reqStrOrInt("devmap_formats", "extraction_schema_version"); err != nil {
		return nil, err
	}
	if m.devmapCodeGraph, err = reqInt("devmap_formats", "code_graph_schema_version"); err != nil {
		return nil, err
	}
	if m.devmapResolutionReuseEpoch, err = reqStrOrInt("devmap_formats", "resolution_reuse_epoch"); err != nil {
		return nil, err
	}
	if m.devmapStackLeaseFormat, err = reqInt("devmap_formats", "stack_lease_format"); err != nil {
		return nil, err
	}
	if m.devmapHostContract, err = reqInt("devmap_formats", "host_contract_version"); err != nil {
		return nil, err
	}
	if m.devmapCSRGraph, err = reqInt("devmap_formats", "csr_graph_version"); err != nil {
		return nil, err
	}
	if m.dcStoreSchema, err = reqInt("dc_store", "schema_version"); err != nil {
		return nil, err
	}
	if m.dcStoreWorkbench, err = reqInt("dc_store", "workbench_schema"); err != nil {
		return nil, err
	}
	if m.dcVerifySchema, err = reqInt("dc_verify", "schema_version"); err != nil {
		return nil, err
	}
	if m.dcVerifyEvidenceSchema, err = reqInt("dc_verify", "evidence_schema_version"); err != nil {
		return nil, err
	}
	if m.dcGrepSchema, err = reqInt("dc_grep", "schema_version"); err != nil {
		return nil, err
	}
	if m.devcouncilProtocol, err = reqInt("devcouncil", "protocol_version"); err != nil {
		return nil, err
	}
	if m.manviDesktopProtocol, err = reqInt("manvi_desktop", "protocol_version"); err != nil {
		return nil, err
	}
	if m.jarvisBankSchema, err = reqInt("jarvis_bank", "schema_version"); err != nil {
		return nil, err
	}
	return m, nil
}

func canonicalBinaryKind(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "devmap", "devmap-cli":
		return "devmap", true
	case "dcstore", "dc-store":
		return "dcstore", true
	case "dcverify", "dc-verify", "verifier":
		return "dcverify", true
	case "dcgrep", "dc-grep":
		return "dcgrep", true
	case "devcouncil", "host":
		return "devcouncil", true
	case "manvi-desktop", "broker":
		return "manvi-desktop", true
	case "bank", "jarvis-bank", "bank-demo":
		return "bank", true
	default:
		return "", false
	}
}

func expectedMapFor(kind string, m *manifestSchemas) map[string]any {
	out := make(map[string]any)
	switch kind {
	case "devmap":
		out["expected_schema_version"] = m.devmapStoreCurrent
		out["code_graph_schema_version"] = m.devmapCodeGraph
		out["csr_graph_version"] = m.devmapCSRGraph
		out["extraction_schema_version"] = m.devmapExtraction
		out["resolution_reuse_epoch"] = m.devmapResolutionReuseEpoch
		out["host_contract_version"] = m.devmapHostContract
	case "dcstore":
		out["schema_version"] = m.dcStoreSchema
		out["workbench_schema"] = m.dcStoreWorkbench
	case "dcverify":
		out["schema_version"] = m.dcVerifySchema
		out["evidence_schema_versions"] = []int64{m.dcVerifyEvidenceSchema}
	case "dcgrep":
		out["schema_version"] = m.dcGrepSchema
		for _, capName := range requiredDCGrepCapabilities {
			out["capabilities."+capName] = true
		}
	case "devcouncil":
		out["protocol_version"] = m.devcouncilProtocol
	case "manvi-desktop":
		out["protocol_version"] = m.manviDesktopProtocol
	case "bank":
		out["schema_version"] = m.jarvisBankSchema
	}
	return out
}

func remediationFor(kind string) string {
	switch kind {
	case "devmap", "dcstore", "dcverify", "dcgrep", "devcouncil":
		return fmt.Sprintf("Rebuild or reinstall `%s` from the matching DevCouncil release.", kind)
	case "manvi-desktop":
		return "Rebuild `manvi-desktop` from the matching Manvi release (`go run ./cmd/dev build` in Jarvis or `cargo build -p manvi-desktop` in Manvi)."
	case "bank":
		return "Rebuild `jarvis-bank` from the matching Jarvis release (`go run ./cmd/dev build`)."
	default:
		return "Rebuild or reinstall the companion binary."
	}
}

func unavailableResult(name, binPath string, expected map[string]any, detail, remediation string) *compatBinaryResult {
	return &compatBinaryResult{
		Name:          name,
		Path:          binPath,
		OK:            false,
		Status:        "unavailable",
		Expected:      expected,
		Reported:      map[string]any{},
		Mismatches:    []compatFieldMismatch{},
		MissingFields: []string{},
		Detail:        detail,
		Remediation:   remediation,
	}
}

func identityMismatchResult(name, binPath string, expected map[string]any, reportedID, remediation string) *compatBinaryResult {
	return &compatBinaryResult{
		Name:          name,
		Path:          binPath,
		OK:            false,
		Status:        "identity_mismatch",
		Expected:      expected,
		Reported:      map[string]any{},
		Mismatches:    []compatFieldMismatch{},
		MissingFields: []string{},
		Detail:        fmt.Sprintf("%s reported unexpected component identity %q", name, reportedID),
		Remediation:   remediation,
	}
}

func finalizeCompatChecks(
	name, binPath, kind, version string,
	expected, reported map[string]any,
	mismatches []compatFieldMismatch,
	missingFields []string,
	matchedCount int,
) *compatBinaryResult {
	if mismatches == nil {
		mismatches = []compatFieldMismatch{}
	}
	if missingFields == nil {
		missingFields = []string{}
	}
	if len(mismatches) == 0 && len(missingFields) == 0 {
		return &compatBinaryResult{
			Name:          name,
			Path:          binPath,
			OK:            true,
			Status:        "compatible",
			Version:       version,
			Expected:      expected,
			Reported:      reported,
			Mismatches:    mismatches,
			MissingFields: missingFields,
			Detail:        fmt.Sprintf("%s compatibility verified against manifest", kind),
		}
	}

	status := "missing_fields"
	if len(mismatches) > 0 && matchedCount > 0 {
		status = "mixed_schema"
	} else if len(mismatches) > 0 {
		status = "stale"
	} else if matchedCount > 0 {
		status = "mixed_schema"
	}

	parts := make([]string, 0, len(mismatches)+1)
	for _, mm := range mismatches {
		parts = append(parts, fmt.Sprintf("%s reported %v (expected %v)", mm.Field, mm.Reported, mm.Expected))
	}
	if len(missingFields) > 0 {
		parts = append(parts, fmt.Sprintf("missing required field(s): %s", strings.Join(missingFields, ", ")))
	}

	return &compatBinaryResult{
		Name:          name,
		Path:          binPath,
		OK:            false,
		Status:        status,
		Version:       version,
		Expected:      expected,
		Reported:      reported,
		Mismatches:    mismatches,
		MissingFields: missingFields,
		Detail:        fmt.Sprintf("%s incompatible: %s", kind, strings.Join(parts, "; ")),
		Remediation:   remediationFor(kind),
	}
}

func checkIdentity(obj map[string]json.RawMessage, allowed []string) (string, bool) {
	keys := []string{"id", "component", "store", "verifier", "searcher"}
	var found []string
	for _, key := range keys {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			found = append(found, s)
		}
	}
	if len(found) == 0 {
		return "", true
	}
	for _, rep := range found {
		norm := strings.ToLower(strings.TrimSpace(rep))
		for _, a := range allowed {
			if norm == a {
				return "", true
			}
		}
	}
	return found[0], false
}

func jsonInt64(obj map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := obj[key]
	if !ok {
		return 0, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return n, true
	}
	return 0, false
}

func jsonBool(obj map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := obj[key]
	if !ok {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, true
	}
	return false, false
}

func jsonNonEmptyString(obj map[string]json.RawMessage, key string) string {
	raw, ok := obj[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

func runJSONProbe(ctx context.Context, bin string, neutralDir string, args ...string) (map[string]json.RawMessage, error) {
	probeCtx, cancel := context.WithTimeout(ctx, compatProbeBudget)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, bin, args...)
	cmd.Dir = neutralDir
	stdout := &boundedBuffer{limit: compatProbeOutputCap}
	stderr := &boundedBuffer{limit: compatProbeOutputCap}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("`%s %s` timed out after %dms", bin, strings.Join(args, " "), compatProbeBudget/time.Millisecond)
	}
	if stdout.overflow || stderr.overflow {
		return nil, fmt.Errorf("probe output exceeded %d byte cap", compatProbeOutputCap)
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.buf.String())
		if detail == "" {
			return nil, fmt.Errorf("`%s %s` failed: %v", bin, strings.Join(args, " "), err)
		}
		if len(detail) > 240 {
			detail = detail[:240]
		}
		return nil, fmt.Errorf("`%s %s` failed: %s", bin, strings.Join(args, " "), detail)
	}

	trimmed := bytes.TrimSpace(stdout.buf.Bytes())
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("`%s %s` produced empty stdout", bin, strings.Join(args, " "))
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		return obj, nil
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	if len(lines) > 0 {
		last := bytes.TrimSpace(lines[len(lines)-1])
		if err := json.Unmarshal(last, &obj); err == nil && obj != nil {
			return obj, nil
		}
	}
	return nil, fmt.Errorf("`%s %s` did not emit valid JSON object", bin, strings.Join(args, " "))
}

// verifyCompanionBinary evaluates companion binary handshake compatibility
// directly against the embedded @bharathvbcr/shared-contracts schema manifest
// without requiring an external `dc-compat` binary on PATH.
func verifyCompanionBinary(ctx context.Context, name, binaryPath string) (*compatBinaryResult, error) {
	manifest, err := parseEmbeddedManifestSchemas()
	if err != nil {
		return nil, err
	}
	kind, ok := canonicalBinaryKind(name)
	if !ok {
		return &compatBinaryResult{
			Name:          name,
			Path:          binaryPath,
			OK:            false,
			Status:        "unavailable",
			Expected:      map[string]any{},
			Reported:      map[string]any{},
			Mismatches:    []compatFieldMismatch{},
			MissingFields: []string{},
			Detail:        fmt.Sprintf("unknown companion binary type %q", name),
			Remediation:   "Pass a supported companion binary name (devmap, dcstore, dcverify, dcgrep, devcouncil, manvi-desktop, bank).",
		}, nil
	}

	if strings.TrimSpace(binaryPath) == "" {
		return unavailableResult(name, binaryPath, expectedMapFor(kind, manifest), fmt.Sprintf("no binary path supplied for %s", name), remediationFor(kind)), nil
	}

	neutralDir, err := os.MkdirTemp("", "dc-compat-probe-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create neutral temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(neutralDir) }()

	switch kind {
	case "devmap":
		return checkDevMapCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	case "dcstore":
		return checkDCStoreCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	case "dcverify":
		return checkDCVerifyCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	case "dcgrep":
		return checkDCGrepCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	case "devcouncil":
		return checkDevCouncilCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	case "manvi-desktop":
		return checkManviDesktopCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	case "bank":
		return checkBankCompat(ctx, name, binaryPath, manifest, neutralDir), nil
	default:
		return unavailableResult(name, binaryPath, map[string]any{}, fmt.Sprintf("unsupported binary %q", name), remediationFor(kind)), nil
	}
}

func checkDevMapCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("devmap", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "doctor", "--json")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("devmap"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	intChecks := []struct {
		field string
		want  int64
	}{
		{"expected_schema_version", m.devmapStoreCurrent},
		{"code_graph_schema_version", m.devmapCodeGraph},
		{"csr_graph_version", m.devmapCSRGraph},
		{"host_contract_version", m.devmapHostContract},
	}
	for _, c := range intChecks {
		if actual, ok := jsonInt64(obj, c.field); ok {
			reported[c.field] = actual
			if actual == c.want {
				matched++
			} else {
				mismatches = append(mismatches, compatFieldMismatch{
					Field:    c.field,
					Expected: c.want,
					Reported: actual,
				})
			}
		} else {
			missing = append(missing, c.field)
		}
	}

	strChecks := []struct {
		field string
		want  string
	}{
		{"extraction_schema_version", m.devmapExtraction},
		{"resolution_reuse_epoch", m.devmapResolutionReuseEpoch},
	}
	for _, c := range strChecks {
		if raw, exists := obj[c.field]; exists {
			if actual, ok := jsonStringOrInt(raw); ok {
				reported[c.field] = actual
				if actual == c.want {
					matched++
				} else {
					mismatches = append(mismatches, compatFieldMismatch{
						Field:    c.field,
						Expected: c.want,
						Reported: actual,
					})
				}
				continue
			}
		}
		missing = append(missing, c.field)
	}

	return finalizeCompatChecks(name, binPath, "devmap", version, expected, reported, mismatches, missing, matched)
}

func checkDCStoreCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("dcstore", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "--version")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("dcstore"))
	}
	if badID, ok := checkIdentity(obj, []string{"dcstore", "dc-store"}); !ok {
		return identityMismatchResult(name, binPath, expected, badID, remediationFor("dcstore"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	for _, c := range []struct {
		field string
		want  int64
	}{
		{"schema_version", m.dcStoreSchema},
		{"workbench_schema", m.dcStoreWorkbench},
	} {
		if actual, ok := jsonInt64(obj, c.field); ok {
			reported[c.field] = actual
			if actual == c.want {
				matched++
			} else {
				mismatches = append(mismatches, compatFieldMismatch{
					Field:    c.field,
					Expected: c.want,
					Reported: actual,
				})
			}
		} else {
			missing = append(missing, c.field)
		}
	}

	return finalizeCompatChecks(name, binPath, "dcstore", version, expected, reported, mismatches, missing, matched)
}

func checkDCVerifyCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("dcverify", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "health")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("dcverify"))
	}
	if okVal, ok := jsonBool(obj, "ok"); !ok || !okVal {
		return unavailableResult(name, binPath, expected, "dcverify health reported ok != true", remediationFor("dcverify"))
	}
	if badID, ok := checkIdentity(obj, []string{"dcverify", "dc-verify"}); !ok {
		return identityMismatchResult(name, binPath, expected, badID, remediationFor("dcverify"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	if actual, ok := jsonInt64(obj, "schema_version"); ok {
		reported["schema_version"] = actual
		if actual == m.dcVerifySchema {
			matched++
		} else {
			mismatches = append(mismatches, compatFieldMismatch{
				Field:    "schema_version",
				Expected: m.dcVerifySchema,
				Reported: actual,
			})
		}
	} else {
		missing = append(missing, "schema_version")
	}

	if rawArr, exists := obj["evidence_schema_versions"]; exists {
		var nums []int64
		if err := json.Unmarshal(rawArr, &nums); err == nil && nums != nil {
			reported["evidence_schema_versions"] = nums
			found := false
			for _, n := range nums {
				if n == m.dcVerifyEvidenceSchema {
					found = true
					break
				}
			}
			if found {
				matched++
			} else {
				mismatches = append(mismatches, compatFieldMismatch{
					Field:    "evidence_schema_versions",
					Expected: []int64{m.dcVerifyEvidenceSchema},
					Reported: nums,
				})
			}
		} else {
			missing = append(missing, "evidence_schema_versions")
		}
	} else {
		missing = append(missing, "evidence_schema_versions")
	}

	return finalizeCompatChecks(name, binPath, "dcverify", version, expected, reported, mismatches, missing, matched)
}

func checkDCGrepCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("dcgrep", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "health")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("dcgrep"))
	}
	if okVal, ok := jsonBool(obj, "ok"); !ok || !okVal {
		return unavailableResult(name, binPath, expected, "dcgrep health reported ok != true", remediationFor("dcgrep"))
	}
	if badID, ok := checkIdentity(obj, []string{"dcgrep", "dc-grep"}); !ok {
		return identityMismatchResult(name, binPath, expected, badID, remediationFor("dcgrep"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	if actual, ok := jsonInt64(obj, "schema_version"); ok {
		reported["schema_version"] = actual
		if actual == m.dcGrepSchema {
			matched++
		} else {
			mismatches = append(mismatches, compatFieldMismatch{
				Field:    "schema_version",
				Expected: m.dcGrepSchema,
				Reported: actual,
			})
		}
	} else {
		missing = append(missing, "schema_version")
	}

	if rawCaps, exists := obj["capabilities"]; exists {
		var caps map[string]json.RawMessage
		if err := json.Unmarshal(rawCaps, &caps); err == nil && caps != nil {
			for _, capName := range requiredDCGrepCapabilities {
				field := "capabilities." + capName
				val, ok := jsonBool(caps, capName)
				if !ok {
					missing = append(missing, field)
					continue
				}
				reported[field] = val
				if val {
					matched++
				} else {
					mismatches = append(mismatches, compatFieldMismatch{
						Field:    field,
						Expected: true,
						Reported: false,
					})
				}
			}
		} else {
			missing = append(missing, "capabilities")
		}
	} else {
		missing = append(missing, "capabilities")
	}

	return finalizeCompatChecks(name, binPath, "dcgrep", version, expected, reported, mismatches, missing, matched)
}

func checkDevCouncilCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("devcouncil", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "version", "--json")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("devcouncil"))
	}
	if okVal, ok := jsonBool(obj, "ok"); !ok || !okVal {
		return unavailableResult(name, binPath, expected, "devcouncil version --json reported ok != true", remediationFor("devcouncil"))
	}
	if badID, ok := checkIdentity(obj, []string{"host", "devcouncil"}); !ok {
		return identityMismatchResult(name, binPath, expected, badID, remediationFor("devcouncil"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	if version == "" {
		missing = append(missing, "version")
	}
	if actual, ok := jsonInt64(obj, "protocol_version"); ok {
		reported["protocol_version"] = actual
		if actual == m.devcouncilProtocol {
			matched++
		} else {
			mismatches = append(mismatches, compatFieldMismatch{
				Field:    "protocol_version",
				Expected: m.devcouncilProtocol,
				Reported: actual,
			})
		}
	} else {
		missing = append(missing, "protocol_version")
	}

	return finalizeCompatChecks(name, binPath, "devcouncil", version, expected, reported, mismatches, missing, matched)
}

func checkManviDesktopCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("manvi-desktop", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "--version")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("manvi-desktop"))
	}
	if okVal, ok := jsonBool(obj, "ok"); !ok || !okVal {
		return unavailableResult(name, binPath, expected, "manvi-desktop --version reported ok != true", remediationFor("manvi-desktop"))
	}
	if badID, ok := checkIdentity(obj, []string{"manvi-desktop", "broker"}); !ok {
		return identityMismatchResult(name, binPath, expected, badID, remediationFor("manvi-desktop"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	if version == "" {
		missing = append(missing, "version")
	}
	if actual, ok := jsonInt64(obj, "protocol_version"); ok {
		reported["protocol_version"] = actual
		if actual == m.manviDesktopProtocol {
			matched++
		} else {
			mismatches = append(mismatches, compatFieldMismatch{
				Field:    "protocol_version",
				Expected: m.manviDesktopProtocol,
				Reported: actual,
			})
		}
	} else {
		missing = append(missing, "protocol_version")
	}

	return finalizeCompatChecks(name, binPath, "manvi-desktop", version, expected, reported, mismatches, missing, matched)
}

func checkBankCompat(ctx context.Context, name, binPath string, m *manifestSchemas, neutralDir string) *compatBinaryResult {
	expected := expectedMapFor("bank", m)
	obj, err := runJSONProbe(ctx, binPath, neutralDir, "--version")
	if err != nil {
		return unavailableResult(name, binPath, expected, err.Error(), remediationFor("bank"))
	}
	if okVal, ok := jsonBool(obj, "ok"); !ok || !okVal {
		return unavailableResult(name, binPath, expected, "bank --version reported ok != true", remediationFor("bank"))
	}
	if badID, ok := checkIdentity(obj, []string{"bank", "jarvis-bank", "bank-demo"}); !ok {
		return identityMismatchResult(name, binPath, expected, badID, remediationFor("bank"))
	}

	version := jsonNonEmptyString(obj, "version")
	reported := map[string]any{}
	var mismatches []compatFieldMismatch
	var missing []string
	matched := 0

	if version == "" {
		missing = append(missing, "version")
	}
	if actual, ok := jsonInt64(obj, "schema_version"); ok {
		reported["schema_version"] = actual
		if actual == m.jarvisBankSchema {
			matched++
		} else {
			mismatches = append(mismatches, compatFieldMismatch{
				Field:    "schema_version",
				Expected: m.jarvisBankSchema,
				Reported: actual,
			})
		}
	} else {
		missing = append(missing, "schema_version")
	}

	return finalizeCompatChecks(name, binPath, "bank", version, expected, reported, mismatches, missing, matched)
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

// Keep strconv referenced if needed for numeric formatting parity.
var _ = strconv.FormatInt
