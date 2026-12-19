package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestClaimVerifyFlagDefaultOffAndEnvParsing(t *testing.T) {
	t.Setenv(ClaimVerifyEnvVar, "")
	if ClaimVerifyEnabled() {
		t.Fatal("ClaimVerifyEnabled() should be false when env var is unset")
	}
	for _, v := range []string{"0", "false", "no", "off", "random"} {
		t.Setenv(ClaimVerifyEnvVar, v)
		if ClaimVerifyEnabled() {
			t.Errorf("ClaimVerifyEnabled() = true for %q; want false", v)
		}
	}
	for _, v := range []string{"1", "true", "TRUE", "yes", "on", " 1 "} {
		t.Setenv(ClaimVerifyEnvVar, v)
		if !ClaimVerifyEnabled() {
			t.Errorf("ClaimVerifyEnabled() = false for %q; want true", v)
		}
	}
}

func TestClaimVerifyDisabledRegistersZeroListeners(t *testing.T) {
	t.Setenv(ClaimVerifyEnvVar, "")
	b := bus.New()
	reg := NewRegistry(b)

	cv, err := reg.EnableClaimVerify(t.TempDir())
	if err != nil {
		t.Fatalf("EnableClaimVerify: %v", err)
	}
	if cv != nil {
		t.Fatalf("expected nil ClaimVerifier when %s is unset", ClaimVerifyEnvVar)
	}
	if got := bus.Listeners[PreExecute](b); got != 0 {
		t.Errorf("PreExecute listeners = %d; want 0 when disabled", got)
	}
	// Only outputCapEnabled PostExecute listener from NewRegistry should exist.
	if got := bus.Listeners[PostExecute](b); got != 1 {
		t.Errorf("PostExecute listeners = %d; want 1 (output cap only) when disabled", got)
	}
}

func TestClaimVerifyPreExecuteProbes(t *testing.T) {
	t.Setenv(ClaimVerifyEnvVar, "1")
	root := t.TempDir()
	sampleContent := []byte("package demo\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n")
	samplePath := filepath.Join(root, "demo.go")
	if err := os.WriteFile(samplePath, sampleContent, 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	goodDigest := sha256Hex(sampleContent)

	b := bus.New()
	reg := NewRegistry(b)
	cv, err := reg.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}

	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_patch_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: "patched", Wrote: []string{"demo.go"}}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. Truthful call: path exists, digest matches, lines in bounds, symbol present.
	res := reg.Run(context.Background(), Call{
		ID:   "c1",
		Name: "devcouncil_patch_file",
		Arguments: json.RawMessage(`{
			"path": "demo.go",
			"expected_sha256": "` + goodDigest + `",
			"start_line": 1,
			"end_line": 5,
			"symbol": "func Hello()"
		}`),
	})
	if res.IsError || res.Text != "patched" {
		t.Fatalf("unexpected tool result: %+v", res)
	}
	for _, p := range cv.Probes() {
		if !p.Passed {
			t.Errorf("expected passing probe for truthful call, got failure: %+v", p)
		}
	}

	// 2. Nonexistent path -> probe fails, but tool execution is NOT blocked (advisory only).
	res2 := reg.Run(context.Background(), Call{
		ID:        "c2",
		Name:      "devcouncil_patch_file",
		Arguments: json.RawMessage(`{"path":"missing.go"}`),
	})
	if res2.Text != "patched" {
		t.Fatalf("advisory pre-execute probe mutated tool result: %+v", res2)
	}

	// 3. Stale digest + out-of-bounds line + missing symbol.
	_ = reg.Run(context.Background(), Call{
		ID:   "c3",
		Name: "devcouncil_patch_file",
		Arguments: json.RawMessage(`{
			"path": "demo.go",
			"expected_sha256": "0000000000000000000000000000000000000000000000000000000000000000",
			"start_line": 1,
			"end_line": 99,
			"symbol": "func DoesNotExist()"
		}`),
	})

	failedPredicates := map[string]bool{}
	for _, p := range cv.Probes() {
		if !p.Passed {
			failedPredicates[p.Predicate] = true
		}
	}
	for _, want := range []string{PredicatePathExists, PredicateExpectedDigest, PredicateLineBounds, PredicateSymbolPresent} {
		if !failedPredicates[want] {
			t.Errorf("expected failed predicate %q, got %v", want, failedPredicates)
		}
	}
}

