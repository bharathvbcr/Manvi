package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
)

const (
	defaultBootstrapSamples = 10000
	defaultBootstrapAlpha   = 0.05
	defaultBootstrapSeed    = uint64(0)
)

// BootstrapCI holds a repeat-weighted percentile bootstrap confidence interval
// matching bench/mh/stats.py:bootstrap_ci and ci_degeneracy semantics.
// Mean, Lo, and Hi are pointers so missing/unmeasurable statistics serialize as
// JSON null rather than NaN or fabricated zeros.
type BootstrapCI struct {
	Mean       *float64 `json:"mean"`
	Lo         *float64 `json:"lo"`
	Hi         *float64 `json:"hi"`
	NRepeats   int      `json:"n_repeats"`
	NUsable    int      `json:"n_usable"`
	Degenerate string   `json:"degenerate,omitempty"`
}

// PairedHarnessDelta holds repeat-paired bootstrap 95% CIs for the difference
// (reference - comparator) between two active harnesses.
type PairedHarnessDelta struct {
	Harness           string       `json:"harness"`
	Reference         string       `json:"reference"`
	NRepeats          int          `json:"n_repeats"`
	PassRateDelta     BootstrapCI  `json:"pass_rate_delta"`
	PromptTokensDelta *BootstrapCI `json:"prompt_tokens_delta"`
	OutputTokensDelta *BootstrapCI `json:"output_tokens_delta"`
	WallSDelta        *BootstrapCI `json:"wall_s_delta"`
	ToolErrorsDelta   *BootstrapCI `json:"tool_errors_delta"`
	Verdict           string       `json:"verdict"`
}

// NoiseFloor summarizes the finite-sample resolution and minimum-detectable
// pass-rate delta at 95% confidence for a head-to-head run.
type NoiseFloor struct {
	NRepeats             int     `json:"n_repeats"`
	NTasks               int     `json:"n_tasks"`
	TotalEpisodes        int     `json:"total_episodes"`
	BaselinePassRate     float64 `json:"baseline_pass_rate"`
	SingleEpisodeStep    float64 `json:"single_episode_step"`
	MinDetectableDelta95 float64 `json:"min_detectable_delta_95"`
	Note                 string  `json:"note"`
}

type repeatPassCount struct {
	passed int
	scored int
}

type repeatMetricMean struct {
	mean   float64
	scored int
}

func asStrictInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

// isStarvedEpisode matches bench/mh/runtime.py:is_starved_episode: honors an
// explicit starved_serving boolean first, and falls back to strict non-null
// measured-zero first-turn timeout detection only when the field is absent
// (legacy episode files).
func isStarvedEpisode(row map[string]any) bool {
	if row == nil {
		return false
	}
	if explicit, ok := row["starved_serving"].(bool); ok {
		return explicit
	}
	outTok, hasOut := asStrictInt(row["output_tokens"])
	steps, hasSteps := asStrictInt(row["steps"])
	if !hasOut || !hasSteps {
		return false
	}
	if outTok > 0 {
		return false
	}
	if steps > 1 {
		return false
	}
	stop := asString(row["stop_reason"])
	var errParts []string
	if rawErrs, ok := row["errors"].([]any); ok {
		for _, e := range rawErrs {
			errParts = append(errParts, fmt.Sprint(e))
		}
	} else if strErrs, ok := row["errors"].([]string); ok {
		errParts = append(errParts, strErrs...)
	}
	blob := strings.ToLower(stop + " " + strings.Join(errParts, " "))
	return stop == "wall_timeout" || strings.Contains(blob, "timed out") || strings.Contains(blob, "timeouterror")
}

// usableRows leaves out starved episodes and those the benchmark cut off: they say nothing
// about the agent.
func usableRows(rows []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		if !isStarvedEpisode(r) && r["stop_reason"] != stopCutOff {
			out = append(out, r)
		}
	}
	return out
}

func passCountsByRepeat(rows []map[string]any) map[int]repeatPassCount {
	by := map[int]repeatPassCount{}
	for _, r := range usableRows(rows) {
		rep := asInt(r["rep"])
		rec := by[rep]
		rec.scored++
		if passed, _ := r["passed"].(bool); passed {
			rec.passed++
		}
		by[rep] = rec
	}
	return by
}

