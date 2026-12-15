// Package swebench implements the SWE-bench-Multilingual and Multi-SWE-bench
// dataset adapter, pinned container runtime, DevMap workspace builder, and
// isolated patch grader for manvibench.
package swebench

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

const (
	FormatAuto                 = "auto"
	FormatSWEBenchMultilingual = "swebench-multilingual"
	FormatMultiSWEBench        = "multi-swe-bench"
)

var sha256DigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Instance is one normalized SWE-bench-Multilingual or Multi-SWE-bench task.
type Instance struct {
	InstanceID       string   `json:"instance_id"`
	Repo             string   `json:"repo"`
	BaseCommit       string   `json:"base_commit"`
	Language         string   `json:"language"`
	ProblemStatement string   `json:"problem_statement"`
	HintsText        string   `json:"hints_text,omitempty"`
	TestPatch        string   `json:"test_patch"`
	FailToPass       []string `json:"fail_to_pass"`
	PassToPass       []string `json:"pass_to_pass"`
	Image            string   `json:"image"`
	ImageDigest      string   `json:"image_digest"`
	WorkDir          string   `json:"workdir"`
	TestCmd          string   `json:"test_cmd,omitempty"`
	TestCmdTemplate  string   `json:"test_cmd_template,omitempty"`
	TimeoutSec       int      `json:"timeout_sec"`
	SourceFormat     string   `json:"source_format"`
}

// Dataset is a loaded, validated, and digest-stamped manifest + optional split.
type Dataset struct {
	ManifestPath string
	SplitPath    string
	Format       string
	Digest       string
	ImageDigest  string // SHA-256 over sorted instance_id=image_digest pairs
	Instances    []Instance
}

// PinnedImageRef returns the image reference pinned to its sha256 digest when
// the image is a registry reference, or the original image name when it is a
// local tag verified by image ID.
func (inst Instance) PinnedImageRef() string {
	if strings.Contains(inst.Image, "@sha256:") {
		return inst.Image
	}
	return inst.Image + "@" + inst.ImageDigest
}

// LoadDataset parses a SWE-bench-Multilingual or Multi-SWE-bench JSONL manifest
// and optional split file, validates pinned image digests, and computes
// deterministic dataset and image-pin digests.
func LoadDataset(manifestPath, splitPath, format string, taskFilter []string) (*Dataset, error) {
	if strings.TrimSpace(manifestPath) == "" {
		return nil, fmt.Errorf("dataset manifest path is required")
	}
	if format == "" {
		format = FormatAuto
	}
	switch format {
	case FormatAuto, FormatSWEBenchMultilingual, FormatMultiSWEBench:
	default:
		return nil, fmt.Errorf("unsupported dataset format %q (want auto, swebench-multilingual, or multi-swe-bench)", format)
	}

	manifestRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read dataset manifest %q: %w", manifestPath, err)
	}

	var splitRaw []byte
	var splitSet map[string]bool
	var splitOrder []string
	if strings.TrimSpace(splitPath) != "" {
		splitRaw, err = os.ReadFile(splitPath)
		if err != nil {
			return nil, fmt.Errorf("read split file %q: %w", splitPath, err)
		}
		splitOrder, err = parseSplitFile(splitRaw)
		if err != nil {
			return nil, fmt.Errorf("parse split file %q: %w", splitPath, err)
		}
		splitSet = make(map[string]bool, len(splitOrder))
		for _, id := range splitOrder {
			splitSet[id] = true
		}
	}

	filterSet := map[string]bool{}
	for _, name := range taskFilter {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			filterSet[trimmed] = true
		}
	}

	allInstances, detectedFormats, err := parseManifestJSONL(manifestRaw, format)
	if err != nil {
		return nil, fmt.Errorf("parse dataset manifest %q: %w", manifestPath, err)
	}

	byID := make(map[string]Instance, len(allInstances))
	for _, inst := range allInstances {
		if _, dup := byID[inst.InstanceID]; dup {
			return nil, fmt.Errorf("duplicate instance_id %q in %s", inst.InstanceID, manifestPath)
		}
		byID[inst.InstanceID] = inst
	}

	var selected []Instance
	if len(splitOrder) > 0 {
		for _, id := range splitOrder {
			inst, ok := byID[id]
			if !ok {
				return nil, fmt.Errorf("split file %q references unknown instance_id %q", splitPath, id)
			}
			if len(filterSet) > 0 && !filterSet[id] {
				continue
			}
			selected = append(selected, inst)
		}
	} else {
		for _, inst := range allInstances {
			if len(filterSet) > 0 && !filterSet[inst.InstanceID] {
				continue
			}
			selected = append(selected, inst)
		}
	}

	if len(filterSet) > 0 {
		found := make(map[string]bool, len(selected))
		for _, inst := range selected {
			found[inst.InstanceID] = true
		}
		var missing []string
		for want := range filterSet {
			if !found[want] {
				missing = append(missing, want)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("no such dataset instance(s): %s", strings.Join(missing, ", "))
		}
	}

	if len(selected) == 0 {
		return nil, fmt.Errorf("dataset %q selected 0 instances", manifestPath)
	}

	resolvedFormat := format
	if resolvedFormat == FormatAuto {
		if len(detectedFormats) == 1 {
			for k := range detectedFormats {
				resolvedFormat = k
			}
		} else {
			resolvedFormat = FormatSWEBenchMultilingual
		}
	}

	return &Dataset{
		ManifestPath: manifestPath,
		SplitPath:    splitPath,
		Format:       resolvedFormat,
		Digest:       computeDatasetDigest(manifestRaw, splitRaw),
		ImageDigest:  computeImagePinDigest(selected),
		Instances:    selected,
	}, nil
}

