package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

const (
	// defaultBenchMaxSteps is the default per-episode step ceiling for manvibench
	// when --max-steps is not explicitly set. Raised from 30 to 60 so multi-file
	// and debugging tasks are not prematurely capped on local models.
	defaultBenchMaxSteps = 60

	preflightHTTPTimeout = 5 * time.Second
)

// PreflightConfig configures the pre-sweep confound gate.
type PreflightConfig struct {
	Provider           string
	BaseURL            string
	Runtime            local.Runtime
	ServerVersion      string
	RequestedNumCtx    int
	RequireNumCtx      bool
	ActiveHarnesses    []string
	OutDir             string
	PublishDir         string
	DisableTranscripts bool
}

// PreflightReport summarizes the verified pre-sweep health checks.
type PreflightReport struct {
	ServerSlots           int      `json:"server_slots,omitempty"`
	ServerNCtx            int      `json:"server_n_ctx,omitempty"`
	ServerVersion         string   `json:"server_version,omitempty"`
	TranscriptDirWritable bool     `json:"transcript_dir_writable"`
	Warnings              []string `json:"warnings,omitempty"`
}

// RunPreflight validates local server concurrency, server version attestation,
// num_ctx alignment/parity declarations, and transcript capture writability
// before any benchmark episodes execute.
func RunPreflight(ctx context.Context, cfg PreflightConfig) (PreflightReport, error) {
	var rep PreflightReport
	rep.ServerVersion = strings.TrimSpace(cfg.ServerVersion)

	isPublish := strings.TrimSpace(cfg.PublishDir) != ""
	isMultiHarness := len(cfg.ActiveHarnesses) >= 2

	// 1. Transcript capture & writability gate.
	if isPublish && cfg.DisableTranscripts {
		return rep, fmt.Errorf("preflight: --publish-dir requires scrubbed transcripts enabled; remove --transcripts=false so root-cause audits have NDJSON transcripts")
	}
	if !cfg.DisableTranscripts && strings.TrimSpace(cfg.OutDir) != "" {
		if err := checkTranscriptDirWritable(cfg.OutDir); err != nil {
			return rep, fmt.Errorf("preflight: transcript directory under %q is not writable: %w", cfg.OutDir, err)
		}
		rep.TranscriptDirWritable = true
	}

	// 2. Local server gates (concurrency, version attestation, num_ctx).
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), local.Name) {
		if rep.ServerVersion == "" {
			return rep, fmt.Errorf("preflight: local server version attestation is missing; pass --local-server-version <ver> or configure a server that reports its version")
		}
		if isPublish && rep.ServerVersion == unversionedServerVersion {
			return rep, fmt.Errorf("preflight: --publish-dir refuses %q local server version; pass --local-server-version <ver> or target a server that reports its version", unversionedServerVersion)
		}
		if cfg.RequireNumCtx && cfg.RequestedNumCtx <= 0 {
			return rep, fmt.Errorf("preflight: --require-num-ctx is set but --num-ctx is not declared; pass --num-ctx <tokens> to record context window parity")
		}

		if strings.TrimSpace(cfg.BaseURL) != "" {
			slots, nCtx := probeLocalServerCapacity(ctx, cfg.BaseURL)
			rep.ServerSlots = slots
			rep.ServerNCtx = nCtx

			minSlots := 1
			if isMultiHarness || isPublish {
				minSlots = 2
			}
			if slots > 0 && slots < minSlots {
				return rep, fmt.Errorf(
					"preflight: local server at %s reports only %d parallel slot (need >= %d for multi-agent/published sweeps); restart llama-server with -np 4 (or set LOCAL_PROBE_SLOTS=4 in scripts/local-model-server.sh)",
					cfg.BaseURL, slots, minSlots,
				)
			}
			if nCtx > 0 && cfg.RequestedNumCtx > 0 && nCtx < cfg.RequestedNumCtx {
				return rep, fmt.Errorf(
					"preflight: local server at %s reports n_ctx=%d which is smaller than requested --num-ctx=%d; restart the server with -c >= %d or lower --num-ctx",
					cfg.BaseURL, nCtx, cfg.RequestedNumCtx, cfg.RequestedNumCtx,
				)
			}
		}

		if cfg.RequestedNumCtx > 0 {
			var unsupported []string
			for _, h := range cfg.ActiveHarnesses {
				switch strings.ToLower(strings.TrimSpace(h)) {
				case "manvi", "manvi-cli", "opencode", "pi":
					// Supports explicit num_ctx forwarding.
				default:
					unsupported = append(unsupported, h)
				}
			}
			if len(unsupported) > 0 {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf(
					"num_ctx=%d is tracked as unsupported in parameter_parity for harness(es): %s (server default context applies)",
					cfg.RequestedNumCtx, strings.Join(unsupported, ", "),
				))
			}
		}
	}

	return rep, nil
}

