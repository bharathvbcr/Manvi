package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

var episodeFileRe = regexp.MustCompile(`^(.+)\.rep(\d+)\.json$`)

// EpisodeRow matches the standard bench/results/ row schema read by
// bench/compare.py and bench/mh/stats.py, extended with Go-internal Manvi
// telemetry.
type EpisodeRow struct {
	Task                string            `json:"task"`
	Rep                 int               `json:"rep"`
	Harness             string            `json:"harness,omitempty"`
	Seed                *int              `json:"seed"`
	Passed              bool              `json:"passed"`
	Finished            bool              `json:"finished"`
	ExitCode            int               `json:"exit_code,omitempty"`
	StopReason          string            `json:"stop_reason"`
	Steps               int               `json:"steps"`
	StepsMissing        bool              `json:"-"`
	ToolCalls           int               `json:"tool_calls"`
	ToolCallsMissing    bool              `json:"-"`
	WallS               float64           `json:"wall_s"`
	PromptTokens        int               `json:"prompt_tokens"`
	PromptTokensMissing bool              `json:"-"`
	OutputTokens        int               `json:"output_tokens"`
	OutputTokensMissing bool              `json:"-"`
	CostUSD             float64           `json:"cost_usd,omitempty"`
	CostUSDMissing      bool              `json:"-"`
	ToolErrors          int               `json:"tool_errors"`
	ToolErrorsMissing   bool              `json:"-"`
	ToolCallTelemetry   ToolCallTelemetry `json:"tool_call_telemetry"`
	DevMapMode          string            `json:"devmap_mode,omitempty"`
	DevMapInvocations   int               `json:"devmap_invocations"`
	StarvedServing      bool              `json:"starved_serving"`
	Errors              []string          `json:"errors,omitempty"`
	Manvi               ManviTelemetry    `json:"manvi"`
}

