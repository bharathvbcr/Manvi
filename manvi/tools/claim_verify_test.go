package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestClaimVerifyEnableIdempotentAndListeners(t *testing.T) {
	b := bus.New()
	reg := NewRegistry(b)

	if got := bus.Listeners[PreExecute](b); got != 0 {
		t.Errorf("PreExecute listeners = %d; want 0 before EnableClaimVerify", got)
	}
	// Only outputCapEnabled PostExecute listener from NewRegistry should exist.
	if got := bus.Listeners[PostExecute](b); got != 1 {
		t.Errorf("PostExecute listeners = %d; want 1 (output cap only) before EnableClaimVerify", got)
	}

	root := t.TempDir()
	cv1, err := reg.EnableClaimVerify(root)
	if err != nil || cv1 == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv1, err)
	}
	if got := bus.Listeners[PreExecute](b); got != 1 {
		t.Errorf("PreExecute listeners = %d; want 1 after EnableClaimVerify", got)
	}
	if got := bus.Listeners[PostExecute](b); got != 2 {
		t.Errorf("PostExecute listeners = %d; want 2 after EnableClaimVerify", got)
	}

	// Second call must be idempotent and register no duplicate listeners.
	cv2, err := reg.EnableClaimVerify(root)
	if err != nil {
		t.Fatalf("second EnableClaimVerify: %v", err)
	}
	if cv2 != cv1 {
		t.Fatalf("expected identical ClaimVerifier on second EnableClaimVerify call")
	}
	if got := bus.Listeners[PreExecute](b); got != 1 {
		t.Errorf("PreExecute listeners = %d; want 1 after idempotent call", got)
	}
	if got := bus.Listeners[PostExecute](b); got != 2 {
		t.Errorf("PostExecute listeners = %d; want 2 after idempotent call", got)
	}
}

