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
	Task                   string            `json:"task"`
	Rep                    int               `json:"rep"`
	Harness                string            `json:"harness,omitempty"`
	EffectiveModel         string            `json:"effective_model,omitempty"`
	ModelMismatch          bool              `json:"model_mismatch,omitempty"`
	Seed                   *int              `json:"seed"`
	Passed                 bool              `json:"passed"`
	Finished               bool              `json:"finished"`
	ExitCode               int               `json:"exit_code,omitempty"`
	StopReason             string            `json:"stop_reason"`
	Steps                  int               `json:"steps"`
	StepsUnmeasured        bool              `json:"-"`
	ToolCalls              int               `json:"tool_calls"`
	WallS                  float64           `json:"wall_s"`
	PromptTokens           int               `json:"prompt_tokens"`
	PromptTokensUnmeasured bool              `json:"-"`
	OutputTokens           int               `json:"output_tokens"`
	OutputTokensUnmeasured bool              `json:"-"`
	CostUSD                float64           `json:"cost_usd,omitempty"`
	ToolErrors             int               `json:"tool_errors"`
	ToolCallTelemetry      ToolCallTelemetry `json:"tool_call_telemetry"`
	DevMapMode             string            `json:"devmap_mode,omitempty"`
	DevMapInvocations      int               `json:"devmap_invocations"`
	Errors                 []string          `json:"errors,omitempty"`
	Manvi                  ManviTelemetry    `json:"manvi"`
}