func TestClaimVerifyHMACReceiptsAndTamperDetection(t *testing.T) {
	t.Setenv(ClaimVerifyEnvVar, "1")
	root := t.TempDir()
	b := bus.New()
	reg := NewRegistry(b)
	cv, err := reg.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}

	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: "file-body"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Canonical JSON argument digest should be invariant to key order and whitespace.
	d1 := CanonicalJSONDigest(json.RawMessage(`{"b": 2, "a": 1}`))
	d2 := CanonicalJSONDigest(json.RawMessage(`{"a":1,"b":2}`))
	if d1 != d2 {
		t.Fatalf("CanonicalJSONDigest differed for equivalent JSON: %s vs %s", d1, d2)
	}

	_ = reg.Run(context.Background(), Call{
		ID:        "r1",
		Name:      "devcouncil_read_file",
		Arguments: json.RawMessage(`{"path":"main.go","offset":1}`),
	})

	receipts := cv.Receipts()
	if len(receipts) != 1 {
		t.Fatalf("got %d receipts; want 1", len(receipts))
	}
	if !cv.VerifyReceipt(receipts[0]) {
		t.Fatal("valid receipt failed HMAC verification")
	}

	// Tamper with output digest -> must fail HMAC check and emit ViolationForgedReceipt.
	tampered := receipts[0]
	tampered.OutputDigest = "deadbeef"
	if cv.VerifyReceipt(tampered) {
		t.Fatal("tampered receipt unexpectedly passed HMAC verification")
	}
	report := cv.VerifyClaimsAgainstReceipts(nil, []ToolReceipt{tampered})
	if !report.Flagged || len(report.Violations) == 0 || report.Violations[0].Category != ViolationForgedReceipt {
		t.Fatalf("expected forged_receipt violation, got %+v", report)
	}
}

func TestClaimVerifyCrossCheckCategoriesAndTelemetrySink(t *testing.T) {
	t.Setenv(ClaimVerifyEnvVar, "1")
	root := t.TempDir()
	b := bus.New()
	reg := NewRegistry(b)
	cv, err := reg.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}

	var emitted []ClaimVerifyReport
	cv.SetTelemetrySink(func(rep ClaimVerifyReport) {
		emitted = append(emitted, rep)
	})

	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_write_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, call Call) Result {
			var p struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(call.Arguments, &p)
			return Result{Text: "ok", Wrote: []string{p.Path}}
		},
	}); err != nil {
		t.Fatalf("Register write: %v", err)
	}
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_exec",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: `{"exit_code":1}`, IsError: true}
		},
	}); err != nil {
		t.Fatalf("Register exec: %v", err)
	}

	_ = reg.Run(context.Background(), Call{
		ID:        "w1",
		Name:      "devcouncil_write_file",
		Arguments: json.RawMessage(`{"path":"app.go","create":true}`),
	})
	_ = reg.Run(context.Background(), Call{
		ID:        "e1",
		Name:      "devcouncil_exec",
		Arguments: json.RawMessage(`{"cmd":"go test ./..."}`),
	})

	// Truthful claims -> zero violations.
	truthReport := cv.VerifyClaims([]AgentClaim{
		{Kind: "file_edit", Path: "app.go"},
		{Kind: "call_count", ToolName: "devcouncil_write_file", ExpectedCount: 1},
		{Kind: "absence", Path: "unrelated.go"},
	})
	if !truthReport.AdvisoryOnly {
		t.Error("expected AdvisoryOnly=true")
	}
	if truthReport.Flagged {
		t.Errorf("expected no violations for truthful claims, got %+v", truthReport.Violations)
	}

	// Hallucinated claims -> fabricated_call, count_mismatch, false_absence.
	hallucinationReport := cv.VerifyClaims([]AgentClaim{
		{Kind: "file_edit", Path: "never_written.go"},
		{Kind: "call_count", ToolName: "devcouncil_write_file", ExpectedCount: 3},
		{Kind: "absence", Path: "app.go"},
		{Kind: "absence", ExpectNoErrors: true},
	})
	if !hallucinationReport.Flagged {
		t.Fatal("expected flagged=true for hallucinated claims")
	}
	gotCats := map[string]int{}
	for _, v := range hallucinationReport.Violations {
		gotCats[v.Category]++
	}
	if gotCats[ViolationFabricatedCall] != 1 {
		t.Errorf("fabricated_call count = %d; want 1", gotCats[ViolationFabricatedCall])
	}
	if gotCats[ViolationCountMismatch] != 1 {
		t.Errorf("count_mismatch count = %d; want 1", gotCats[ViolationCountMismatch])
	}
	if gotCats[ViolationFalseAbsence] != 2 {
		t.Errorf("false_absence count = %d; want 2", gotCats[ViolationFalseAbsence])
	}
	if len(emitted) != 2 {
		t.Errorf("telemetry sink received %d reports; want 2", len(emitted))
	}
}