func checkTranscriptDirWritable(outDir string) error {
	dir := filepath.Join(outDir, transcriptDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".preflight-write-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	if _, err := probe.WriteString("ok\n"); err != nil {
		_ = probe.Close()
		_ = os.Remove(name)
		return err
	}
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

// probeLocalServerCapacity queries llama.cpp-compatible /slots and /props
// endpoints on the server root derived from baseURL. Unknown or unsupported
// endpoints return 0 without failing so Ollama, vLLM, and non-llama.cpp servers
// are unaffected.
func probeLocalServerCapacity(ctx context.Context, baseURL string) (slots int, nCtx int) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return 0, 0
	}
	root := &url.URL{Scheme: u.Scheme, Host: u.Host}
	probeCtx, cancel := context.WithTimeout(ctx, preflightHTTPTimeout)
	defer cancel()
	client := &http.Client{Timeout: preflightHTTPTimeout}

	// 1. Probe /slots (llama-server returns a JSON array of slot objects).
	if raw, ok := preflightHTTPGetBounded(probeCtx, client, root.String()+"/slots"); ok {
		var slotList []any
		if err := json.Unmarshal(raw, &slotList); err == nil && len(slotList) > 0 {
			slots = len(slotList)
		}
	}

	// 2. Probe /props (llama-server returns total_slots and default_generation_settings.n_ctx).
	if raw, ok := preflightHTTPGetBounded(probeCtx, client, root.String()+"/props"); ok {
		var props struct {
			TotalSlots                int `json:"total_slots"`
			NCtx                      int `json:"n_ctx"`
			DefaultGenerationSettings struct {
				NCtx int `json:"n_ctx"`
			} `json:"default_generation_settings"`
		}
		if err := json.Unmarshal(raw, &props); err == nil {
			if slots == 0 && props.TotalSlots > 0 {
				slots = props.TotalSlots
			}
			if props.DefaultGenerationSettings.NCtx > 0 {
				nCtx = props.DefaultGenerationSettings.NCtx
			} else if props.NCtx > 0 {
				nCtx = props.NCtx
			}
		}
	}
	return slots, nCtx
}

func preflightHTTPGetBounded(ctx context.Context, client *http.Client, target string) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLocalProbeBytes))
	if err != nil {
		return nil, false
	}
	return raw, true
}

// PilotCalibrationConfig configures the pilot calibration gate that runs a
// small subset of tasks before a full sweep.
type PilotCalibrationConfig struct {
	MinPassRate float64
	MaxCapShare float64
}

// PilotCalibrationResult summarizes the pilot calibration check.
type PilotCalibrationResult struct {
	OK       bool     `json:"ok"`
	Total    int      `json:"total"`
	Passed   int      `json:"passed"`
	PassRate float64  `json:"pass_rate"`
	Capped   int      `json:"capped"`
	CapShare float64  `json:"cap_share"`
	Reasons  []string `json:"reasons,omitempty"`
}

// EvaluatePilotCalibration checks whether the pilot episodes clear the
// configured minimum pass-rate floor and maximum max_steps cap-share ceiling.
func EvaluatePilotCalibration(rows []EpisodeRow, cfg PilotCalibrationConfig) PilotCalibrationResult {
	res := PilotCalibrationResult{
		OK:    true,
		Total: len(rows),
	}
	if len(rows) == 0 {
		return res
	}
	for _, r := range rows {
		if r.Passed {
			res.Passed++
		}
		if r.StopReason == "max_steps" {
			res.Capped++
		}
	}
	res.PassRate = float64(res.Passed) / float64(res.Total)
	res.CapShare = float64(res.Capped) / float64(res.Total)

	if cfg.MinPassRate > 0 && res.PassRate < cfg.MinPassRate {
		res.OK = false
		res.Reasons = append(res.Reasons, fmt.Sprintf(
			"pass_rate_floor_collapse: pilot pass rate %.1f%% (%d/%d) is below minimum floor %.1f%%",
			res.PassRate*100, res.Passed, res.Total, cfg.MinPassRate*100,
		))
	}
	if cfg.MaxCapShare > 0 && res.CapShare > cfg.MaxCapShare {
		res.OK = false
		res.Reasons = append(res.Reasons, fmt.Sprintf(
			"max_steps_cap_exceeded: pilot max_steps cap share %.1f%% (%d/%d) exceeds ceiling %.1f%%",
			res.CapShare*100, res.Capped, res.Total, cfg.MaxCapShare*100,
		))
	}
	return res
}