func computeDatasetDigest(manifestRaw, splitRaw []byte) string {
	h := sha256.New()
	_, _ = h.Write(manifestRaw)
	if len(splitRaw) > 0 {
		_, _ = h.Write([]byte("\n---SPLIT---\n"))
		_, _ = h.Write(splitRaw)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func computeImagePinDigest(instances []Instance) string {
	pairs := make([]string, 0, len(instances))
	for _, inst := range instances {
		pairs = append(pairs, inst.InstanceID+"="+inst.ImageDigest)
	}
	sort.Strings(pairs)
	h := sha256.Sum256([]byte(strings.Join(pairs, "\n")))
	return "sha256:" + hex.EncodeToString(h[:])
}

func parseSplitFile(raw []byte) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var ids []string
		if err := json.Unmarshal([]byte(trimmed), &ids); err != nil {
			return nil, err
		}
		out := make([]string, 0, len(ids))
		seen := map[string]bool{}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
		return out, nil
	}
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(trimmed))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		out = append(out, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func parseManifestJSONL(raw []byte, format string) ([]Instance, map[string]bool, error) {
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)

	var instances []Instance
	formats := map[string]bool{}
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			return nil, nil, fmt.Errorf("line %d: invalid JSON: %w", lineNo, err)
		}
		inst, err := parseInstanceObject(obj, format)
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		formats[inst.SourceFormat] = true
		instances = append(instances, inst)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	return instances, formats, nil
}