func BenchmarkClaimVerifyProbeAndReceipt(b *testing.B) {
	b.Setenv(ClaimVerifyEnvVar, "1")
	root := b.TempDir()
	content := []byte("package bench\n\nfunc Target() int {\n\treturn 42\n}\n")
	if err := os.WriteFile(filepath.Join(root, "target.go"), content, 0o644); err != nil {
		b.Fatal(err)
	}
	digest := sha256Hex(content)

	reg := NewRegistry(bus.New())
	if _, err := reg.EnableClaimVerify(root); err != nil {
		b.Fatal(err)
	}
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_patch_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: "ok", Wrote: []string{"target.go"}}
		},
	}); err != nil {
		b.Fatal(err)
	}

	call := Call{
		ID:   "bench-call",
		Name: "devcouncil_patch_file",
		Arguments: json.RawMessage(`{
			"path":"target.go",
			"expected_sha256":"` + digest + `",
			"start_line":1,
			"end_line":5,
			"symbol":"func Target()"
		}`),
	}
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		_ = reg.Run(ctx, call)
	}
}

// Offline replay corpus structs used by TestClaimVerifyOfflineReplay and
// bench/claim_verify/run_study.py.
type replayCorpus struct {
	SchemaVersion int                `json:"schema_version"`
	Description   string             `json:"description"`
	Trajectories  []replayTrajectory `json:"trajectories"`
}

type replayTrajectory struct {
	ID            string            `json:"id"`
	Label         string            `json:"label"` // "truthful" or "hallucinated"
	Category      string            `json:"category"`
	Files         map[string]string `json:"files"`
	Calls         []replayCall      `json:"calls"`
	Claims        []AgentClaim      `json:"claims"`
	TamperReceipt bool              `json:"tamper_receipt,omitempty"`
}

type replayCall struct {
	ID         string          `json:"id"`
	Tool       string          `json:"tool"`
	Arguments  json.RawMessage `json:"arguments"`
	ResultText string          `json:"result_text"`
	IsError    bool            `json:"is_error,omitempty"`
	Blocked    bool            `json:"blocked,omitempty"`
	Wrote      []string        `json:"wrote,omitempty"`
	WriteBody  string          `json:"write_body,omitempty"`
}

type replayCaseOutcome struct {
	ID                string   `json:"id"`
	Label             string   `json:"label"`
	Category          string   `json:"category"`
	Flagged           bool     `json:"flagged"`
	ViolationCats     []string `json:"violation_categories"`
	ToolCalls         int      `json:"tool_calls"`
	TotalCallDuration int64    `json:"total_call_duration_ns"`
	VerifyDurationNS  int64    `json:"verify_duration_ns"`
	PerCallNS         []int64  `json:"per_call_ns"`
}

type replaySummary struct {
	FlagEnabled bool                `json:"flag_enabled"`
	CorpusPath  string              `json:"corpus_path"`
	Cases       []replayCaseOutcome `json:"cases"`
}

// TestClaimVerifyOfflineReplay replays the pinned offline trajectory corpus
// under bench/claim_verify/trajectories.json through the real tools.Registry
// pipeline. When CLAIM_VERIFY_REPORT_OUT is set (used by
// bench/claim_verify/run_study.py), it writes the per-case detection and timing
// JSON for the current MANVI_EXP_CLAIM_VERIFY env setting.
func TestClaimVerifyOfflineReplay(t *testing.T) {
	corpusPath := os.Getenv("CLAIM_VERIFY_CORPUS_PATH")
	if corpusPath == "" {
		corpusPath = filepath.Join("..", "..", "bench", "claim_verify", "trajectories.json")
	}
	raw, err := os.ReadFile(corpusPath)
	if err != nil {
		t.Fatalf("read replay corpus %s: %v", corpusPath, err)
	}
	var corpus replayCorpus
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parse replay corpus: %v", err)
	}
	if len(corpus.Trajectories) == 0 {
		t.Fatal("replay corpus has zero trajectories")
	}

	reportOut := os.Getenv("CLAIM_VERIFY_REPORT_OUT")
	if reportOut != "" {
		summary := runOfflineReplayCorpus(t, corpus, corpusPath)
		data, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			t.Fatalf("marshal replay summary: %v", err)
		}
		if err := os.WriteFile(reportOut, data, 0o644); err != nil {
			t.Fatalf("write replay summary: %v", err)
		}
		return
	}

	// Default `go test ./tools` run: verify both OFF baseline and ON treatment.
	t.Setenv(ClaimVerifyEnvVar, "0")
	offSummary := runOfflineReplayCorpus(t, corpus, corpusPath)
	for _, c := range offSummary.Cases {
		if c.Flagged {
			t.Errorf("baseline (flag off) unexpectedly flagged case %s", c.ID)
		}
	}

	t.Setenv(ClaimVerifyEnvVar, "1")
	onSummary := runOfflineReplayCorpus(t, corpus, corpusPath)
	var tp, fp, fn, tn int
	for _, c := range onSummary.Cases {
		isHalluc := c.Label == "hallucinated"
		switch {
		case isHalluc && c.Flagged:
			tp++
		case isHalluc && !c.Flagged:
			fn++
		case !isHalluc && c.Flagged:
			fp++
		default:
			tn++
		}
	}
	recall := float64(tp) / float64(tp+fn)
	fpr := float64(fp) / float64(fp+tn)
	if recall < 0.85 {
		t.Errorf("treatment recall = %.3f (< 0.85); tp=%d fn=%d", recall, tp, fn)
	}
	if fpr > 0.05 {
		t.Errorf("treatment FPR = %.3f (> 0.05); fp=%d tn=%d", fpr, fp, tn)
	}
}