// MarshalJSON encodes EpisodeRow while emitting JSON null (never synthetic 0)
// for step or token counts that the driver could not observe.
func (r EpisodeRow) MarshalJSON() ([]byte, error) {
	type wireRow struct {
		Task              string            `json:"task"`
		Rep               int               `json:"rep"`
		Harness           string            `json:"harness,omitempty"`
		EffectiveModel    string            `json:"effective_model,omitempty"`
		ModelMismatch     bool              `json:"model_mismatch,omitempty"`
		Seed              *int              `json:"seed"`
		Passed            bool              `json:"passed"`
		Finished          bool              `json:"finished"`
		ExitCode          int               `json:"exit_code,omitempty"`
		StopReason        string            `json:"stop_reason"`
		Steps             *int              `json:"steps"`
		ToolCalls         int               `json:"tool_calls"`
		WallS             float64           `json:"wall_s"`
		PromptTokens      *int              `json:"prompt_tokens"`
		OutputTokens      *int              `json:"output_tokens"`
		CostUSD           float64           `json:"cost_usd,omitempty"`
		ToolErrors        int               `json:"tool_errors"`
		ToolCallTelemetry ToolCallTelemetry `json:"tool_call_telemetry"`
		DevMapMode        string            `json:"devmap_mode,omitempty"`
		DevMapInvocations int               `json:"devmap_invocations"`
		Errors            []string          `json:"errors,omitempty"`
		Manvi             ManviTelemetry    `json:"manvi"`
	}
	w := wireRow{
		Task:              r.Task,
		Rep:               r.Rep,
		Harness:           r.Harness,
		EffectiveModel:    r.EffectiveModel,
		ModelMismatch:     r.ModelMismatch,
		Seed:              r.Seed,
		Passed:            r.Passed,
		Finished:          r.Finished,
		ExitCode:          r.ExitCode,
		StopReason:        r.StopReason,
		ToolCalls:         r.ToolCalls,
		WallS:             r.WallS,
		CostUSD:           r.CostUSD,
		ToolErrors:        r.ToolErrors,
		ToolCallTelemetry: r.ToolCallTelemetry,
		DevMapMode:        r.DevMapMode,
		DevMapInvocations: r.DevMapInvocations,
		Errors:            r.Errors,
		Manvi:             r.Manvi,
	}
	if !r.StepsUnmeasured {
		v := r.Steps
		w.Steps = &v
	}
	if !r.PromptTokensUnmeasured {
		v := r.PromptTokens
		w.PromptTokens = &v
	}
	if !r.OutputTokensUnmeasured {
		v := r.OutputTokens
		w.OutputTokens = &v
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes EpisodeRow, marking null step or token counts as
// unmeasured.
func (r *EpisodeRow) UnmarshalJSON(data []byte) error {
	type wireRow struct {
		Task              string            `json:"task"`
		Rep               int               `json:"rep"`
		Harness           string            `json:"harness,omitempty"`
		EffectiveModel    string            `json:"effective_model,omitempty"`
		ModelMismatch     bool              `json:"model_mismatch,omitempty"`
		Seed              *int              `json:"seed"`
		Passed            bool              `json:"passed"`
		Finished          bool              `json:"finished"`
		ExitCode          int               `json:"exit_code,omitempty"`
		StopReason        string            `json:"stop_reason"`
		Steps             *int              `json:"steps"`
		ToolCalls         int               `json:"tool_calls"`
		WallS             float64           `json:"wall_s"`
		PromptTokens      *int              `json:"prompt_tokens"`
		OutputTokens      *int              `json:"output_tokens"`
		CostUSD           float64           `json:"cost_usd,omitempty"`
		ToolErrors        int               `json:"tool_errors"`
		ToolCallTelemetry ToolCallTelemetry `json:"tool_call_telemetry"`
		DevMapMode        string            `json:"devmap_mode,omitempty"`
		DevMapInvocations int               `json:"devmap_invocations"`
		Errors            []string          `json:"errors,omitempty"`
		Manvi             ManviTelemetry    `json:"manvi"`
	}
	var w wireRow
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*r = EpisodeRow{
		Task:                   w.Task,
		Rep:                    w.Rep,
		Harness:                w.Harness,
		EffectiveModel:         w.EffectiveModel,
		ModelMismatch:          w.ModelMismatch,
		Seed:                   w.Seed,
		Passed:                 w.Passed,
		Finished:               w.Finished,
		ExitCode:               w.ExitCode,
		StopReason:             w.StopReason,
		ToolCalls:              w.ToolCalls,
		WallS:                  w.WallS,
		CostUSD:                w.CostUSD,
		ToolErrors:             w.ToolErrors,
		ToolCallTelemetry:      w.ToolCallTelemetry,
		DevMapMode:             w.DevMapMode,
		DevMapInvocations:      w.DevMapInvocations,
		Errors:                 w.Errors,
		Manvi:                  w.Manvi,
		StepsUnmeasured:        w.Steps == nil,
		PromptTokensUnmeasured: w.PromptTokens == nil,
		OutputTokensUnmeasured: w.OutputTokens == nil,
	}
	if w.Steps != nil {
		r.Steps = *w.Steps
	}
	if w.PromptTokens != nil {
		r.PromptTokens = *w.PromptTokens
	}
	if w.OutputTokens != nil {
		r.OutputTokens = *w.OutputTokens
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
	Task         string     `json:"task"`
	N            int        `json:"n"`
	Passed       int        `json:"passed"`
	PassRate     float64    `json:"pass_rate"`
	MinOfNWallS  float64    `json:"min_of_n_wall_s"`
	WallSpread   WallSpread `json:"wall_spread"`
	ToolErrors   int        `json:"tool_errors"`
	PromptTokens int        `json:"prompt_tokens"`
	OutputTokens int        `json:"output_tokens"`
	CostUSD      float64    `json:"cost_usd,omitempty"`
}

// HarnessSummaryStats holds aggregated metrics for one harness across all tasks
// and repeats in a head-to-head run.
type HarnessSummaryStats struct {
	Harness           string                      `json:"harness"`
	Available         bool                        `json:"available"`
	Binary            string                      `json:"binary,omitempty"`
	UnavailableReason string                      `json:"unavailable_reason,omitempty"`
	N                 int                         `json:"n"`
	Passed            int                         `json:"passed"`
	PassRate          float64                     `json:"pass_rate"`
	MinOfNWallS       float64                     `json:"min_of_n_wall_s"`
	WallTotalS        float64                     `json:"wall_total_s"`
	WallSpread        WallSpread                  `json:"wall_spread"`
	ToolErrors        int                         `json:"tool_errors"`
	PromptTokens      int                         `json:"prompt_tokens"`
	OutputTokens      int                         `json:"output_tokens"`
	CostUSD           float64                     `json:"cost_usd,omitempty"`
	PerTask           map[string]TaskHarnessStats `json:"per_task,omitempty"`
}

// RoundOrder records the interleaved execution order of harnesses for one
// (task, rep) round.
type RoundOrder struct {
	Task  string   `json:"task"`
	Rep   int      `json:"rep"`
	Order []string `json:"order"`
}

// HeadToHeadReport is the complete cross-harness benchmark comparison payload
// written to summary.json (as additive fields) and rendered to report.md.
type HeadToHeadReport struct {
	Tag                string                `json:"tag"`
	ScheduleMode       string                `json:"schedule_mode"`
	Seed               int64                 `json:"seed"`
	Repeat             int                   `json:"repeat"`
	Tasks              []string              `json:"tasks"`
	ActiveHarnesses    []string              `json:"active_harnesses"`
	Unavailable        []HarnessSummaryStats `json:"unavailable_harnesses,omitempty"`
	Harnesses          []HarnessSummaryStats `json:"harnesses"`
	ExecutionOrder     []RoundOrder          `json:"execution_order,omitempty"`
	CompareSummaryPath string                `json:"compare_summary_path,omitempty"`
	CompareCommand     string                `json:"compare_command,omitempty"`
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

// WriteEpisode atomically writes one episode JSON file to outdir.
func WriteEpisode(outdir, task string, rep int, payload EpisodePayload) (string, error) {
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
		for _, ev := range log.Events() {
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
	outTokens := 0
	promptTokensMissing := false
	outTokensMissing := false
	toolCalls := 0
	toolErrors := 0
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
		if r["prompt_tokens"] == nil {
			promptTokensMissing = true
		} else {
			promptTokens += asInt(r["prompt_tokens"])
		}
		if r["output_tokens"] == nil {
			outTokensMissing = true
		} else {
			outTokens += asInt(r["output_tokens"])
		}
		toolCalls += asInt(r["tool_calls"])
		toolErrors += asInt(r["tool_errors"])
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
		toolErrPerEp   any
		toolErrPerCall any
		malformedRate  any
		fallbackRate   any
		repairRate     any
	)
	if n > 0 {
		toolErrPerEp = float64(toolErrors) / float64(n)
	}
	if toolCalls > 0 {
		toolErrPerCall = float64(toolErrors) / float64(toolCalls)
	}
	if totalAttempts := toolCalls + aggTel.MalformedCalls; totalAttempts > 0 {
		malformedRate = float64(aggTel.MalformedCalls) / float64(totalAttempts)
		fallbackRate = float64(aggTel.FallbackParses) / float64(totalAttempts)
		repairRate = float64(aggTel.ArgumentsRepaired) / float64(totalAttempts)
	}

	var promptTokensVal any = promptTokens
	if n > 0 && promptTokensMissing {
		promptTokensVal = nil
	}
	var outTokensVal any = outTokens
	if n > 0 && outTokensMissing {
		outTokensVal = nil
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
		"tool_calls":                  toolCalls,
		"tool_errors":                 toolErrors,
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
	if effModel := unanimousRowString(rows, "effective_model"); effModel != "" {
		summary["effective_model"] = effModel
	}
	if outcomes != nil {
		summary["outcomes"] = outcomes
	}
	return summary, nil
}

func unanimousRowString(rows []map[string]any, field string) string {
	var first string
	for _, r := range rows {
		val := strings.TrimSpace(asString(r[field]))
		if val == "" {
			return ""
		}
		if first == "" {
			first = val
		} else if val != first {
			return ""
		}
	}
	return first
}

// confirmedHarnessModel returns the unanimous episode model recorded on disk
// under dir, or fallback when episodes are absent or disagree.
func confirmedHarnessModel(dir, fallback string) string {
	cell, err := loadCell(dir)
	if err != nil || len(cell) == 0 {
		return fallback
	}
	var first string
	for _, ep := range cell {
		m := strings.TrimSpace(asString(ep.payload["model"]))
		if m == "" {
			return fallback
		}
		if first == "" {
			first = m
		} else if m != first {
			return fallback
		}
	}
	if first == "" {
		return fallback
	}
	return first
}

// WriteSummary derives and atomically writes summary.json in outdir.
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
		promptTok := 0
		outTok := 0
		costUSD := 0.0
		walls := make([]float64, 0, len(taskRows))
		for _, r := range taskRows {
			if b, _ := r["passed"].(bool); b {
				passed++
			}
			walls = append(walls, asFloat(r["wall_s"]))
			toolErrors += asInt(r["tool_errors"])
			promptTok += asInt(r["prompt_tokens"])
			outTok += asInt(r["output_tokens"])
			costUSD += asFloat(r["cost_usd"])
		}
		spread := ComputeWallSpread(walls)
		passRate := 0.0
		if len(taskRows) > 0 {
			passRate = round1(100.0 * float64(passed) / float64(len(taskRows)))
		}
		out[task] = TaskHarnessStats{
			Task:         task,
			N:            len(taskRows),
			Passed:       passed,
			PassRate:     passRate,
			MinOfNWallS:  spread.MinOfN,
			WallSpread:   spread,
			ToolErrors:   toolErrors,
			PromptTokens: promptTok,
			OutputTokens: outTok,
			CostUSD:      math.Round(costUSD*10000) / 10000,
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
// episode rows.
func ComputeHarnessStats(harness, binary string, rows []map[string]any) HarnessSummaryStats {
	perTask := computePerTaskStats(rows)
	passed := 0
	wallTotal := 0.0
	toolErrors := 0
	promptTok := 0
	outTok := 0
	costUSD := 0.0
	walls := make([]float64, 0, len(rows))
	for _, r := range rows {
		if b, _ := r["passed"].(bool); b {
			passed++
		}
		w := asFloat(r["wall_s"])
		wallTotal += w
		walls = append(walls, w)
		toolErrors += asInt(r["tool_errors"])
		promptTok += asInt(r["prompt_tokens"])
		outTok += asInt(r["output_tokens"])
		costUSD += asFloat(r["cost_usd"])
	}
	passRate := 0.0
	if len(rows) > 0 {
		passRate = round1(100.0 * float64(passed) / float64(len(rows)))
	}
	return HarnessSummaryStats{
		Harness:      harness,
		Available:    true,
		Binary:       binary,
		N:            len(rows),
		Passed:       passed,
		PassRate:     passRate,
		MinOfNWallS:  meanTaskMinOfN(perTask),
		WallTotalS:   round1(wallTotal),
		WallSpread:   ComputeWallSpread(walls),
		ToolErrors:   toolErrors,
		PromptTokens: promptTok,
		OutputTokens: outTok,
		CostUSD:      math.Round(costUSD*10000) / 10000,
		PerTask:      perTask,
	}
}

// RenderHeadToHeadMarkdown formats a HeadToHeadReport as a reproducible
// Markdown comparison report with summary and per-task tables.
func RenderHeadToHeadMarkdown(report HeadToHeadReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# ManviBench Head-to-Head Report (%s)\n\n", report.Tag)
	fmt.Fprintf(&b, "- **Schedule**: `%s` (seed=%d, repeat=%d)\n", report.ScheduleMode, report.Seed, report.Repeat)
	fmt.Fprintf(&b, "- **Tasks**: %s\n", strings.Join(report.Tasks, ", "))
	fmt.Fprintf(&b, "- **Active harnesses**: %s\n\n", strings.Join(report.ActiveHarnesses, ", "))

	b.WriteString("## Harness Summary\n\n")
	b.WriteString("| Harness | Status | Passed | Pass Rate | Min-of-N (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, h := range report.Harnesses {
		if !h.Available {
			// Unavailable harnesses ran nothing; they are listed under
			// "Unavailable Harnesses", never as a compared arm.
			continue
		}
		fmt.Fprintf(&b, "| %s | ok | %d/%d | %.1f%% | %.2f | %.2f / %.2f / %.2f | %.2f | %d | %.4f |\n",
			h.Harness, h.Passed, h.N, h.PassRate, h.MinOfNWallS,
			h.WallSpread.Min, h.WallSpread.Median, h.WallSpread.Max, h.WallSpread.IQR,
			h.ToolErrors, h.CostUSD)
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
				fmt.Fprintf(&b, "| %s | %s | %d/%d | %.1f%% | %.2f | %.2f | %.2f | %.2f | %d |\n",
					taskName, h.Harness, ts.Passed, ts.N, ts.PassRate,
					ts.MinOfNWallS, ts.WallSpread.Median, ts.WallSpread.Max, ts.WallSpread.IQR,
					ts.ToolErrors)
			}
		}
	}

	if len(report.Unavailable) > 0 {
		b.WriteString("\n## Unavailable Harnesses\n\n")
		for _, u := range report.Unavailable {
			fmt.Fprintf(&b, "- `%s`: %s\n", u.Harness, u.UnavailableReason)
		}
	}

	if report.CompareSummaryPath != "" || report.CompareCommand != "" {
		b.WriteString("\n## Statistical Comparison\n\n")
		b.WriteString("Paired bootstrap 95% confidence intervals, paired deltas, coverage audits, and noise-floor checks are computed by `bench/compare.py`.\n\n")
		if report.CompareSummaryPath != "" {
			fmt.Fprintf(&b, "- **Compare summary**: `%s`\n", report.CompareSummaryPath)
		}
		if report.CompareCommand != "" {
			fmt.Fprintf(&b, "- **Command**: `%s`\n", report.CompareCommand)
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