// metricMeansByRepeat matches bench/mh/stats.py:metric_means_by_repeat.
// Returns (nil, false) when any usable row omits field or has a nil/null value,
// distinguishing unrecorded metrics from measured zeros.
func metricMeansByRepeat(rows []map[string]any, field string) (map[int]repeatMetricMean, bool) {
	usable := usableRows(rows)
	if len(usable) == 0 {
		return map[int]repeatMetricMean{}, true
	}
	type acc struct {
		sum float64
		n   int
	}
	by := map[int]*acc{}
	for _, r := range usable {
		raw, exists := r[field]
		if !exists || raw == nil {
			return nil, false
		}
		val, ok := asFiniteFloat(raw)
		if !ok {
			return nil, false
		}
		rep := asInt(r["rep"])
		rec := by[rep]
		if rec == nil {
			rec = &acc{}
			by[rep] = rec
		}
		rec.sum += val
		rec.n++
	}
	out := make(map[int]repeatMetricMean, len(by))
	for rep, rec := range by {
		out[rep] = repeatMetricMean{mean: rec.sum / float64(rec.n), scored: rec.n}
	}
	return out, true
}

func asFiniteFloat(v any) (float64, bool) {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case float32:
		f = float64(n)
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case uint64:
		f = float64(n)
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func sortedIntKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

func weightedMean(xs, weights []float64) float64 {
	if len(xs) == 0 {
		return math.NaN()
	}
	var num, den float64
	for i, x := range xs {
		w := 1.0
		if len(weights) == len(xs) {
			w = weights[i]
		}
		num += w * x
		den += w
	}
	if den <= 0 {
		return math.NaN()
	}
	return num / den
}

// ciDegeneracy matches bench/mh/stats.py:ci_degeneracy rules and messages.
func ciDegeneracy(xs []float64) string {
	n := len(xs)
	if n == 0 {
		return "no repeats: there is no interval"
	}
	if n == 1 {
		return "single repeat: lo and hi are the point estimate, not a bootstrap interval"
	}
	first := xs[0]
	allEqual := true
	for _, x := range xs[1:] {
		if x != first {
			allEqual = false
			break
		}
	}
	if allEqual {
		return fmt.Sprintf("no observed variance across %d repeats (every repeat %g): the interval is zero-width because the estimator has no spread to resample, not because the estimate is certain", n, first)
	}
	return ""
}

func floatPtr(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	c := v
	return &c
}

// ComputeBootstrapCI computes a deterministic repeat-weighted percentile
// bootstrap confidence interval matching bench/mh/stats.py:bootstrap_ci.
func ComputeBootstrapCI(xs, weights []float64, nUsable int, nBoot int, alpha float64, seed uint64) BootstrapCI {
	n := len(xs)
	if n == 0 {
		return BootstrapCI{
			NRepeats:   0,
			NUsable:    nUsable,
			Degenerate: ciDegeneracy(xs),
		}
	}
	ws := make([]float64, n)
	if len(weights) == n {
		copy(ws, weights)
	} else {
		for i := range ws {
			ws[i] = 1.0
		}
	}
	m := weightedMean(xs, ws)
	degen := ciDegeneracy(xs)
	if n == 1 {
		return BootstrapCI{
			Mean:       floatPtr(m),
			Lo:         floatPtr(m),
			Hi:         floatPtr(m),
			NRepeats:   1,
			NUsable:    nUsable,
			Degenerate: degen,
		}
	}
	if nBoot <= 0 {
		nBoot = defaultBootstrapSamples
	}
	if alpha <= 0 || alpha >= 1 {
		alpha = defaultBootstrapAlpha
	}
	wx := make([]float64, n)
	for i := range xs {
		wx[i] = ws[i] * xs[i]
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // deterministic statistical bootstrap, not cryptographic
	boots := make([]float64, nBoot)
	for b := range nBoot {
		var num, den float64
		for range n {
			i := rng.IntN(n)
			num += wx[i]
			den += ws[i]
		}
		if den > 0 {
			boots[b] = num / den
		} else {
			boots[b] = math.NaN()
		}
	}
	sort.Float64s(boots)
	loIdx := int((alpha / 2.0) * float64(nBoot))
	hiIdx := int((1.0 - alpha/2.0) * float64(nBoot))
	if hiIdx >= nBoot {
		hiIdx = nBoot - 1
	}
	return BootstrapCI{
		Mean:       floatPtr(m),
		Lo:         floatPtr(boots[loIdx]),
		Hi:         floatPtr(boots[hiIdx]),
		NRepeats:   n,
		NUsable:    nUsable,
		Degenerate: degen,
	}
}

func computePassRateCI(rows []map[string]any) BootstrapCI {
	counts := passCountsByRepeat(rows)
	reps := sortedIntKeys(counts)
	xs := make([]float64, 0, len(reps))
	ws := make([]float64, 0, len(reps))
	totalUsable := 0
	for _, rep := range reps {
		c := counts[rep]
		if c.scored <= 0 {
			continue
		}
		xs = append(xs, float64(c.passed)/float64(c.scored))
		ws = append(ws, float64(c.scored))
		totalUsable += c.scored
	}
	return ComputeBootstrapCI(xs, ws, totalUsable, defaultBootstrapSamples, defaultBootstrapAlpha, defaultBootstrapSeed)
}

func computeMetricCI(rows []map[string]any, field string) *BootstrapCI {
	byRep, ok := metricMeansByRepeat(rows, field)
	if !ok || len(byRep) == 0 {
		return nil
	}
	reps := sortedIntKeys(byRep)
	xs := make([]float64, 0, len(reps))
	ws := make([]float64, 0, len(reps))
	totalUsable := 0
	for _, rep := range reps {
		m := byRep[rep]
		xs = append(xs, m.mean)
		ws = append(ws, float64(m.scored))
		totalUsable += m.scored
	}
	ci := ComputeBootstrapCI(xs, ws, totalUsable, defaultBootstrapSamples, defaultBootstrapAlpha, defaultBootstrapSeed)
	return &ci
}

func computePairedMetricDelta(refRows, compRows []map[string]any, field string) *BootstrapCI {
	refByRep, refOK := metricMeansByRepeat(refRows, field)
	compByRep, compOK := metricMeansByRepeat(compRows, field)
	if !refOK || !compOK || len(refByRep) == 0 || len(compByRep) == 0 {
		return nil
	}
	reps := sortedIntKeys(refByRep)
	var xs, ws []float64
	totalUsable := 0
	for _, rep := range reps {
		rm := refByRep[rep]
		cm, ok := compByRep[rep]
		if !ok {
			continue
		}
		w := min(rm.scored, cm.scored)
		xs = append(xs, rm.mean-cm.mean)
		ws = append(ws, float64(w))
		totalUsable += w
	}
	if len(xs) == 0 {
		return nil
	}
	ci := ComputeBootstrapCI(xs, ws, totalUsable, defaultBootstrapSamples, defaultBootstrapAlpha, defaultBootstrapSeed)
	return &ci
}

// selectReferenceHarness picks the active Manvi reference arm for paired
// comparisons: "manvi" when available with rows, falling back to "manvi-cli".
func selectReferenceHarness(harnesses []HarnessSummaryStats, rowsByHarness map[string][]map[string]any) string {
	for _, candidate := range []string{"manvi", "manvi-cli"} {
		if len(rowsByHarness[candidate]) == 0 {
			continue
		}
		for _, h := range harnesses {
			if h.Available && h.Harness == candidate {
				return candidate
			}
		}
	}
	return ""
}

func computeSinglePairDelta(reference, comparator string, refRows, compRows []map[string]any) PairedHarnessDelta {
	refCounts := passCountsByRepeat(refRows)
	refReps := sortedIntKeys(refCounts)
	compCounts := passCountsByRepeat(compRows)

	var deltas, weights []float64
	totalUsable := 0
	for _, rep := range refReps {
		rc := refCounts[rep]
		cc, ok := compCounts[rep]
		if !ok || rc.scored <= 0 || cc.scored <= 0 {
			continue
		}
		refRate := float64(rc.passed) / float64(rc.scored)
		compRate := float64(cc.passed) / float64(cc.scored)
		w := min(rc.scored, cc.scored)
		deltas = append(deltas, refRate-compRate)
		weights = append(weights, float64(w))
		totalUsable += w
	}
	passCI := ComputeBootstrapCI(deltas, weights, totalUsable, defaultBootstrapSamples, defaultBootstrapAlpha, defaultBootstrapSeed)
	verdict := pairedDeltaVerdict(reference, passCI)

	return PairedHarnessDelta{
		Harness:           comparator,
		Reference:         reference,
		NRepeats:          passCI.NRepeats,
		PassRateDelta:     passCI,
		PromptTokensDelta: computePairedMetricDelta(refRows, compRows, "prompt_tokens"),
		OutputTokensDelta: computePairedMetricDelta(refRows, compRows, "output_tokens"),
		WallSDelta:        computePairedMetricDelta(refRows, compRows, "wall_s"),
		ToolErrorsDelta:   computePairedMetricDelta(refRows, compRows, "tool_errors"),
		Verdict:           verdict,
	}
}

// ComputePairedDeltas computes repeat-paired bootstrap 95% CIs for pass rate,
// token, wall-clock, and tool-error deltas (reference - comparator). When
// reference is non-empty, it compares reference against every other available
// harness (falling back from "manvi" to "manvi-cli" when "manvi" has no rows).
// When reference is empty, it computes all ordered pairs (i < j) across active
// available harnesses.
func ComputePairedDeltas(reference string, harnesses []HarnessSummaryStats, rowsByHarness map[string][]map[string]any) []PairedHarnessDelta {
	if reference != "" {
		if reference == "manvi" && len(rowsByHarness["manvi"]) == 0 && len(rowsByHarness["manvi-cli"]) > 0 {
			reference = selectReferenceHarness(harnesses, rowsByHarness)
		}
		refRows, hasRef := rowsByHarness[reference]
		if !hasRef || len(refRows) == 0 {
			return nil
		}
		var out []PairedHarnessDelta
		for _, h := range harnesses {
			if !h.Available || h.Harness == reference {
				continue
			}
			out = append(out, computeSinglePairDelta(reference, h.Harness, refRows, rowsByHarness[h.Harness]))
		}
		return out
	}

	active := make([]HarnessSummaryStats, 0, len(harnesses))
	for _, h := range harnesses {
		if !h.Available || len(rowsByHarness[h.Harness]) == 0 {
			continue
		}
		active = append(active, h)
	}
	if len(active) < 2 {
		return nil
	}
	var out []PairedHarnessDelta
	for i := 0; i < len(active); i++ {
		ref := active[i].Harness
		refRows := rowsByHarness[ref]
		for j := i + 1; j < len(active); j++ {
			comp := active[j].Harness
			out = append(out, computeSinglePairDelta(ref, comp, refRows, rowsByHarness[comp]))
		}
	}
	return out
}

func pairedDeltaVerdict(reference string, ci BootstrapCI) string {
	if ci.Degenerate != "" || ci.Lo == nil || ci.Hi == nil {
		return "degenerate"
	}
	if *ci.Lo > 0 {
		if reference == "manvi" {
			return "manvi_better"
		}
		return "reference_better"
	}
	if *ci.Hi < 0 {
		return "comparator_better"
	}
	return "indistinguishable"
}

// ComputeNoiseFloor estimates the minimum-detectable pass-rate delta at 95%
// confidence for a grid of (nRepeats x nTasks) episodes.
func ComputeNoiseFloor(nRepeats, nTasks int, harnesses []HarnessSummaryStats) *NoiseFloor {
	if nRepeats <= 0 || nTasks <= 0 {
		return nil
	}
	total := nRepeats * nTasks
	step := 1.0 / float64(total)

	baselineP := math.NaN()
	manviCLIP := math.NaN()
	var rates []float64
	for _, h := range harnesses {
		if !h.Available || h.PassRateCI == nil || h.PassRateCI.Mean == nil {
			continue
		}
		rates = append(rates, *h.PassRateCI.Mean)
		switch h.Harness {
		case "manvi":
			baselineP = *h.PassRateCI.Mean
		case "manvi-cli":
			manviCLIP = *h.PassRateCI.Mean
		}
	}
	if math.IsNaN(baselineP) && !math.IsNaN(manviCLIP) {
		baselineP = manviCLIP
	}
	if math.IsNaN(baselineP) && len(rates) > 0 {
		sort.Float64s(rates)
		baselineP = rates[len(rates)/2]
	}
	if math.IsNaN(baselineP) {
		baselineP = 0.5
	}

	// For saturated cells (p=0 or p=1), use conservative p=0.5 so the
	// finite-sample noise floor is never reported as 0.
	pForSE := baselineP
	if pForSE <= 0 || pForSE >= 1 {
		pForSE = 0.5
	}
	mde := 1.96 * math.Sqrt(2.0*pForSE*(1.0-pForSE)/float64(total))
	if mde < step {
		mde = step
	}
	if mde > 1.0 {
		mde = 1.0
	}
	return &NoiseFloor{
		NRepeats:             nRepeats,
		NTasks:               nTasks,
		TotalEpisodes:        total,
		BaselinePassRate:     math.Round(baselineP*10000) / 10000,
		SingleEpisodeStep:    math.Round(step*10000) / 10000,
		MinDetectableDelta95: math.Round(mde*10000) / 10000,
		Note: fmt.Sprintf("At %d repeat(s) x %d task(s) (%d episodes/arm), a single episode flip moves pass rate by %.1f pp and the two-sided 95%% noise floor is +/-%.1f pp; smaller differences are indistinguishable from sampling noise. The floor assumes both arms pass at %.1f%%; it is higher when an arm passes more often.",
			nRepeats, nTasks, total, step*100, mde*100, pForSE*100),
	}
}