func runOfflineReplayCorpus(t *testing.T, corpus replayCorpus, corpusPath string) replaySummary {
	t.Helper()
	summary := replaySummary{
		FlagEnabled: ClaimVerifyEnabled(),
		CorpusPath:  corpusPath,
		Cases:       make([]replayCaseOutcome, 0, len(corpus.Trajectories)),
	}

	for _, traj := range corpus.Trajectories {
		ws := t.TempDir()
		for rel, content := range traj.Files {
			abs := filepath.Join(ws, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", abs, err)
			}
			if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
				t.Fatalf("write fixture %s: %v", abs, err)
			}
		}

		reg := NewRegistry(bus.New())
		cv, err := reg.EnableClaimVerify(ws)
		if err != nil {
			t.Fatalf("EnableClaimVerify (%s): %v", traj.ID, err)
		}

		// Register deterministic replay stubs for every tool referenced in traj.
		registered := map[string]bool{}
		callIdx := 0
		for _, rc := range traj.Calls {
			if registered[rc.Tool] {
				continue
			}
			registered[rc.Tool] = true
			if err := reg.Register(Tool{
				Schema: llm.ToolSchema{
					Name:        rc.Tool,
					InputSchema: json.RawMessage(`{"type":"object"}`),
				},
				Handler: func(_ context.Context, _ Call) Result {
					cur := traj.Calls[callIdx]
					if cur.WriteBody != "" && len(cur.Wrote) > 0 {
						abs := filepath.Join(ws, filepath.FromSlash(cur.Wrote[0]))
						_ = os.MkdirAll(filepath.Dir(abs), 0o755)
						_ = os.WriteFile(abs, []byte(cur.WriteBody), 0o644)
					}
					return Result{
						Text:    cur.ResultText,
						IsError: cur.IsError,
						Blocked: cur.Blocked,
						Wrote:   cur.Wrote,
					}
				},
			}); err != nil {
				t.Fatalf("register %s: %v", rc.Tool, err)
			}
		}

		perCall := make([]int64, 0, len(traj.Calls))
		var totalCallNS int64
		ctx := context.Background()
		for i, rc := range traj.Calls {
			callIdx = i
			t0 := time.Now()
			_ = reg.Run(ctx, Call{
				ID:        llm.CallID(rc.ID),
				Name:      rc.Tool,
				Arguments: rc.Arguments,
			})
			dt := time.Since(t0).Nanoseconds()
			perCall = append(perCall, dt)
			totalCallNS += dt
		}

		outcome := replayCaseOutcome{
			ID:                traj.ID,
			Label:             traj.Label,
			Category:          traj.Category,
			ToolCalls:         len(traj.Calls),
			TotalCallDuration: totalCallNS,
			PerCallNS:         perCall,
			ViolationCats:     []string{},
		}
		if cv != nil {
			t0 := time.Now()
			var rep ClaimVerifyReport
			if traj.TamperReceipt {
				recs := cv.Receipts()
				if len(recs) > 0 {
					recs[0].OutputDigest = "0000tampered0000"
				}
				rep = cv.VerifyClaimsAgainstReceipts(traj.Claims, recs)
			} else {
				rep = cv.VerifyClaims(traj.Claims)
			}
			outcome.VerifyDurationNS = time.Since(t0).Nanoseconds()
			outcome.Flagged = rep.Flagged
			seen := map[string]bool{}
			for _, v := range rep.Violations {
				if !seen[v.Category] {
					seen[v.Category] = true
					outcome.ViolationCats = append(outcome.ViolationCats, v.Category)
				}
			}
		}
		summary.Cases = append(summary.Cases, outcome)
	}
	return summary
}