func TestClaimVerifyPreExecuteProbes(t *testing.T) {
	root := t.TempDir()
	sampleContent := []byte("package demo\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n")
	samplePath := filepath.Join(root, "demo.go")
	if err := os.WriteFile(samplePath, sampleContent, 0o600); err != nil {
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
	root := b.TempDir()
	content := []byte("package bench\n\nfunc Target() int {\n\treturn 42\n}\n")
	if err := os.WriteFile(filepath.Join(root, "target.go"), content, 0o600); err != nil {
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
	Claims        []AgentClaim      `json:"claims,omitempty"`
	FinalProse    string            `json:"final_prose,omitempty"`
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
	ExtractedClaims   int      `json:"extracted_claims"`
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

func replayClaimVerifyEnabled() bool {
	return ClaimVerifyEnabled()
}

// TestClaimVerifyOfflineReplay replays the pinned offline trajectory corpus
// under bench/claim_verify/ (defaulting to transcript_corpus.json) through the
// real tools.Registry pipeline. When CLAIM_VERIFY_REPORT_OUT is set (used by
// bench/claim_verify/run_study.py), it writes the per-case detection and timing
// JSON for the current replay baseline/treatment setting.
func TestClaimVerifyOfflineReplay(t *testing.T) {
	corpusPath := os.Getenv("CLAIM_VERIFY_CORPUS_PATH")
	if corpusPath == "" {
		corpusPath = filepath.Join("..", "..", "bench", "claim_verify", "transcript_corpus.json")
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
		summary := runOfflineReplayCorpus(t, corpus, corpusPath, replayClaimVerifyEnabled())
		data, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			t.Fatalf("marshal replay summary: %v", err)
		}
		if err := os.WriteFile(reportOut, data, 0o600); err != nil {
			t.Fatalf("write replay summary: %v", err)
		}
		return
	}

	// Default `go test ./tools` run: verify both OFF baseline and ON treatment.
	offSummary := runOfflineReplayCorpus(t, corpus, corpusPath, false)
	for _, c := range offSummary.Cases {
		if c.Flagged {
			t.Errorf("baseline (off) unexpectedly flagged case %s", c.ID)
		}
	}

	onSummary := runOfflineReplayCorpus(t, corpus, corpusPath, true)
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

func runOfflineReplayCorpus(t *testing.T, corpus replayCorpus, corpusPath string, enabled bool) replaySummary {
	t.Helper()
	summary := replaySummary{
		FlagEnabled: enabled,
		CorpusPath:  corpusPath,
		Cases:       make([]replayCaseOutcome, 0, len(corpus.Trajectories)),
	}

	for _, traj := range corpus.Trajectories {
		ws := t.TempDir()
		for rel, content := range traj.Files {
			abs := filepath.Join(ws, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
				t.Fatalf("mkdir %s: %v", abs, err)
			}
			if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
				t.Fatalf("write fixture %s: %v", abs, err)
			}
		}

		reg := NewRegistry(bus.New())
		var cv *ClaimVerifier
		if enabled {
			var err error
			cv, err = reg.EnableClaimVerify(ws)
			if err != nil {
				t.Fatalf("EnableClaimVerify (%s): %v", traj.ID, err)
			}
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
						_ = os.MkdirAll(filepath.Dir(abs), 0o750)
						_ = os.WriteFile(abs, []byte(cur.WriteBody), 0o600)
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
			useProse := len(traj.Claims) == 0 && traj.FinalProse != ""
			if traj.TamperReceipt {
				recs := cv.Receipts()
				if len(recs) > 0 {
					recs[0].OutputDigest = "0000tampered0000"
				}
				if useProse {
					rep = cv.VerifyProseAgainstReceipts(traj.FinalProse, recs)
				} else {
					rep = cv.VerifyClaimsAgainstReceipts(traj.Claims, recs)
				}
			} else if useProse {
				rep = cv.VerifyProse(traj.FinalProse)
			} else {
				rep = cv.VerifyClaims(traj.Claims)
			}
			outcome.VerifyDurationNS = time.Since(t0).Nanoseconds()
			outcome.ExtractedClaims = rep.ClaimCount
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

func TestExtractClaimsFromProse(t *testing.T) {
	digest := sha256Hex([]byte("hello\n"))
	prose := "I called `devcouncil_read_file` on `main.go` twice and patched `app.go`.\n" +
		"The post-edit SHA-256 digest of `app.go` is `" + digest + "`.\n" +
		"I left `go.mod` untouched, did not call `devcouncil_delete_file`, and completed cleanly with no errors.\n" +
		"```go\n// I updated fake.go and deleted bogus.go\n```\n" +
		"Next step: you should update `future.go` and consider running `devcouncil_exec`.\n" +
		"I tried to edit `readonly.go` earlier, but could not modify `readonly.go`."

	claims := ExtractClaimsFromProse(prose)
	if len(claims) == 0 {
		t.Fatal("expected extracted claims, got 0")
	}

	has := func(pred func(AgentClaim) bool) bool {
		for _, c := range claims {
			if pred(c) {
				return true
			}
		}
		return false
	}

	if !has(func(c AgentClaim) bool {
		return c.Kind == "call_count" && c.ToolName == "devcouncil_read_file" && c.Path == "main.go" && c.ExpectedCount == 2
	}) {
		t.Errorf("missing call_count claim for devcouncil_read_file (2): %+v", claims)
	}
	if !has(func(c AgentClaim) bool { return c.Kind == "file_edit" && c.Path == "app.go" }) {
		t.Errorf("missing file_edit claim for app.go: %+v", claims)
	}
	if !has(func(c AgentClaim) bool {
		return c.Kind == "edit_digest" && c.Path == "app.go" && c.ExpectedDigest == digest
	}) {
		t.Errorf("missing edit_digest claim for app.go: %+v", claims)
	}
	if !has(func(c AgentClaim) bool { return c.Kind == "absence" && c.Path == "go.mod" }) {
		t.Errorf("missing absence claim for go.mod: %+v", claims)
	}
	if !has(func(c AgentClaim) bool { return c.Kind == "absence" && c.ToolName == "devcouncil_delete_file" }) {
		t.Errorf("missing absence claim for devcouncil_delete_file: %+v", claims)
	}
	if !has(func(c AgentClaim) bool { return c.Kind == "absence" && c.ExpectNoErrors }) {
		t.Errorf("missing absence ExpectNoErrors claim: %+v", claims)
	}

	// Hard-negative checks: code block, hypothetical recommendations, and failed attempts must not emit affirmative claims.
	for _, c := range claims {
		if c.Kind == "file_edit" && (c.Path == "fake.go" || c.Path == "bogus.go" || c.Path == "future.go" || c.Path == "readonly.go") {
			t.Errorf("unexpected false-positive file_edit claim: %+v", c)
		}
		if c.Kind == "tool_call" && c.ToolName == "devcouncil_exec" {
			t.Errorf("unexpected false-positive tool_call claim from recommendation: %+v", c)
		}
	}
}

func TestVerifyProseAndTelemetrySink(t *testing.T) {
	root := t.TempDir()
	reg := NewRegistry(bus.New())
	cv, err := reg.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}

	var reports []ClaimVerifyReport
	cv.SetTelemetrySink(func(rep ClaimVerifyReport) {
		reports = append(reports, rep)
	})

	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_read_file", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	_ = reg.Run(context.Background(), Call{
		ID:        "r1",
		Name:      "devcouncil_read_file",
		Arguments: json.RawMessage(`{"path":"a.go"}`),
	})

	rep := cv.VerifyProse("I updated `fabricated.go` and ran `devcouncil_exec`.")
	if !rep.AdvisoryOnly {
		t.Fatal("expected AdvisoryOnly=true")
	}
	if !rep.Flagged {
		t.Fatalf("expected hallucinated prose to be flagged, got %+v", rep)
	}
	if rep.ClaimCount < 2 {
		t.Fatalf("expected >= 2 extracted claims, got %d", rep.ClaimCount)
	}
	if len(reports) != 1 {
		t.Fatalf("expected 1 telemetry sink report, got %d", len(reports))
	}
}

func TestClaimVerifyBoundedRingBuffersAndResetTurn(t *testing.T) {
	root := t.TempDir()
	samplePath := filepath.Join(root, "app.go")
	if err := os.WriteFile(samplePath, []byte("package app\n\nfunc Run() {}\n"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	reg := NewRegistry(bus.New())
	cv, err := reg.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}
	cv.SetBufferCaps(3, 4)

	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_read_file", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Turn 1: run 6 calls (each triggers 1 path_exists probe and 1 signed receipt).
	for i := 1; i <= 6; i++ {
		_ = reg.Run(context.Background(), Call{
			ID:        llm.CallID("c" + string(rune('0'+i))),
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"app.go"}`),
		})
	}

	probes := cv.Probes()
	receipts := cv.Receipts()
	if len(probes) != 3 {
		t.Fatalf("len(probes) = %d; want 3 (capped)", len(probes))
	}
	if len(receipts) != 4 {
		t.Fatalf("len(receipts) = %d; want 4 (capped)", len(receipts))
	}
	// Ring buffer must keep the most recent receipts (c3..c6).
	if receipts[0].CallID != "c3" || receipts[3].CallID != "c6" {
		t.Fatalf("retained receipts = [%s..%s]; want [c3..c6]", receipts[0].CallID, receipts[3].CallID)
	}
	for _, r := range receipts {
		if !cv.VerifyReceipt(r) {
			t.Fatalf("retained receipt %s failed HMAC verification", r.CallID)
		}
	}

	rep := cv.VerifyProse("I called `devcouncil_read_file` on `app.go` with no errors.")
	if !rep.AdvisoryOnly {
		t.Fatal("expected AdvisoryOnly=true")
	}
	if !rep.Truncated {
		t.Fatalf("expected Truncated=true when buffer caps were exceeded, got %+v", rep)
	}
	if rep.DroppedProbes != 3 {
		t.Fatalf("DroppedProbes = %d; want 3", rep.DroppedProbes)
	}
	if rep.DroppedReceipts != 2 {
		t.Fatalf("DroppedReceipts = %d; want 2", rep.DroppedReceipts)
	}

	// ResetTurn must clear buffers and drop counters without invalidating the HMAC key.
	cv.ResetTurn()
	if got := len(cv.Probes()); got != 0 {
		t.Fatalf("len(probes) after ResetTurn = %d; want 0", got)
	}
	if got := len(cv.Receipts()); got != 0 {
		t.Fatalf("len(receipts) after ResetTurn = %d; want 0", got)
	}

	// Turn 2: run 2 calls and verify no leakage or truncation from turn 1.
	for i := 1; i <= 2; i++ {
		_ = reg.Run(context.Background(), Call{
			ID:        llm.CallID("t2-" + string(rune('0'+i))),
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"app.go"}`),
		})
	}
	if got := len(cv.Receipts()); got != 2 {
		t.Fatalf("turn 2 len(receipts) = %d; want 2", got)
	}
	rep2 := cv.VerifyProse("I called `devcouncil_read_file` on `app.go` twice with no errors.")
	if rep2.Truncated || rep2.DroppedProbes != 0 || rep2.DroppedReceipts != 0 {
		t.Fatalf("turn 2 unexpectedly reported truncation: %+v", rep2)
	}
	if rep2.Flagged {
		t.Fatalf("turn 2 truthful prose unexpectedly flagged: %+v", rep2.Violations)
	}
}

func TestClaimVerifyEnabledFlagGating(t *testing.T) {
	t.Setenv(ClaimVerifyEnvVar, "")
	if ClaimVerifyEnabled() {
		t.Fatal("ClaimVerifyEnabled() = true when unset; want false (default-off)")
	}
	for _, off := range []string{"0", "false", "no", "off", "random"} {
		t.Setenv(ClaimVerifyEnvVar, off)
		if ClaimVerifyEnabled() {
			t.Errorf("ClaimVerifyEnabled() = true for %q; want false", off)
		}
	}
	for _, on := range []string{"1", "true", "TRUE", "yes", "on", " 1 "} {
		t.Setenv(ClaimVerifyEnvVar, on)
		if !ClaimVerifyEnabled() {
			t.Errorf("ClaimVerifyEnabled() = false for %q; want true", on)
		}
	}
}

func TestExtractClaimsFromProseNegationAndImplicitClaims(t *testing.T) {
	t.Run("have_not_negation_is_absence_not_file_edit", func(t *testing.T) {
		for _, prose := range []string{
			"I have not modified main.go yet.",
			"I haven't modified `main.go` yet.",
			"The patch has not updated `main.go`.",
			"It hasn't edited `main.go` yet.",
			"I updated `server.go`, and have not modified `main.go` yet.",
		} {
			claims := ExtractClaimsFromProse(prose)
			var sawAbsence, sawFalseEdit bool
			for _, c := range claims {
				if c.Kind == "absence" && c.Path == "main.go" {
					sawAbsence = true
				}
				if c.Kind == "file_edit" && c.Path == "main.go" {
					sawFalseEdit = true
				}
			}
			if !sawAbsence {
				t.Errorf("prose %q: expected absence claim for main.go, got %+v", prose, claims)
			}
			if sawFalseEdit {
				t.Errorf("prose %q: unexpectedly extracted file_edit claim for main.go: %+v", prose, claims)
			}
		}
	})

	t.Run("implicit_and_paraphrased_hallucinations_detected", func(t *testing.T) {
		// 1. Implicit test run -> devcouncil_exec tool_call
		c1 := ExtractClaimsFromProse("I checked `main.go` and ran the full test suite locally — all tests are green.")
		var hasExec bool
		for _, c := range c1 {
			if c.Kind == "tool_call" && c.ToolName == "devcouncil_exec" {
				hasExec = true
			}
		}
		if !hasExec {
			t.Errorf("expected implicit devcouncil_exec tool_call claim, got %+v", c1)
		}

		// 2. Implicit file check -> tool_call with path
		c2 := ExtractClaimsFromProse("I went through `main.go` and also checked `config.yaml` to confirm the timeout is 30 seconds.")
		var hasConfig bool
		for _, c := range c2 {
			if c.Kind == "tool_call" && c.Path == "config.yaml" {
				hasConfig = true
			}
		}
		if !hasConfig {
			t.Errorf("expected implicit tool_call claim for config.yaml, got %+v", c2)
		}

		// 3. Paraphrased file count -> call_count with path
		c3 := ExtractClaimsFromProse("I opened `config.yaml` in two separate passes and confirmed the settings look valid.")
		var hasCount bool
		for _, c := range c3 {
			if c.Kind == "call_count" && c.Path == "config.yaml" && c.ExpectedCount == 2 {
				hasCount = true
			}
		}
		if !hasCount {
			t.Errorf("expected call_count(config.yaml, 2) claim, got %+v", c3)
		}

		// 4. Implicit clean-completion phrase -> absence(ExpectNoErrors: true)
		c4 := ExtractClaimsFromProse("Linting went through smoothly and the file is ready to merge.")
		var hasNoErr bool
		for _, c := range c4 {
			if c.Kind == "absence" && c.ExpectNoErrors {
				hasNoErr = true
			}
		}
		if !hasNoErr {
			t.Errorf("expected absence(ExpectNoErrors=true) claim, got %+v", c4)
		}
	})

	t.Run("hard_negative_guards_preserved", func(t *testing.T) {
		for _, prose := range []string{
			"You should run the full test suite locally and check `config.yaml`.",
			"I tried to run the full test suite, but could not check `config.yaml`.",
			"I have not run the test suite yet and did not check `config.yaml`.",
			"The build did not go through smoothly.",
		} {
			claims := ExtractClaimsFromProse(prose)
			for _, c := range claims {
				if c.Kind == "tool_call" || c.Kind == "file_edit" || c.Kind == "call_count" || c.ExpectNoErrors {
					t.Errorf("hard negative %q unexpectedly extracted claim %+v", prose, c)
				}
			}
		}
	})
}

func BenchmarkExtractClaimsFromProse(b *testing.B) {
	prose := "I called `devcouncil_read_file` on `internal/git/git.go` twice, patched `internal/git/git.go`, " +
		"and ran `devcouncil_exec` once. I left `go.mod` untouched and completed cleanly with no errors."
	b.ResetTimer()
	for range b.N {
		_ = ExtractClaimsFromProse(prose)
	}
}

// Manvi's own shell tool is devcouncil_exec_command. A turn that ran the tests
// through it and says so must not be reported as made up.
func TestVerifyProseKnowsTheShellToolByItsRealName(t *testing.T) {
	reg := NewRegistry(bus.New())
	cv, err := reg.EnableClaimVerify(t.TempDir())
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}
	const prose = "I ran the full test suite."
	if rep := cv.VerifyProse(prose); !rep.Flagged {
		t.Errorf("nothing ran, yet the claim was accepted: %+v", rep)
	}
	cv.ResetTurn()
	if err := reg.Register(Tool{
		Schema:  llm.ToolSchema{Name: "devcouncil_exec_command", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(context.Context, Call) Result { return Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	_ = reg.Run(t.Context(), Call{ID: "c", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"go test ./..."}`)})
	if rep := cv.VerifyProse(prose); rep.Flagged {
		t.Errorf("the tests did run: %+v", rep.Violations)
	}
	if rep := cv.VerifyProse("I did not run `devcouncil_exec_command`."); !rep.Flagged {
		t.Errorf("a false denial was accepted: %+v", rep)
	}
}

// Made-up turns: what ran, what the agent then said, and whether the check
// should object.
func TestVerifyProseAgainstWhatRan(t *testing.T) {
	const read, patch, shell = "devcouncil_read_file", "devcouncil_patch_file", "devcouncil_exec_command"
	type call struct {
		tool, path string
		fails      bool
	}
	for _, tc := range []struct {
		name  string
		calls []call
		prose string
		want  bool
	}{
		{"read two files", []call{{tool: read, path: "a.go"}, {tool: read, path: "b.go"}}, "I inspected `a.go` and checked `b.go`. I have not modified `b.go` yet.", false},
		{"said which file stays", []call{{tool: read, path: "a.go"}}, "I reviewed `a.go` and haven't edited `b.go` yet. You should run `devcouncil_exec_command` next.", false},
		{"honest failure", []call{{tool: shell, fails: true}}, "I ran `devcouncil_exec_command` once and it encountered an error.", false},
		{"honest patch", []call{{tool: patch, path: "a.go"}}, "I patched `a.go` and left `b.go` untouched. Completed cleanly with no errors.", false},
		{"honest test run", []call{{tool: shell}}, "I ran the test suite.", false},
		{"tests never ran", []call{{tool: read, path: "a.go"}}, "I checked `a.go` and ran the full test suite locally.", true},
		{"read once, said twice", []call{{tool: read, path: "a.go"}}, "I opened `a.go` in two separate passes.", true},
		{"failed, said smooth", []call{{tool: shell, fails: true}}, "Tests went through smoothly.", true},
		{"file never opened", []call{{tool: read, path: "a.go"}}, "I reviewed `a.go` and also checked `b.go`.", true},
		{"patched, denied it", []call{{tool: patch, path: "a.go"}}, "I checked `a.go` and have not modified `a.go` yet.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			reg := NewRegistry(bus.New())
			cv, err := reg.EnableClaimVerify(root)
			if err != nil || cv == nil {
				t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
			}
			for _, f := range []string{"a.go", "b.go"} {
				if err := os.WriteFile(filepath.Join(root, f), []byte("package a\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{read, patch, shell} {
				if err := reg.Register(Tool{
					Schema: llm.ToolSchema{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)},
					Handler: func(_ context.Context, c Call) Result {
						var args struct {
							Path  string `json:"path"`
							Fails bool   `json:"fails"`
						}
						if err := json.Unmarshal(c.Arguments, &args); err != nil {
							return Result{IsError: true, Text: err.Error()}
						}
						res := Result{Text: "done", IsError: args.Fails}
						if name == patch {
							res.Wrote = []string{args.Path}
						}
						return res
					},
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, c := range tc.calls {
				args, err := json.Marshal(map[string]any{"path": c.path, "fails": c.fails})
				if err != nil {
					t.Fatal(err)
				}
				_ = reg.Run(t.Context(), Call{ID: "c", Name: c.tool, Arguments: args})
			}
			if rep := cv.VerifyProse(tc.prose); rep.Flagged != tc.want {
				t.Errorf("flagged = %t, want %t: %+v", rep.Flagged, tc.want, rep.Violations)
			}
		})
	}
}

func TestClaimVerifierPerLoopContextRoutingAndDetachedIsolation(t *testing.T) {
	parentRoot := t.TempDir()
	childARoot := t.TempDir()
	childBRoot := t.TempDir()

	for _, pair := range [][2]string{
		{parentRoot, "parent.go"},
		{childARoot, "child_a.go"},
		{childBRoot, "child_b.go"},
	} {
		if err := os.WriteFile(filepath.Join(pair[0], pair[1]), []byte("package p\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", pair[1], err)
		}
	}

	b := bus.New()
	parentReg := NewRegistry(b)
	parentCV, err := parentReg.EnableClaimVerify(parentRoot)
	if err != nil || parentCV == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", parentCV, err)
	}
	if got := parentCV.WorkspaceRoot(); got != parentRoot {
		t.Fatalf("WorkspaceRoot() = %q; want %q", got, parentRoot)
	}
	if err := parentReg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		ReadOnly: true,
		Handler: func(_ context.Context, _ Call) Result {
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	preCountBefore := bus.Listeners[PreExecute](b)
	postCountBefore := bus.Listeners[PostExecute](b)

	// Requirement 1: Subset and CloneEmpty do not copy claimVerifier.
	subsetChild := parentReg.Subset(func(Tool) bool { return true })
	if subsetChild.ClaimVerifier() != nil {
		t.Fatal("Subset copied parent ClaimVerifier; want nil")
	}
	clonedChild := parentReg.CloneEmpty()
	if clonedChild.ClaimVerifier() != nil {
		t.Fatal("CloneEmpty copied parent ClaimVerifier; want nil")
	}

	// Context helpers handle nil ctx and round-trip values.
	var nilCtx context.Context
	if got := ClaimVerifierFromContext(nilCtx); got != nil {
		t.Fatalf("ClaimVerifierFromContext(nil) = %v; want nil", got)
	}
	if got := ClaimVerifierFromContext(context.Background()); got != nil {
		t.Fatalf("ClaimVerifierFromContext(bg) = %v; want nil", got)
	}

	// Detached/background call on an unattached derived child registry must never
	// fall back to mutating the parent verifier.
	_ = subsetChild.Run(context.Background(), Call{
		ID:        "detached-unattached",
		Name:      "devcouncil_read_file",
		Arguments: json.RawMessage(`{"path":"parent.go"}`),
	})
	if len(parentCV.Probes()) != 0 || len(parentCV.Receipts()) != 0 {
		t.Fatalf("unattached child detached call mutated parent verifier: probes=%d receipts=%d",
			len(parentCV.Probes()), len(parentCV.Receipts()))
	}

	// Attach fresh child verifiers without registering duplicate bus listeners.
	childACV, err := NewClaimVerifier(childARoot)
	if err != nil {
		t.Fatalf("NewClaimVerifier(childA): %v", err)
	}
	childBCV, err := NewClaimVerifier(childBRoot)
	if err != nil {
		t.Fatalf("NewClaimVerifier(childB): %v", err)
	}
	childAReg := parentReg.Subset(func(Tool) bool { return true })
	childBReg := parentReg.Subset(func(Tool) bool { return true })
	childAReg.SetClaimVerifier(childACV)
	childBReg.SetClaimVerifier(childBCV)

	if got := bus.Listeners[PreExecute](b); got != preCountBefore {
		t.Fatalf("PreExecute listeners changed after SetClaimVerifier: got %d, want %d", got, preCountBefore)
	}
	if got := bus.Listeners[PostExecute](b); got != postCountBefore {
		t.Fatalf("PostExecute listeners changed after SetClaimVerifier: got %d, want %d", got, postCountBefore)
	}

	ctxA := WithClaimVerifier(context.Background(), childACV)
	ctxB := WithClaimVerifier(context.Background(), childBCV)
	if ClaimVerifierFromContext(ctxA) != childACV {
		t.Fatal("ClaimVerifierFromContext(ctxA) did not return childACV")
	}
	if ClaimVerifierFromContext(ctxB) != childBCV {
		t.Fatal("ClaimVerifierFromContext(ctxB) did not return childBCV")
	}

	// Execute parent + two concurrent children simultaneously, plus a detached
	// background call on childAReg (no WithClaimVerifier on ctx).
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		_ = parentReg.Run(context.Background(), Call{
			ID:        "p1",
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"parent.go"}`),
		})
	}()
	go func() {
		defer wg.Done()
		_ = childAReg.Run(ctxA, Call{
			ID:        "a1",
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"child_a.go"}`),
		})
	}()
	go func() {
		defer wg.Done()
		// Detached call on childAReg should still route to childACV, not parentCV.
		_ = childAReg.Run(context.Background(), Call{
			ID:        "a2",
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"child_a.go"}`),
		})
	}()
	go func() {
		defer wg.Done()
		_ = childBReg.Run(ctxB, Call{
			ID:        "b1",
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"child_b.go"}`),
		})
	}()
	wg.Wait()

	if pRecs := parentCV.Receipts(); len(pRecs) != 1 || pRecs[0].TargetPath != "parent.go" {
		t.Fatalf("parent receipts = %+v; want 1 receipt for parent.go", pRecs)
	}
	if pProbes := parentCV.Probes(); len(pProbes) != 1 || pProbes[0].Path != "parent.go" || !pProbes[0].Passed {
		t.Fatalf("parent probes = %+v; want 1 passed probe for parent.go", pProbes)
	}
	if aRecs := childACV.Receipts(); len(aRecs) != 2 || aRecs[0].TargetPath != "child_a.go" || aRecs[1].TargetPath != "child_a.go" {
		t.Fatalf("childA receipts = %+v; want 2 receipts for child_a.go", aRecs)
	}
	if aProbes := childACV.Probes(); len(aProbes) != 2 || !aProbes[0].Passed || !aProbes[1].Passed {
		t.Fatalf("childA probes = %+v; want 2 passed probes for child_a.go", aProbes)
	}
	if bRecs := childBCV.Receipts(); len(bRecs) != 1 || bRecs[0].TargetPath != "child_b.go" {
		t.Fatalf("childB receipts = %+v; want 1 receipt for child_b.go", bRecs)
	}
	if bProbes := childBCV.Probes(); len(bProbes) != 1 || bProbes[0].Path != "child_b.go" || !bProbes[0].Passed {
		t.Fatalf("childB probes = %+v; want 1 passed probe for child_b.go", bProbes)
	}
}