func parseInstanceObject(obj map[string]any, format string) (Instance, error) {
	sourceFmt := detectRecordFormat(obj, format)

	inst := Instance{
		InstanceID:       firstString(obj, "instance_id", "id"),
		Repo:             firstString(obj, "repo"),
		BaseCommit:       firstString(obj, "base_commit"),
		Language:         normalizeLanguage(firstString(obj, "language", "lang")),
		ProblemStatement: firstString(obj, "problem_statement", "prompt"),
		HintsText:        firstString(obj, "hints_text"),
		TestPatch:        firstString(obj, "test_patch"),
		Image:            firstString(obj, "image", "docker_image", "image_name"),
		ImageDigest:      strings.ToLower(strings.TrimSpace(firstString(obj, "image_digest", "docker_image_digest"))),
		WorkDir:          firstString(obj, "workdir", "repo_dir"),
		TestCmd:          firstString(obj, "test_cmd", "eval_command"),
		TestCmdTemplate:  firstString(obj, "test_cmd_template"),
		TimeoutSec:       intField(obj, "timeout", "timeout_sec"),
		SourceFormat:     sourceFmt,
	}

	// Multi-SWE-bench nested fields.
	if org := firstString(obj, "org"); org != "" && inst.Repo != "" && !strings.Contains(inst.Repo, "/") {
		inst.Repo = org + "/" + inst.Repo
	}
	if inst.BaseCommit == "" {
		if baseObj, ok := obj["base"].(map[string]any); ok {
			inst.BaseCommit = firstString(baseObj, "sha", "commit")
		}
	}
	if inst.ProblemStatement == "" {
		if issues, ok := obj["resolved_issues"].([]any); ok && len(issues) > 0 {
			var parts []string
			for _, rawIssue := range issues {
				if m, ok := rawIssue.(map[string]any); ok {
					title := firstString(m, "title")
					body := firstString(m, "body")
					if title != "" && body != "" {
						parts = append(parts, title+"\n\n"+body)
					} else if body != "" {
						parts = append(parts, body)
					} else if title != "" {
						parts = append(parts, title)
					}
				}
			}
			inst.ProblemStatement = strings.Join(parts, "\n\n---\n\n")
		}
	}

	f2p, err := parseTestList(obj, "FAIL_TO_PASS", "fail_to_pass", "f2p_tests")
	if err != nil {
		return Instance{}, fmt.Errorf("instance %q FAIL_TO_PASS: %w", inst.InstanceID, err)
	}
	p2p, err := parseTestList(obj, "PASS_TO_PASS", "pass_to_pass", "p2p_tests")
	if err != nil {
		return Instance{}, fmt.Errorf("instance %q PASS_TO_PASS: %w", inst.InstanceID, err)
	}
	inst.FailToPass = f2p
	inst.PassToPass = p2p

	if inst.InstanceID == "" {
		return Instance{}, fmt.Errorf("missing instance_id")
	}
	if strings.ContainsAny(inst.InstanceID, `/\`) || strings.Contains(inst.InstanceID, "..") {
		return Instance{}, fmt.Errorf("instance_id %q contains unsafe path characters", inst.InstanceID)
	}
	if inst.BaseCommit == "" {
		return Instance{}, fmt.Errorf("instance %q missing base_commit", inst.InstanceID)
	}
	if inst.Image == "" {
		return Instance{}, fmt.Errorf("instance %q missing pinned container image", inst.InstanceID)
	}

	// Extract digest from image@sha256:... if present, and ensure agreement if both are set.
	if idx := strings.Index(inst.Image, "@sha256:"); idx >= 0 {
		embedded := strings.ToLower(strings.TrimSpace(inst.Image[idx+1:]))
		if inst.ImageDigest != "" && inst.ImageDigest != embedded {
			return Instance{}, fmt.Errorf("instance %q image_digest %q disagrees with image ref digest %q",
				inst.InstanceID, inst.ImageDigest, embedded)
		}
		inst.ImageDigest = embedded
	}
	if !IsValidSHA256Digest(inst.ImageDigest) {
		return Instance{}, fmt.Errorf("instance %q requires a pinned sha256 image_digest (got %q)", inst.InstanceID, inst.ImageDigest)
	}
	if inst.Language == "" {
		return Instance{}, fmt.Errorf("instance %q missing language (expected go, rust, typescript, or python)", inst.InstanceID)
	}
	if len(inst.FailToPass) == 0 {
		return Instance{}, fmt.Errorf("instance %q has empty FAIL_TO_PASS test list", inst.InstanceID)
	}
	if inst.WorkDir == "" {
		inst.WorkDir = "/testbed"
	}
	if inst.TimeoutSec <= 0 {
		inst.TimeoutSec = 600
	}
	return inst, nil
}

// IsValidSHA256Digest reports whether d is a canonical `sha256:<64 lowercase hex>` digest.
func IsValidSHA256Digest(d string) bool {
	return sha256DigestRe.MatchString(strings.ToLower(strings.TrimSpace(d)))
}

func detectRecordFormat(obj map[string]any, requested string) string {
	if requested != "" && requested != FormatAuto {
		return requested
	}
	if _, hasF2P := obj["f2p_tests"]; hasF2P {
		return FormatMultiSWEBench
	}
	if _, hasIssues := obj["resolved_issues"]; hasIssues {
		return FormatMultiSWEBench
	}
	if _, hasBase := obj["base"]; hasBase {
		return FormatMultiSWEBench
	}
	return FormatSWEBenchMultilingual
}

func normalizeLanguage(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "go", "golang":
		return "go"
	case "rust", "rs":
		return "rust"
	case "typescript", "ts", "tsx", "javascript", "js":
		return "typescript"
	case "python", "py":
		return "python"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func firstString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func intField(obj map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := obj[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		}
	}
	return 0
}

func parseTestList(obj map[string]any, keys ...string) ([]string, error) {
	for _, k := range keys {
		raw, exists := obj[k]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return nil, nil
			}
			var list []string
			if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
				return nil, fmt.Errorf("field %s string is not a JSON string array: %w", k, err)
			}
			return cleanStringSlice(list), nil
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("field %s contains non-string element %T", k, item)
				}
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			return out, nil
		case map[string]any:
			out := make([]string, 0, len(v))
			for testName := range v {
				if trimmed := strings.TrimSpace(testName); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			sort.Strings(out)
			return out, nil
		default:
			return nil, fmt.Errorf("field %s has unsupported type %T", k, raw)
		}
	}
	return nil, nil
}

func cleanStringSlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