// MarshalJSON writes null for steps, tool_calls, prompt_tokens, output_tokens,
// cost_usd, or tool_errors when marked *Missing so downstream estimators (both
// Go and bench/compare.py) distinguish unrecorded telemetry from a measured zero.
func (r EpisodeRow) MarshalJSON() ([]byte, error) {
	type wireRow struct {
		Task              string            `json:"task"`
		Rep               int               `json:"rep"`
		Harness           string            `json:"harness,omitempty"`
		Seed              *int              `json:"seed"`
		Passed            bool              `json:"passed"`
		Finished          bool              `json:"finished"`
		ExitCode          int               `json:"exit_code,omitempty"`
		StopReason        string            `json:"stop_reason"`
		Steps             *int              `json:"steps"`
		ToolCalls         *int              `json:"tool_calls"`
		WallS             float64           `json:"wall_s"`
		PromptTokens      *int              `json:"prompt_tokens"`
		OutputTokens      *int              `json:"output_tokens"`
		CostUSD           *float64          `json:"cost_usd"`
		ToolErrors        *int              `json:"tool_errors"`
		ToolCallTelemetry ToolCallTelemetry `json:"tool_call_telemetry"`
		DevMapMode        string            `json:"devmap_mode,omitempty"`
		DevMapInvocations int               `json:"devmap_invocations"`
		StarvedServing    bool              `json:"starved_serving"`
		Errors            []string          `json:"errors,omitempty"`
		Manvi             ManviTelemetry    `json:"manvi"`
	}
	w := wireRow{
		Task:              r.Task,
		Rep:               r.Rep,
		Harness:           r.Harness,
		Seed:              r.Seed,
		Passed:            r.Passed,
		Finished:          r.Finished,
		ExitCode:          r.ExitCode,
		StopReason:        r.StopReason,
		WallS:             r.WallS,
		ToolCallTelemetry: r.ToolCallTelemetry,
		DevMapMode:        r.DevMapMode,
		DevMapInvocations: r.DevMapInvocations,
		StarvedServing:    r.StarvedServing,
		Errors:            r.Errors,
		Manvi:             r.Manvi,
	}
	if !r.StepsMissing {
		v := r.Steps
		w.Steps = &v
	}
	if !r.ToolCallsMissing {
		v := r.ToolCalls
		w.ToolCalls = &v
	}
	if !r.PromptTokensMissing {
		v := r.PromptTokens
		w.PromptTokens = &v
	}
	if !r.OutputTokensMissing {
		v := r.OutputTokens
		w.OutputTokens = &v
	}
	if !r.CostUSDMissing {
		v := r.CostUSD
		w.CostUSD = &v
	}
	if !r.ToolErrorsMissing {
		v := r.ToolErrors
		w.ToolErrors = &v
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes EpisodeRow, setting *Missing when steps, tool_calls,
// prompt_tokens, output_tokens, cost_usd, or tool_errors is absent or null.
func (r *EpisodeRow) UnmarshalJSON(data []byte) error {
	type wireRow struct {
		Task              string            `json:"task"`
		Rep               int               `json:"rep"`
		Harness           string            `json:"harness,omitempty"`
		Seed              *int              `json:"seed"`
		Passed            bool              `json:"passed"`
		Finished          bool              `json:"finished"`
		ExitCode          int               `json:"exit_code,omitempty"`
		StopReason        string            `json:"stop_reason"`
		Steps             *int              `json:"steps"`
		ToolCalls         *int              `json:"tool_calls"`
		WallS             float64           `json:"wall_s"`
		PromptTokens      *int              `json:"prompt_tokens"`
		OutputTokens      *int              `json:"output_tokens"`
		CostUSD           *float64          `json:"cost_usd"`
		ToolErrors        *int              `json:"tool_errors"`
		ToolCallTelemetry ToolCallTelemetry `json:"tool_call_telemetry"`
		DevMapMode        string            `json:"devmap_mode,omitempty"`
		DevMapInvocations int               `json:"devmap_invocations"`
		StarvedServing    bool              `json:"starved_serving"`
		Errors            []string          `json:"errors,omitempty"`
		Manvi             ManviTelemetry    `json:"manvi"`
	}
	var w wireRow
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*r = EpisodeRow{
		Task:                w.Task,
		Rep:                 w.Rep,
		Harness:             w.Harness,
		Seed:                w.Seed,
		Passed:              w.Passed,
		Finished:            w.Finished,
		ExitCode:            w.ExitCode,
		StopReason:          w.StopReason,
		StepsMissing:        w.Steps == nil,
		ToolCallsMissing:    w.ToolCalls == nil,
		WallS:               w.WallS,
		PromptTokensMissing: w.PromptTokens == nil,
		OutputTokensMissing: w.OutputTokens == nil,
		CostUSDMissing:      w.CostUSD == nil,
		ToolErrorsMissing:   w.ToolErrors == nil,
		ToolCallTelemetry:   w.ToolCallTelemetry,
		DevMapMode:          w.DevMapMode,
		DevMapInvocations:   w.DevMapInvocations,
		StarvedServing:      w.StarvedServing,
		Errors:              w.Errors,
		Manvi:               w.Manvi,
	}
	if w.Steps != nil {
		r.Steps = *w.Steps
	}
	if w.ToolCalls != nil {
		r.ToolCalls = *w.ToolCalls
	}
	if w.PromptTokens != nil {
		r.PromptTokens = *w.PromptTokens
	}
	if w.OutputTokens != nil {
		r.OutputTokens = *w.OutputTokens
	}
	if w.CostUSD != nil {
		r.CostUSD = *w.CostUSD
	}
	if w.ToolErrors != nil {
		r.ToolErrors = *w.ToolErrors
	}
	return nil
}

// WallSpread summarizes wall-clock latency distribution across samples.
type WallSpread struct {
	Min    float64 `json:"min"`
	Q1     float64 `json:"q1"`
	Median float64 `json:"median"`
	Q3     float64 `json:"q3"`
	Max    float64 `json:"max"`
	IQR    float64 `json:"iqr"`
	MinOfN float64 `json:"min_of_n"`
	Count  int     `json:"count"`
}

// TaskHarnessStats holds aggregated metrics for one (harness, task) pair across
// all repeats.
type TaskHarnessStats struct {
	Task                string     `json:"task"`
	N                   int        `json:"n"`
	Passed              int        `json:"passed"`
	PassRate            float64    `json:"pass_rate"`
	MinOfNWallS         float64    `json:"min_of_n_wall_s"`
	WallSpread          WallSpread `json:"wall_spread"`
	ToolErrors          int        `json:"tool_errors"`
	ToolErrorsMissing   bool       `json:"-"`
	PromptTokens        int        `json:"prompt_tokens"`
	PromptTokensMissing bool       `json:"-"`
	OutputTokens        int        `json:"output_tokens"`
	OutputTokensMissing bool       `json:"-"`
	CostUSD             float64    `json:"cost_usd,omitempty"`
	CostUSDMissing      bool       `json:"-"`
}

type wireTaskHarnessStats struct {
	Task         string     `json:"task"`
	N            int        `json:"n"`
	Passed       int        `json:"passed"`
	PassRate     float64    `json:"pass_rate"`
	MinOfNWallS  float64    `json:"min_of_n_wall_s"`
	WallSpread   WallSpread `json:"wall_spread"`
	ToolErrors   *int       `json:"tool_errors"`
	PromptTokens *int       `json:"prompt_tokens"`
	OutputTokens *int       `json:"output_tokens"`
	CostUSD      *float64   `json:"cost_usd"`
}

// MarshalJSON writes null for tool_errors, prompt_tokens, output_tokens, or
// cost_usd when marked *Missing so downstream consumers distinguish unrecorded
// telemetry from a measured zero.
func (s TaskHarnessStats) MarshalJSON() ([]byte, error) {
	w := wireTaskHarnessStats{
		Task:        s.Task,
		N:           s.N,
		Passed:      s.Passed,
		PassRate:    s.PassRate,
		MinOfNWallS: s.MinOfNWallS,
		WallSpread:  s.WallSpread,
	}
	if !s.ToolErrorsMissing {
		v := s.ToolErrors
		w.ToolErrors = &v
	}
	if !s.PromptTokensMissing {
		v := s.PromptTokens
		w.PromptTokens = &v
	}
	if !s.OutputTokensMissing {
		v := s.OutputTokens
		w.OutputTokens = &v
	}
	if !s.CostUSDMissing {
		v := s.CostUSD
		w.CostUSD = &v
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes TaskHarnessStats, setting *Missing when tool_errors,
// prompt_tokens, output_tokens, or cost_usd is absent or null.
func (s *TaskHarnessStats) UnmarshalJSON(data []byte) error {
	var w wireTaskHarnessStats
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*s = TaskHarnessStats{
		Task:                w.Task,
		N:                   w.N,
		Passed:              w.Passed,
		PassRate:            w.PassRate,
		MinOfNWallS:         w.MinOfNWallS,
		WallSpread:          w.WallSpread,
		ToolErrorsMissing:   w.ToolErrors == nil,
		PromptTokensMissing: w.PromptTokens == nil,
		OutputTokensMissing: w.OutputTokens == nil,
		CostUSDMissing:      w.CostUSD == nil,
	}
	if w.ToolErrors != nil {
		s.ToolErrors = *w.ToolErrors
	}
	if w.PromptTokens != nil {
		s.PromptTokens = *w.PromptTokens
	}
	if w.OutputTokens != nil {
		s.OutputTokens = *w.OutputTokens
	}
	if w.CostUSD != nil {
		s.CostUSD = *w.CostUSD
	}
	return nil
}

// HarnessSummaryStats holds aggregated metrics for one harness across all tasks
// and repeats in a head-to-head run.
type HarnessSummaryStats struct {
	Harness             string                      `json:"harness"`
	Available           bool                        `json:"available"`
	Binary              string                      `json:"binary,omitempty"`
	UnavailableReason   string                      `json:"unavailable_reason,omitempty"`
	N                   int                         `json:"n"`
	NUsable             int                         `json:"n_usable"`
	NStarved            int                         `json:"n_starved"`
	NRepeats            int                         `json:"n_repeats"`
	Passed              int                         `json:"passed"`
	PassRate            float64                     `json:"pass_rate"`
	PassRateCI          *BootstrapCI                `json:"pass_rate_ci,omitempty"`
	MinOfNWallS         float64                     `json:"min_of_n_wall_s"`
	WallTotalS          float64                     `json:"wall_total_s"`
	WallSpread          WallSpread                  `json:"wall_spread"`
	ToolErrors          int                         `json:"tool_errors"`
	ToolErrorsMissing   bool                        `json:"-"`
	PromptTokens        int                         `json:"prompt_tokens"`
	PromptTokensMissing bool                        `json:"-"`
	PromptTokensCI      *BootstrapCI                `json:"prompt_tokens_ci,omitempty"`
	OutputTokens        int                         `json:"output_tokens"`
	OutputTokensMissing bool                        `json:"-"`
	OutputTokensCI      *BootstrapCI                `json:"output_tokens_ci,omitempty"`
	CostUSD             float64                     `json:"cost_usd,omitempty"`
	CostUSDMissing      bool                        `json:"-"`
	PerTask             map[string]TaskHarnessStats `json:"per_task,omitempty"`
}

type wireHarnessSummaryStats struct {
	Harness           string                      `json:"harness"`
	Available         bool                        `json:"available"`
	Binary            string                      `json:"binary,omitempty"`
	UnavailableReason string                      `json:"unavailable_reason,omitempty"`
	N                 int                         `json:"n"`
	NUsable           int                         `json:"n_usable"`
	NStarved          int                         `json:"n_starved"`
	NRepeats          int                         `json:"n_repeats"`
	Passed            int                         `json:"passed"`
	PassRate          float64                     `json:"pass_rate"`
	PassRateCI        *BootstrapCI                `json:"pass_rate_ci,omitempty"`
	MinOfNWallS       float64                     `json:"min_of_n_wall_s"`
	WallTotalS        float64                     `json:"wall_total_s"`
	WallSpread        WallSpread                  `json:"wall_spread"`
	ToolErrors        *int                        `json:"tool_errors"`
	PromptTokens      *int                        `json:"prompt_tokens"`
	PromptTokensCI    *BootstrapCI                `json:"prompt_tokens_ci,omitempty"`
	OutputTokens      *int                        `json:"output_tokens"`
	OutputTokensCI    *BootstrapCI                `json:"output_tokens_ci,omitempty"`
	CostUSD           *float64                    `json:"cost_usd"`
	PerTask           map[string]TaskHarnessStats `json:"per_task,omitempty"`
}

// MarshalJSON writes null for tool_errors, prompt_tokens, output_tokens, or
// cost_usd when marked *Missing so head_to_head.json distinguishes unrecorded
// telemetry from a measured zero.
func (s HarnessSummaryStats) MarshalJSON() ([]byte, error) {
	w := wireHarnessSummaryStats{
		Harness:           s.Harness,
		Available:         s.Available,
		Binary:            s.Binary,
		UnavailableReason: s.UnavailableReason,
		N:                 s.N,
		NUsable:           s.NUsable,
		NStarved:          s.NStarved,
		NRepeats:          s.NRepeats,
		Passed:            s.Passed,
		PassRate:          s.PassRate,
		PassRateCI:        s.PassRateCI,
		MinOfNWallS:       s.MinOfNWallS,
		WallTotalS:        s.WallTotalS,
		WallSpread:        s.WallSpread,
		PromptTokensCI:    s.PromptTokensCI,
		OutputTokensCI:    s.OutputTokensCI,
		PerTask:           s.PerTask,
	}
	if !s.ToolErrorsMissing {
		v := s.ToolErrors
		w.ToolErrors = &v
	}
	if !s.PromptTokensMissing {
		v := s.PromptTokens
		w.PromptTokens = &v
	}
	if !s.OutputTokensMissing {
		v := s.OutputTokens
		w.OutputTokens = &v
	}
	if !s.CostUSDMissing {
		v := s.CostUSD
		w.CostUSD = &v
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes HarnessSummaryStats, setting *Missing when tool_errors,
// prompt_tokens, output_tokens, or cost_usd is absent or null.
func (s *HarnessSummaryStats) UnmarshalJSON(data []byte) error {
	var w wireHarnessSummaryStats
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*s = HarnessSummaryStats{
		Harness:             w.Harness,
		Available:           w.Available,
		Binary:              w.Binary,
		UnavailableReason:   w.UnavailableReason,
		N:                   w.N,
		NUsable:             w.NUsable,
		NStarved:            w.NStarved,
		NRepeats:            w.NRepeats,
		Passed:              w.Passed,
		PassRate:            w.PassRate,
		PassRateCI:          w.PassRateCI,
		MinOfNWallS:         w.MinOfNWallS,
		WallTotalS:          w.WallTotalS,
		WallSpread:          w.WallSpread,
		ToolErrorsMissing:   w.ToolErrors == nil,
		PromptTokensMissing: w.PromptTokens == nil,
		PromptTokensCI:      w.PromptTokensCI,
		OutputTokensMissing: w.OutputTokens == nil,
		OutputTokensCI:      w.OutputTokensCI,
		CostUSDMissing:      w.CostUSD == nil,
		PerTask:             w.PerTask,
	}
	if w.ToolErrors != nil {
		s.ToolErrors = *w.ToolErrors
	}
	if w.PromptTokens != nil {
		s.PromptTokens = *w.PromptTokens
	}
	if w.OutputTokens != nil {
		s.OutputTokens = *w.OutputTokens
	}
	if w.CostUSD != nil {
		s.CostUSD = *w.CostUSD
	}
	return nil
}

// RoundOrder records the interleaved execution order of harnesses for one
// (task, rep) round.
type RoundOrder struct {
	Task  string   `json:"task"`
	Rep   int      `json:"rep"`
	Order []string `json:"order"`
}

// HeadToHeadReport is the complete cross-harness benchmark comparison payload
// written to head_to_head.json and rendered to report.md.
type HeadToHeadReport struct {
	Tag             string                `json:"tag"`
	ScheduleMode    string                `json:"schedule_mode"`
	Seed            int64                 `json:"seed"`
	Repeat          int                   `json:"repeat"`
	Tasks           []string              `json:"tasks"`
	ActiveHarnesses []string              `json:"active_harnesses"`
	HarnessDirs     map[string]string     `json:"harness_dirs,omitempty"`
	Unavailable     []HarnessSummaryStats `json:"unavailable_harnesses,omitempty"`
	Harnesses       []HarnessSummaryStats `json:"harnesses"`
	PairedDeltas    []PairedHarnessDelta  `json:"paired_deltas,omitempty"`
	NoiseFloor      *NoiseFloor           `json:"noise_floor,omitempty"`
	ExecutionOrder  []RoundOrder          `json:"execution_order,omitempty"`
}

// EpisodePayload is the JSON object written to {task}.rep{n}.json.
type EpisodePayload struct {
	Model        string          `json:"model"`
	Config       map[string]any  `json:"config"`
	Task         string          `json:"task"`
	Row          EpisodeRow      `json:"row"`
	Protocol     map[string]any  `json:"protocol"`
	Run          map[string]any  `json:"run"`
	VerifyOutput string          `json:"verify_output"`
	VerifyRecord map[string]any  `json:"verify_record,omitempty"`
	Manvi        ManviTelemetry  `json:"manvi"`
	DevMap       *DevMapMetadata `json:"devmap,omitempty"`
}

type episodeEntry struct {
	task    string
	rep     int
	path    string
	payload map[string]any
}

// EpisodeFilename returns `{task}.rep{rep}.json`.
func EpisodeFilename(task string, rep int) string {
	return fmt.Sprintf("%s.rep%d.json", task, rep)
}

// ParseEpisodeFilename extracts (task, rep, true) from `{task}.rep{rep}.json`.
func ParseEpisodeFilename(name string) (string, int, bool) {
	m := episodeFileRe.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	rep, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], rep, true
}

// WriteJSONAtomic writes v as formatted JSON to a sibling temp file, fsyncs
// the file, atomically renames it over path, and fsyncs the parent directory.
// Matches bench/mh/runtime.py:write_json_atomic.
func WriteJSONAtomic(path string, v any) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	prefix := ".tmp-episode-"
	if filepath.Base(absPath) == "summary.json" {
		prefix = ".tmp-summary-"
	}
	tmp, err := os.CreateTemp(dir, prefix+"*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		_ = tmp.Close()
		return err
	}
	raw = append(raw, '\n')
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		return err
	}
	cleanup = false

	if dfd, err := os.Open(dir); err == nil {
		_ = dfd.Sync()
		_ = dfd.Close()
	}
	return nil
}

// WriteEpisode atomically writes one episode JSON file to outdir after
// validating its protocol map against the shared protocol schema contract.
func WriteEpisode(outdir, task string, rep int, payload EpisodePayload) (string, error) {
	if err := ValidateProtocol(payload.Protocol); err != nil {
		return "", fmt.Errorf("refusing to write episode %s: %w", EpisodeFilename(task, rep), err)
	}
	path := filepath.Join(outdir, EpisodeFilename(task, rep))
	if err := WriteJSONAtomic(path, payload); err != nil {
		return "", err
	}
	return path, nil
}

// transcriptDirName is the cell subdirectory raw transcripts are written to.
const transcriptDirName = "transcripts"

// episodeTranscript carries what WriteTranscript needs from one episode: the
// session log, the settled usage, and the credential scrubber the episode's
// error samples already pass through.
type episodeTranscript struct {
	log   *session.Log
	usage llm.Usage
	scrub func(string) string
}

// writeEpisodeTranscript writes the episode's raw transcript only when the
// run opted in with --transcripts; it returns "" and writes nothing otherwise.
func writeEpisodeTranscript(cfg RunnerConfig, outdir, task string, rep int, model string, tr *episodeTranscript) (string, error) {
	if !cfg.Transcripts || tr == nil {
		return "", nil
	}
	return WriteTranscript(outdir, task, rep, model, tr.log, tr.usage, tr.scrub)
}

// WriteTranscript persists the episode's projected Manvi NDJSON event stream to
// <outdir>/transcripts/{task}.rep{rep}.ndjson so offline analyzers (such as the
// unified ergonomics CLI) can re-score runs without re-executing models.
//
// Transcripts quote tool output and model text verbatim, so every line passes
// through scrub (the episode's credential scrubber) before it is written, a
// scrubber that reports itself unarmed refuses the write, the directory is
// 0700 with a self-ignoring .gitignore, and each file is 0600.
func WriteTranscript(outdir, task string, rep int, model string, log *session.Log, usage llm.Usage, scrub func(string) string) (string, error) {
	if scrub == nil {
		return "", fmt.Errorf("write transcript %s.rep%d: no credential scrubber", task, rep)
	}
	dir := filepath.Join(outdir, transcriptDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(ignore, []byte("# Raw transcripts quote tool output verbatim; never commit them.\n*\n"), 0o600); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s.rep%d.ndjson", task, rep))
	var events []ui.Event
	events = append(events, ui.Event{
		Kind:  ui.KindSessionStart,
		At:    time.Now().UTC(),
		Model: model,
	})
	if log != nil {
		// The transcript is a record of the run, not of what scrolled past:
		// a stream attempt that failed and was retried leaves its partial
		// chunks in the log, and projecting them would splice discarded text
		// into the reply that replaced it.
		for _, ev := range session.WithoutSupersededChunks(log.Events()) {
			events = append(events, ui.Project(ev)...)
		}
	}
	events = append(events, ui.Event{
		Kind:            ui.KindUsage,
		At:              time.Now().UTC(),
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		CacheReadTokens: usage.CacheReadTokens,
	})
	var buf strings.Builder
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			return "", err
		}
		line := scrub(string(raw))
		if strings.HasPrefix(line, credentials.Withheld) {
			return "", fmt.Errorf("write transcript %s.rep%d: credential scrubber is not armed; transcript withheld", task, rep)
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		return "", err
	}
	// WriteFile keeps an existing file's mode; a rerun over an older 0644 file
	// must not leave it readable.
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// BuildSummary derives summary.json from every {task}.rep{n}.json episode on
// disk in outdir, matching bench/mh/runtime.py:build_summary so bench/compare.py
// and bench/mh/stats.py can analyze manvibench cells directly.
func BuildSummary(
	outdir string,
	model string,
	config map[string]any,
	protocol map[string]any,
	outcomes map[string]any,
) (map[string]any, error) {
	cell, err := loadCell(outdir)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0, len(cell))
	for _, ep := range cell {
		row, ok := ep.payload["row"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: episode has no row object", ep.path)
		}
		rows = append(rows, row)
	}
	if err := refuseUncovered(outdir, rows); err != nil {
		return nil, err
	}

	for _, ep := range cell {
		if m, _ := ep.payload["model"].(string); m != model {
			return nil, fmt.Errorf("%s: episode records model %q, not %q", ep.path, m, model)
		}
	}

	cfg := config
	if len(cell) > 0 {
		if firstCfg, ok := cell[0].payload["config"].(map[string]any); ok {
			if wantName, ok := config["name"].(string); ok {
				if gotName, _ := firstCfg["name"].(string); gotName != wantName {
					return nil, fmt.Errorf("%s: episodes record config %q, not %q", outdir, gotName, wantName)
				}
			}
			cfg = firstCfg
		}
	}

	proto := protocol
	if len(cell) > 0 {
		if firstProto, ok := cell[0].payload["protocol"].(map[string]any); ok {
			proto = firstProto
		}
	}

	n := len(rows)
	passed := 0
	wallTotal := 0.0
	promptTokens := 0
	promptTokensMissing := false
	outTokens := 0
	outTokensMissing := false
	toolCalls := 0
	toolCallsMissing := false
	toolErrors := 0
	toolErrorsMissing := false
	aggTel := ToolCallTelemetry{}
	devmapInvocations := 0
	devmapExercised := 0
	repSet := map[int]bool{}
	walls := make([]float64, 0, n)
	for _, r := range rows {
		if b, _ := r["passed"].(bool); b {
			passed++
		}
		w := asFloat(r["wall_s"])
		wallTotal += w
		walls = append(walls, w)
		if v, exists := r["prompt_tokens"]; exists && v == nil {
			promptTokensMissing = true
		} else {
			promptTokens += asInt(v)
		}
		if v, exists := r["output_tokens"]; exists && v == nil {
			outTokensMissing = true
		} else {
			outTokens += asInt(v)
		}
		if v, exists := r["tool_calls"]; exists && v == nil {
			toolCallsMissing = true
		} else {
			toolCalls += asInt(v)
		}
		if v, exists := r["tool_errors"]; exists && v == nil {
			toolErrorsMissing = true
		} else {
			toolErrors += asInt(v)
		}
		mergeRowToolCallTelemetry(&aggTel, r)
		inv := asInt(r["devmap_invocations"])
		devmapInvocations += inv
		if inv > 0 {
			devmapExercised++
		}
		repSet[asInt(r["rep"])] = true
	}

	perTask := computePerTaskStats(rows)
	wallSpread := ComputeWallSpread(walls)
	minOfNWallS := meanTaskMinOfN(perTask)

	reps := make([]int, 0, len(repSet))
	for rep := range repSet {
		reps = append(reps, rep)
	}
	sort.Ints(reps)
	repBounds := []int{}
	if len(reps) > 0 {
		repBounds = []int{reps[0], reps[len(reps)-1]}
	}

	passRate := 0.0
	if n > 0 {
		passRate = round1(100.0 * float64(passed) / float64(n))
	}

	var (
		promptTokensVal any = promptTokens
		outTokensVal    any = outTokens
		toolCallsVal    any = toolCalls
		toolErrorsVal   any = toolErrors
		toolErrPerEp    any
		toolErrPerCall  any
		malformedRate   any
		fallbackRate    any
		repairRate      any
	)
	if promptTokensMissing {
		promptTokensVal = nil
	}
	if outTokensMissing {
		outTokensVal = nil
	}
	if toolCallsMissing {
		toolCallsVal = nil
	}
	if toolErrorsMissing {
		toolErrorsVal = nil
	}
	if n > 0 && !toolErrorsMissing {
		toolErrPerEp = float64(toolErrors) / float64(n)
	}
	if !toolErrorsMissing && !toolCallsMissing && toolCalls > 0 {
		toolErrPerCall = float64(toolErrors) / float64(toolCalls)
	}
	effectiveToolCalls := 0
	if !toolCallsMissing {
		effectiveToolCalls = toolCalls
	}
	if totalAttempts := effectiveToolCalls + aggTel.MalformedCalls; totalAttempts > 0 {
		malformedRate = float64(aggTel.MalformedCalls) / float64(totalAttempts)
		fallbackRate = float64(aggTel.FallbackParses) / float64(totalAttempts)
		repairRate = float64(aggTel.ArgumentsRepaired) / float64(totalAttempts)
	}

	summary := map[string]any{
		"model":                       model,
		"config":                      cfg,
		"n":                           n,
		"passed":                      passed,
		"pass_rate":                   passRate,
		"wall_s":                      round1(wallTotal),
		"min_of_n_wall_s":             minOfNWallS,
		"wall_spread":                 wallSpread,
		"per_task":                    perTask,
		"prompt_tokens":               promptTokensVal,
		"output_tokens":               outTokensVal,
		"tool_calls":                  toolCallsVal,
		"tool_errors":                 toolErrorsVal,
		"tool_error_rate_per_episode": toolErrPerEp,
		"tool_error_rate_per_call":    toolErrPerCall,
		"tool_call_telemetry":         aggTel,
		"malformed_rate_per_call":     malformedRate,
		"fallback_rate_per_call":      fallbackRate,
		"repair_rate_per_call":        repairRate,
		"devmap_invocations":          devmapInvocations,
		"devmap_exercised":            devmapExercised,
		"seed_base":                   unanimousRunField(cell, "seed_base"),
		"repeat":                      unanimousRunField(cell, "repeat"),
		"rep_offset":                  unanimousRunField(cell, "rep_offset"),
		"reps":                        repBounds,
		"protocol":                    proto,
		"derived_from": map[string]any{
			"episodes": n,
			"runs":     groupRuns(cell),
		},
		"rows": rows,
	}
	if outcomes != nil {
		summary["outcomes"] = outcomes
	}
	return summary, nil
}

// WriteSummary derives and atomically writes summary.json in outdir after
// validating its protocol map against the shared protocol schema contract.
func WriteSummary(
	outdir string,
	model string,
	config map[string]any,
	protocol map[string]any,
	outcomes map[string]any,
) (map[string]any, error) {
	summary, err := BuildSummary(outdir, model, config, protocol, outcomes)
	if err != nil {
		return nil, err
	}
	summaryProto, _ := summary["protocol"].(map[string]any)
	if err := ValidateProtocol(summaryProto); err != nil {
		return nil, fmt.Errorf("refusing to write summary.json: %w", err)
	}
	if err := WriteJSONAtomic(filepath.Join(outdir, "summary.json"), summary); err != nil {
		return nil, err
	}
	return summary, nil
}

func loadCell(outdir string) ([]episodeEntry, error) {
	entries, err := os.ReadDir(outdir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: cannot list cell: %w", outdir, err)
	}
	var out []episodeEntry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		task, rep, ok := ParseEpisodeFilename(e.Name())
		if !ok {
			continue
		}
		p := filepath.Join(outdir, e.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("%s: unreadable episode: %w", p, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, fmt.Errorf("%s: invalid episode JSON: %w", p, err)
		}
		out = append(out, episodeEntry{
			task:    task,
			rep:     rep,
			path:    p,
			payload: payload,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].rep != out[j].rep {
			return out[i].rep < out[j].rep
		}
		return out[i].task < out[j].task
	})
	return out, nil
}

func refuseUncovered(outdir string, rows []map[string]any) error {
	p := filepath.Join(outdir, "summary.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("%s: existing summary is unreadable (%w); refusing to overwrite", p, err)
	}
	var old map[string]any
	if err := json.Unmarshal(raw, &old); err != nil {
		return fmt.Errorf("%s: existing summary is invalid JSON (%w); refusing to overwrite", p, err)
	}
	oldRows, ok := old["rows"].([]any)
	if !ok {
		return fmt.Errorf("%s: existing summary has no rows list; refusing to overwrite", p)
	}
	have := map[string]bool{}
	for _, r := range rows {
		key := fmt.Sprintf("%s.rep%d", asString(r["task"]), asInt(r["rep"]))
		have[key] = true
	}
	var lost []string
	for _, item := range oldRows {
		r, ok := item.(map[string]any)
		if !ok {
			continue
		}
		key := fmt.Sprintf("%s.rep%d", asString(r["task"]), asInt(r["rep"]))
		if !have[key] {
			lost = append(lost, key)
		}
	}
	if len(lost) > 0 {
		sort.Strings(lost)
		shown := lost
		suffix := ""
		if len(shown) > 5 {
			shown = shown[:5]
			suffix = " ..."
		}
		return fmt.Errorf("%s: %d recorded row(s) have no episode file on disk (%s%s); refusing to rebuild summary without them",
			p, len(lost), strings.Join(shown, ", "), suffix)
	}
	return nil
}

func unanimousRunField(cell []episodeEntry, field string) any {
	if len(cell) == 0 {
		return nil
	}
	var first any
	hasFirst := false
	for _, ep := range cell {
		runMap, _ := ep.payload["run"].(map[string]any)
		val := runMap[field]
		if !hasFirst {
			first = val
			hasFirst = true
			continue
		}
		if fmt.Sprintf("%#v", val) != fmt.Sprintf("%#v", first) {
			return nil
		}
	}
	return first
}

func groupRuns(cell []episodeEntry) []map[string]any {
	if len(cell) == 0 {
		return []map[string]any{}
	}
	type group struct {
		key   string
		value any
		count int
	}
	var order []string
	groups := map[string]*group{}
	for _, ep := range cell {
		v := ep.payload["run"]
		raw, _ := json.Marshal(v)
		k := string(raw)
		if g, ok := groups[k]; ok {
			g.count++
			continue
		}
		order = append(order, k)
		groups[k] = &group{key: k, value: v, count: 1}
	}
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		g := groups[k]
		out = append(out, map[string]any{
			"run":      g.value,
			"episodes": g.count,
		})
	}
	return out
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// ComputeWallSpread computes min, Q1, median, Q3, max, IQR (Q3-Q1), and
// min-of-N over a slice of wall-clock durations (in seconds).
func ComputeWallSpread(samples []float64) WallSpread {
	if len(samples) == 0 {
		return WallSpread{}
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	q1 := percentile(sorted, 0.25)
	med := percentile(sorted, 0.50)
	q3 := percentile(sorted, 0.75)
	return WallSpread{
		Min:    round2(sorted[0]),
		Q1:     round2(q1),
		Median: round2(med),
		Q3:     round2(q3),
		Max:    round2(sorted[len(sorted)-1]),
		IQR:    round2(q3 - q1),
		MinOfN: round2(sorted[0]),
		Count:  len(sorted),
	}
}

func percentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	idx := p * float64(n-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	frac := idx - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

func computePerTaskStats(rows []map[string]any) map[string]TaskHarnessStats {
	byTask := map[string][]map[string]any{}
	for _, r := range rows {
		task := asString(r["task"])
		byTask[task] = append(byTask[task], r)
	}
	out := make(map[string]TaskHarnessStats, len(byTask))
	for task, taskRows := range byTask {
		passed := 0
		toolErrors := 0
		toolErrorsMissing := false
		promptTok := 0
		promptTokensMissing := false
		outTok := 0
		outTokensMissing := false
		costUSD := 0.0
		costUSDMissing := false
		walls := make([]float64, 0, len(taskRows))
		for _, r := range taskRows {
			if b, _ := r["passed"].(bool); b {
				passed++
			}
			walls = append(walls, asFloat(r["wall_s"]))
			if v, ok := r["tool_errors"]; !ok || v == nil {
				toolErrorsMissing = true
			} else {
				toolErrors += asInt(v)
			}
			if v, ok := r["prompt_tokens"]; !ok || v == nil {
				promptTokensMissing = true
			} else {
				promptTok += asInt(v)
			}
			if v, ok := r["output_tokens"]; !ok || v == nil {
				outTokensMissing = true
			} else {
				outTok += asInt(v)
			}
			if v, ok := r["cost_usd"]; !ok || v == nil {
				costUSDMissing = true
			} else {
				costUSD += asFloat(v)
			}
		}
		spread := ComputeWallSpread(walls)
		passRate := 0.0
		if len(taskRows) > 0 {
			passRate = round1(100.0 * float64(passed) / float64(len(taskRows)))
		}
		out[task] = TaskHarnessStats{
			Task:                task,
			N:                   len(taskRows),
			Passed:              passed,
			PassRate:            passRate,
			MinOfNWallS:         spread.MinOfN,
			WallSpread:          spread,
			ToolErrors:          toolErrors,
			ToolErrorsMissing:   toolErrorsMissing,
			PromptTokens:        promptTok,
			PromptTokensMissing: promptTokensMissing,
			OutputTokens:        outTok,
			OutputTokensMissing: outTokensMissing,
			CostUSD:             math.Round(costUSD*10000) / 10000,
			CostUSDMissing:      costUSDMissing,
		}
	}
	return out
}

func meanTaskMinOfN(perTask map[string]TaskHarnessStats) float64 {
	if len(perTask) == 0 {
		return 0
	}
	sum := 0.0
	for _, st := range perTask {
		sum += st.MinOfNWallS
	}
	return round2(sum / float64(len(perTask)))
}

// ComputeHarnessStats builds HarnessSummaryStats for one harness from its
// episode rows. PassRate and PassRateCI share the same usableRows denominator
// (excluding serving-starved episodes), and NStarved records the excluded count.
func ComputeHarnessStats(harness, binary string, rows []map[string]any) HarnessSummaryStats {
	perTask := computePerTaskStats(rows)
	usable := usableRows(rows)
	nStarved := len(rows) - len(usable)
	passed := 0
	for _, r := range usable {
		if b, _ := r["passed"].(bool); b {
			passed++
		}
	}
	wallTotal := 0.0
	toolErrors := 0
	toolErrorsMissing := false
	promptTok := 0
	promptTokensMissing := false
	outTok := 0
	outTokensMissing := false
	costUSD := 0.0
	costUSDMissing := false
	walls := make([]float64, 0, len(rows))
	for _, r := range rows {
		w := asFloat(r["wall_s"])
		wallTotal += w
		walls = append(walls, w)
		if v, ok := r["tool_errors"]; !ok || v == nil {
			toolErrorsMissing = true
		} else {
			toolErrors += asInt(v)
		}
		if v, ok := r["prompt_tokens"]; !ok || v == nil {
			promptTokensMissing = true
		} else {
			promptTok += asInt(v)
		}
		if v, ok := r["output_tokens"]; !ok || v == nil {
			outTokensMissing = true
		} else {
			outTok += asInt(v)
		}
		if v, ok := r["cost_usd"]; !ok || v == nil {
			costUSDMissing = true
		} else {
			costUSD += asFloat(v)
		}
	}
	passRate := 0.0
	if len(usable) > 0 {
		passRate = round1(100.0 * float64(passed) / float64(len(usable)))
	}
	passCI := computePassRateCI(rows)
	promptCI := computeMetricCI(rows, "prompt_tokens")
	outputCI := computeMetricCI(rows, "output_tokens")
	return HarnessSummaryStats{
		Harness:             harness,
		Available:           true,
		Binary:              binary,
		N:                   len(rows),
		NUsable:             len(usable),
		NStarved:            nStarved,
		NRepeats:            passCI.NRepeats,
		Passed:              passed,
		PassRate:            passRate,
		PassRateCI:          &passCI,
		MinOfNWallS:         meanTaskMinOfN(perTask),
		WallTotalS:          round1(wallTotal),
		WallSpread:          ComputeWallSpread(walls),
		ToolErrors:          toolErrors,
		ToolErrorsMissing:   toolErrorsMissing,
		PromptTokens:        promptTok,
		PromptTokensMissing: promptTokensMissing,
		PromptTokensCI:      promptCI,
		OutputTokens:        outTok,
		OutputTokensMissing: outTokensMissing,
		OutputTokensCI:      outputCI,
		CostUSD:             math.Round(costUSD*10000) / 10000,
		CostUSDMissing:      costUSDMissing,
		PerTask:             perTask,
	}
}

func formatPctCI(ci *BootstrapCI) string {
	if ci == nil || ci.Mean == nil || ci.Lo == nil || ci.Hi == nil {
		return "n/a"
	}
	s := fmt.Sprintf("%.1f%% [%.1f, %.1f]", *ci.Mean*100, *ci.Lo*100, *ci.Hi*100)
	if ci.Degenerate != "" {
		s += " *"
	}
	return s
}

func formatSignedPctCI(ci BootstrapCI) string {
	if ci.Mean == nil || ci.Lo == nil || ci.Hi == nil {
		return "n/a"
	}
	s := fmt.Sprintf("%+.1f pp [%+.1f, %+.1f]", *ci.Mean*100, *ci.Lo*100, *ci.Hi*100)
	if ci.Degenerate != "" {
		s += " *"
	}
	return s
}

func formatSignedMetricCI(ci *BootstrapCI) string {
	if ci == nil || ci.Mean == nil || ci.Lo == nil || ci.Hi == nil {
		return "n/a"
	}
	s := fmt.Sprintf("%+.1f [%+.1f, %+.1f]", *ci.Mean, *ci.Lo, *ci.Hi)
	if ci.Degenerate != "" {
		s += " *"
	}
	return s
}

// RenderHeadToHeadMarkdown formats a HeadToHeadReport as a reproducible
// Markdown comparison report with bootstrap 95% CIs, paired deltas, noise
// floor, and per-task tables.
func RenderHeadToHeadMarkdown(report HeadToHeadReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# ManviBench Head-to-Head Report (%s)\n\n", report.Tag)
	fmt.Fprintf(&b, "- **Schedule**: `%s` (seed=%d, repeat=%d)\n", report.ScheduleMode, report.Seed, report.Repeat)
	fmt.Fprintf(&b, "- **Tasks**: %s\n", strings.Join(report.Tasks, ", "))
	fmt.Fprintf(&b, "- **Active harnesses**: %s\n\n", strings.Join(report.ActiveHarnesses, ", "))

	b.WriteString("## Harness Summary\n\n")
	b.WriteString("| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Min-of-N (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	hasDegenerate := false
	for _, h := range report.Harnesses {
		if !h.Available {
			// Unavailable harnesses ran nothing; they are listed under
			// "Unavailable Harnesses", never as a compared arm.
			continue
		}
		if h.PassRateCI != nil && h.PassRateCI.Degenerate != "" {
			hasDegenerate = true
		}
		denom := h.NUsable
		if denom == 0 && h.NStarved == 0 {
			denom = h.N
		}
		toolErrCell := strconv.Itoa(h.ToolErrors)
		if h.ToolErrorsMissing {
			toolErrCell = "n/a"
		}
		costCell := fmt.Sprintf("%.4f", h.CostUSD)
		if h.CostUSDMissing {
			costCell = "n/a"
		}
		fmt.Fprintf(&b, "| %s | ok | %d/%d | %d | %.1f%% | %s | %.2f | %.2f / %.2f / %.2f | %.2f | %s | %s |\n",
			h.Harness, h.Passed, denom, h.NStarved, h.PassRate, formatPctCI(h.PassRateCI), h.MinOfNWallS,
			h.WallSpread.Min, h.WallSpread.Median, h.WallSpread.Max, h.WallSpread.IQR,
			toolErrCell, costCell)
	}

	if len(report.PairedDeltas) > 0 {
		b.WriteString("\n## Paired Deltas\n\n")
		b.WriteString("Positive pass-rate delta (`reference - comparator`) favors `reference`; negative token, wall-time, or tool-error deltas mean `reference` used less.\n\n")
		b.WriteString("| Reference | Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Wall Delta (s, 95% CI) | Tool Errors Delta (95% CI) | Verdict |\n")
		b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
		for _, d := range report.PairedDeltas {
			if d.PassRateDelta.Degenerate != "" ||
				(d.PromptTokensDelta != nil && d.PromptTokensDelta.Degenerate != "") ||
				(d.OutputTokensDelta != nil && d.OutputTokensDelta.Degenerate != "") ||
				(d.WallSDelta != nil && d.WallSDelta.Degenerate != "") ||
				(d.ToolErrorsDelta != nil && d.ToolErrorsDelta.Degenerate != "") {
				hasDegenerate = true
			}
			fmt.Fprintf(&b, "| %s | %s | %d | %s | %s | %s | %s | %s | %s |\n",
				d.Reference, d.Harness, d.NRepeats, formatSignedPctCI(d.PassRateDelta),
				formatSignedMetricCI(d.PromptTokensDelta),
				formatSignedMetricCI(d.OutputTokensDelta),
				formatSignedMetricCI(d.WallSDelta),
				formatSignedMetricCI(d.ToolErrorsDelta),
				d.Verdict)
		}
	}

	if report.NoiseFloor != nil {
		nf := report.NoiseFloor
		b.WriteString("\n## Statistical Noise Floor\n\n")
		fmt.Fprintf(&b, "- **Grid**: %d repeat(s) x %d task(s) (%d episodes per arm)\n", nf.NRepeats, nf.NTasks, nf.TotalEpisodes)
		fmt.Fprintf(&b, "- **Single-episode resolution**: %.1f pp\n", nf.SingleEpisodeStep*100)
		fmt.Fprintf(&b, "- **Minimum-detectable delta (95%% CI)**: +/-%.1f pp\n", nf.MinDetectableDelta95*100)
		fmt.Fprintf(&b, "- **Interpretation**: %s\n", nf.Note)
	}

	if hasDegenerate {
		b.WriteString("\n> `*` Degenerate zero-width interval (single repeat or zero observed variance across repeats); width reflects absence of spread rather than statistical certainty.\n")
	}

	if len(report.Tasks) > 0 {
		b.WriteString("\n## Per-Task Breakdown\n\n")
		b.WriteString("| Task | Harness | Passed | Pass Rate | Min-of-N (s) | Median (s) | Max (s) | IQR (s) | Tool Errors |\n")
		b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
		for _, taskName := range report.Tasks {
			for _, h := range report.Harnesses {
				if !h.Available {
					continue
				}
				ts, ok := h.PerTask[taskName]
				if !ok {
					continue
				}
				taskToolErrCell := strconv.Itoa(ts.ToolErrors)
				if ts.ToolErrorsMissing {
					taskToolErrCell = "n/a"
				}
				fmt.Fprintf(&b, "| %s | %s | %d/%d | %.1f%% | %.2f | %.2f | %.2f | %.2f | %s |\n",
					taskName, h.Harness, ts.Passed, ts.N, ts.PassRate,
					ts.MinOfNWallS, ts.WallSpread.Median, ts.WallSpread.Max, ts.WallSpread.IQR,
					taskToolErrCell)
			}
		}
	}

	if len(report.Unavailable) > 0 {
		b.WriteString("\n## Unavailable Harnesses\n\n")
		for _, u := range report.Unavailable {
			fmt.Fprintf(&b, "- `%s`: %s\n", u.Harness, u.UnavailableReason)
		}
	}

	if len(report.ExecutionOrder) > 0 {
		b.WriteString("\n## Interleaved Execution Order\n\n")
		for _, r := range report.ExecutionOrder {
			fmt.Fprintf(&b, "- `%s` rep %d: %s\n", r.Task, r.Rep, strings.Join(r.Order, " -> "))
		}
	}

	return b.String()
}

// WriteHeadToHeadReport atomically writes report.md into outdir.
func WriteHeadToHeadReport(outdir string, report HeadToHeadReport) (string, error) {
	path := filepath.Join(outdir, "report.md")
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-report-*.md")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(RenderHeadToHeadMarkdown(report)); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		return "", err
	}
	cleanup = false
	return path, nil
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func mergeIntMap(dst *map[string]int, raw any) {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return
	}
	if *dst == nil {
		*dst = map[string]int{}
	}
	for k, v := range m {
		if n := asInt(v); n != 0 {
			(*dst)[k] += n
		}
	}
}

func mergeRowToolCallTelemetry(dst *ToolCallTelemetry, row map[string]any) {
	if dst == nil || row == nil {
		return
	}
	if raw, ok := row["tool_call_telemetry"].(map[string]any); ok {
		dst.MalformedCalls += asInt(raw["malformed_calls"])
		if asBool(raw["malformed_exhausted"]) {
			dst.MalformedExhausted = true
		}
		if dst.MalformedExhaustedReason == "" {
			if reason := asString(raw["malformed_exhausted_reason"]); reason != "" {
				dst.MalformedExhaustedReason = reason
			}
		}
		if asBool(raw["tool_surface_narrowed"]) {
			dst.ToolSurfaceNarrowed = true
		}
		dst.FallbackParses += asInt(raw["fallback_parses"])
		mergeIntMap(&dst.FallbackFormats, raw["fallback_formats"])
		dst.ArgumentsRepaired += asInt(raw["arguments_repaired"])
		dst.DuplicateIDsRefused += asInt(raw["duplicate_ids_refused"])
		dst.ReasoningReclassified += asInt(raw["reasoning_reclassified"])
		dst.PrefillDisproved += asInt(raw["prefill_disproved"])
		dst.UnknownKinds += asInt(raw["unknown_kinds"])
		dst.UnknownToolErrors += asInt(raw["unknown_tool_errors"])
		dst.DisabledToolErrors += asInt(raw["disabled_tool_errors"])
		dst.InvalidArgErrors += asInt(raw["invalid_arg_errors"])
		dst.ExecutionErrors += asInt(raw["execution_errors"])
		dst.Panicked += asInt(raw["panicked"])
		mergeIntMap(&dst.MalformedReasons, raw["malformed_reasons"])
		return
	}
	// Legacy manvibench row fallback: extract what manvi.loop recorded.
	manvi, ok := row["manvi"].(map[string]any)
	if !ok {
		return
	}
	loop, ok := manvi["loop"].(map[string]any)
	if !ok {
		return
	}
	dst.MalformedCalls += asInt(loop["malformed"])
	if asBool(loop["malformed_exhausted"]) {
		dst.MalformedExhausted = true
	}
	if dst.MalformedExhaustedReason == "" {
		if reason := asString(loop["malformed_exhausted_reason"]); reason != "" {
			dst.MalformedExhaustedReason = reason
		}
	}
	if asBool(loop["tool_surface_narrowed"]) {
		dst.ToolSurfaceNarrowed = true
	}
	dst.Panicked += asInt(loop["panicked"])
}

// Slugify produces a filesystem-safe cell directory slug matching bench/run.py.
func Slugify(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "model"
	}
	return out
}

// syntheticProviderRe mirrors SYNTHETIC_PROVIDER_RE in
// scripts/gen-benchmark-docs.mjs so manvibench refuses to publish replay,
// fixture, mock, or synthetic runs as measured results.
var (
	syntheticProviderRe = regexp.MustCompile(`(?i)(^|[^a-z])(replay|fixture|fake|mock|scripted|stub|synthetic|simulated)([^a-z]|$)`)
	publishDateRe       = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// IsSyntheticProvider reports whether provider names a replay, fixture, mock,
// or synthetic stand-in that must never be published under bench/published/.
func IsSyntheticProvider(provider string) bool {
	p := strings.TrimSpace(provider)
	if p == "" {
		return true
	}
	return syntheticProviderRe.MatchString(p)
}

// PublishedSummaryV1 matches bench/summary.schema.json (schema_version: 1).
type PublishedSummaryV1 struct {
	SchemaVersion    int                        `json:"schema_version"`
	RunID            string                     `json:"run_id"`
	RunDate          string                     `json:"run_date"`
	SessionID        string                     `json:"session_id"`
	Title            string                     `json:"title"`
	Provider         string                     `json:"provider"`
	ReportPath       string                     `json:"report_path"`
	RawPaths         []string                   `json:"raw_paths"`
	Host             string                     `json:"host,omitempty"`
	RepeatCount      int                        `json:"repeat_count"`
	Interleaved      bool                       `json:"interleaved"`
	PrimaryStatistic string                     `json:"primary_statistic"`
	Tools            map[string]PublishedToolV1 `json:"tools"`
	Corpora          []PublishedCorpusV1        `json:"corpora"`
	Metrics          []PublishedMetricV1        `json:"metrics"`
	Notes            []string                   `json:"notes,omitempty"`
}

// PublishedToolV1 describes one compared harness in PublishedSummaryV1.Tools.
type PublishedToolV1 struct {
	Label     string `json:"label"`
	Version   string `json:"version"`
	SHA256    string `json:"sha256,omitempty"`
	Interface string `json:"interface,omitempty"`
}

// PublishedCorpusV1 describes one evaluated task/corpus in PublishedSummaryV1.
type PublishedCorpusV1 struct {
	Name   string `json:"name"`
	Commit string `json:"commit,omitempty"`
	Files  *int   `json:"files,omitempty"`
}

// PublishedMetricV1 describes one spread-summarized metric row in PublishedSummaryV1.
type PublishedMetricV1 struct {
	Corpus     string   `json:"corpus"`
	Stage      string   `json:"stage"`
	Tool       string   `json:"tool"`
	Unit       string   `json:"unit"`
	N          int      `json:"n"`
	Min        float64  `json:"min"`
	Median     float64  `json:"median"`
	Max        float64  `json:"max"`
	PeakRSSMiB *float64 `json:"peak_rss_mib,omitempty"`
	StoreMiB   *float64 `json:"store_mib,omitempty"`
}

// PublishOptions supplies provenance metadata for exporting a real interleaved
// head-to-head run to bench/published/<run_id>/summary.json.
type PublishOptions struct {
	RunID            string
	RunDate          string
	SessionID        string
	Title            string
	Provider         string
	Host             string
	PrimaryStatistic string
	Model            string
	ToolVersions     map[string]string
	Notes            []string
}

func harnessDisplayLabel(harness string) string {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "manvi":
		return "MANVI (in-process)"
	case "manvi-cli":
		return "MANVI CLI"
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex CLI"
	case "opencode":
		return "OpenCode"
	case "openhands":
		return "OpenHands"
	case "swe-agent":
		return "SWE-agent"
	case "aider":
		return "Aider"
	case "pi":
		return "Pi"
	default:
		return harness
	}
}

// BuildPublishedSummaryV1 converts a completed interleaved HeadToHeadReport
// into a validated v1 manifest conforming to bench/summary.schema.json.
func BuildPublishedSummaryV1(report HeadToHeadReport, opts PublishOptions) (PublishedSummaryV1, error) {
	provider := strings.TrimSpace(opts.Provider)
	if provider == "" {
		return PublishedSummaryV1{}, fmt.Errorf("publish export requires a non-empty provider")
	}
	if IsSyntheticProvider(provider) {
		return PublishedSummaryV1{}, fmt.Errorf("refusing to publish synthetic or replay provider %q under bench/published/", provider)
	}
	if report.Repeat < 1 {
		return PublishedSummaryV1{}, fmt.Errorf("publish export requires repeat >= 1 (got %d)", report.Repeat)
	}
	if len(report.Tasks) == 0 {
		return PublishedSummaryV1{}, fmt.Errorf("publish export requires at least one evaluated task")
	}
	if len(report.ExecutionOrder) == 0 {
		return PublishedSummaryV1{}, fmt.Errorf("publish export requires an interleaved head-to-head execution order")
	}

	nowUTC := time.Now().UTC()
	runDate := strings.TrimSpace(opts.RunDate)
	if runDate == "" {
		runDate = nowUTC.Format("2006-01-02")
	}
	runID := strings.TrimSpace(opts.RunID)
	if runID == "" {
		tagPart := Slugify(report.Tag)
		if tagPart == "" {
			tagPart = "head-to-head"
		}
		runID = fmt.Sprintf("%s-%s", strings.ReplaceAll(runDate, "-", ""), tagPart)
	}
	sessionID := strings.TrimSpace(opts.SessionID)
	if sessionID == "" {
		sessionID = runID
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		if m := strings.TrimSpace(opts.Model); m != "" {
			title = fmt.Sprintf("MANVI interleaved head-to-head (%s, %s)", provider, m)
		} else {
			title = fmt.Sprintf("MANVI interleaved head-to-head (%s)", provider)
		}
	}
	primaryStat := strings.TrimSpace(opts.PrimaryStatistic)
	if primaryStat == "" {
		primaryStat = "median"
	}

	tools := make(map[string]PublishedToolV1, len(report.Harnesses))
	var activeHarnesses []HarnessSummaryStats
	for _, h := range report.Harnesses {
		if !h.Available {
			continue
		}
		activeHarnesses = append(activeHarnesses, h)
		ver := ""
		if opts.ToolVersions != nil {
			ver = strings.TrimSpace(opts.ToolVersions[h.Harness])
		}
		if ver == "" {
			ver = "unversioned"
		}
		tools[h.Harness] = PublishedToolV1{
			Label:   harnessDisplayLabel(h.Harness),
			Version: ver,
		}
	}
	if len(activeHarnesses) < 2 {
		return PublishedSummaryV1{}, fmt.Errorf("publish export requires at least 2 active compared harnesses (got %d)", len(activeHarnesses))
	}

	corpora := make([]PublishedCorpusV1, 0, len(report.Tasks))
	for _, taskName := range report.Tasks {
		corpora = append(corpora, PublishedCorpusV1{Name: taskName})
	}

	var metrics []PublishedMetricV1
	for _, taskName := range report.Tasks {
		for _, h := range activeHarnesses {
			ts, ok := h.PerTask[taskName]
			if !ok || ts.N < 1 {
				continue
			}
			metrics = append(metrics, PublishedMetricV1{
				Corpus: taskName,
				Stage:  "episode_wall",
				Tool:   h.Harness,
				Unit:   "s",
				N:      ts.N,
				Min:    ts.WallSpread.Min,
				Median: ts.WallSpread.Median,
				Max:    ts.WallSpread.Max,
			})
		}
	}

	var notes []string
	if m := strings.TrimSpace(opts.Model); m != "" {
		notes = append(notes, fmt.Sprintf("Model: %s (provider=%s, schedule=%s, repeat=%d)", m, provider, report.ScheduleMode, report.Repeat))
	}
	var passParts []string
	for _, h := range activeHarnesses {
		denom := h.NUsable
		if denom == 0 && h.NStarved == 0 {
			denom = h.N
		}
		passParts = append(passParts, fmt.Sprintf("%s=%d/%d (%.1f%%)", h.Harness, h.Passed, denom, h.PassRate))
	}
	if len(passParts) > 0 {
		notes = append(notes, "Pass rates: "+strings.Join(passParts, ", "))
	}
	for _, n := range opts.Notes {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			notes = append(notes, trimmed)
		}
	}

	manifest := PublishedSummaryV1{
		SchemaVersion:    1,
		RunID:            runID,
		RunDate:          runDate,
		SessionID:        sessionID,
		Title:            title,
		Provider:         provider,
		ReportPath:       "report.md",
		RawPaths:         []string{"head_to_head.json"},
		Host:             strings.TrimSpace(opts.Host),
		RepeatCount:      report.Repeat,
		Interleaved:      true,
		PrimaryStatistic: primaryStat,
		Tools:            tools,
		Corpora:          corpora,
		Metrics:          metrics,
		Notes:            notes,
	}
	if err := ValidatePublishedSummaryV1(manifest); err != nil {
		return PublishedSummaryV1{}, err
	}
	return manifest, nil
}

// ValidatePublishedSummaryV1 enforces the bench/summary.schema.json contract
// and synthetic-provider refusal before writing a published manifest.
func ValidatePublishedSummaryV1(m PublishedSummaryV1) error {
	if m.SchemaVersion != 1 {
		return fmt.Errorf("published manifest schema_version must be 1 (got %d)", m.SchemaVersion)
	}
	if strings.TrimSpace(m.RunID) == "" {
		return fmt.Errorf("published manifest missing run_id")
	}
	if !publishDateRe.MatchString(m.RunDate) {
		return fmt.Errorf("published manifest run_date must match YYYY-MM-DD (got %q)", m.RunDate)
	}
	if strings.TrimSpace(m.SessionID) == "" {
		return fmt.Errorf("published manifest missing session_id")
	}
	if strings.TrimSpace(m.Title) == "" {
		return fmt.Errorf("published manifest missing title")
	}
	if IsSyntheticProvider(m.Provider) {
		return fmt.Errorf("published manifest refuses synthetic or replay provider %q", m.Provider)
	}
	if strings.TrimSpace(m.ReportPath) == "" {
		return fmt.Errorf("published manifest missing report_path")
	}
	if len(m.RawPaths) == 0 {
		return fmt.Errorf("published manifest raw_paths must be non-empty")
	}
	if m.RepeatCount < 1 {
		return fmt.Errorf("published manifest repeat_count must be >= 1 (got %d)", m.RepeatCount)
	}
	if m.PrimaryStatistic != "min" && m.PrimaryStatistic != "median" {
		return fmt.Errorf("published manifest primary_statistic must be min or median (got %q)", m.PrimaryStatistic)
	}
	if len(m.Tools) == 0 {
		return fmt.Errorf("published manifest tools must be non-empty")
	}
	for id, t := range m.Tools {
		if strings.TrimSpace(t.Label) == "" || strings.TrimSpace(t.Version) == "" {
			return fmt.Errorf("published manifest tools.%s must declare non-empty label and version", id)
		}
	}
	if len(m.Corpora) == 0 {
		return fmt.Errorf("published manifest corpora must be non-empty")
	}
	if len(m.Metrics) == 0 {
		return fmt.Errorf("published manifest metrics must be non-empty")
	}
	for i, row := range m.Metrics {
		if strings.TrimSpace(row.Corpus) == "" || strings.TrimSpace(row.Stage) == "" || strings.TrimSpace(row.Tool) == "" {
			return fmt.Errorf("published manifest metrics[%d] missing corpus, stage, or tool", i)
		}
		if row.Unit != "s" && row.Unit != "ms" && row.Unit != "B_instr" {
			return fmt.Errorf("published manifest metrics[%d] unsupported unit %q", i, row.Unit)
		}
		if row.N < 1 {
			return fmt.Errorf("published manifest metrics[%d] n must be >= 1", i)
		}
		for _, v := range []float64{row.Min, row.Median, row.Max} {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return fmt.Errorf("published manifest metrics[%d] contains invalid non-negative finite number", i)
			}
		}
		if row.Min > row.Median+1e-9 || row.Median > row.Max+1e-9 {
			return fmt.Errorf("published manifest metrics[%d] violates min <= median <= max (%v, %v, %v)", i, row.Min, row.Median, row.Max)
		}
	}
	return nil
}

// ExportPublishedRun validates and writes a schema-valid v1 manifest alongside
// report.md and head_to_head.json into <publishDir>/<run_id>/.
func ExportPublishedRun(
	publishDir string,
	report HeadToHeadReport,
	headToHeadSummary map[string]any,
	opts PublishOptions,
) (string, error) {
	if strings.TrimSpace(publishDir) == "" {
		return "", fmt.Errorf("publish directory is empty")
	}
	manifest, err := BuildPublishedSummaryV1(report, opts)
	if err != nil {
		return "", err
	}
	runDir := filepath.Join(publishDir, manifest.RunID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return "", fmt.Errorf("create publish dir %q: %w", runDir, err)
	}
	if _, err := WriteHeadToHeadReport(runDir, report); err != nil {
		return "", fmt.Errorf("write published report.md: %w", err)
	}
	if headToHeadSummary != nil {
		if err := WriteJSONAtomic(filepath.Join(runDir, "head_to_head.json"), headToHeadSummary); err != nil {
			return "", fmt.Errorf("write published head_to_head.json: %w", err)
		}
	}
	summaryPath := filepath.Join(runDir, "summary.json")
	if err := WriteJSONAtomic(summaryPath, manifest); err != nil {
		return "", fmt.Errorf("write published summary.json: %w", err)
	}
	return summaryPath, nil
}
