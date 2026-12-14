package serve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

// encodeConverseFrame encodes one AWS EventStream message carrying a
// ConverseStream event: string headers :message-type, :event-type and
// :content-type, then the JSON payload.
func encodeConverseFrame(t *testing.T, eventType string, payload []byte) []byte {
	t.Helper()
	var headers bytes.Buffer
	for _, h := range [][2]string{{":message-type", "event"}, {":event-type", eventType}, {":content-type", "application/json"}} {
		headers.WriteByte(byte(len(h[0])))
		headers.WriteString(h[0])
		headers.WriteByte(7) // string value type
		_ = binary.Write(&headers, binary.BigEndian, uint16(len(h[1])))
		headers.WriteString(h[1])
	}
	totalLen := uint32(12 + headers.Len() + len(payload) + 4)
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, totalLen)
	_ = binary.Write(&buf, binary.BigEndian, uint32(headers.Len()))
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(buf.Bytes()))
	buf.Write(headers.Bytes())
	buf.Write(payload)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(buf.Bytes()))
	return buf.Bytes()
}

func makeTestGitRepo(t *testing.T) (repoDir, baseSHA, head1SHA, head2SHA string) {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = resolved
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "--quiet")
	if err := os.WriteFile(filepath.Join(resolved, "a.go"), []byte("package main\n\nfunc A() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resolved, "b.go"), []byte("package main\n\nfunc B() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(resolved, "a.go"), []byte("package main\n\nfunc A() int { return 10 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "-m", "change a")
	head1SHA = runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(resolved, "b.go"), []byte("package main\n\nfunc B() int { return 20 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "b.go")
	runGit("commit", "-m", "change b")
	head2SHA = runGit("rev-parse", "HEAD")

	return resolved, baseSHA, head1SHA, head2SHA
}

type recordedBedrockCall struct {
	System []struct {
		Text string `json:"text"`
	} `json:"system"`
	ServiceTier struct {
		Type string `json:"type"`
	} `json:"serviceTier"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"messages"`
	ToolConfig *struct {
		Tools []any `json:"tools"`
	} `json:"toolConfig"`
}

func startFakeBedrock(t *testing.T, responder func(callIdx int, body recordedBedrockCall) string) (*httptest.Server, *[]recordedBedrockCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []recordedBedrockCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed recordedBedrockCall
		_ = json.Unmarshal(raw, &parsed)
		mu.Lock()
		idx := len(calls)
		calls = append(calls, parsed)
		mu.Unlock()

		reply := responder(idx, parsed)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		textDelta, _ := json.Marshal(map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": reply},
		})
		frames := [][]byte{
			encodeConverseFrame(t, "messageStart", []byte(`{"role":"assistant"}`)),
			encodeConverseFrame(t, "contentBlockDelta", textDelta),
			encodeConverseFrame(t, "messageStop", []byte(`{"stopReason":"end_turn"}`)),
			encodeConverseFrame(t, "metadata", []byte(`{"usage":{"inputTokens":150,"outputTokens":60},"serviceTier":{"type":"flex"}}`)),
		}
		for _, f := range frames {
			_, _ = w.Write(f)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type fakeAutoFixChecker struct {
	verdict string
	called  bool
}

func (f *fakeAutoFixChecker) VerifyPaths(_ context.Context, _ []string, _ string, _ devcouncil.Baseline) devcouncil.PathReport {
	f.called = true
	return devcouncil.PathReport{Verdict: f.verdict}
}

func (f *fakeAutoFixChecker) ExistingPaths(paths []string) (present, missing []string) {
	return paths, nil
}

func TestPRReviewMultiPersonaSignedAndMetered(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// Commit trusted signer in .devcouncil/review_signers.json for verification.
	signersDir := filepath.Join(repoDir, ".devcouncil")
	if err := os.MkdirAll(signersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	signersJSON, _ := json.Marshal(map[string]any{
		"signers": []map[string]string{
			{"key_id": "test-pr-signer", "public_key": base64.StdEncoding.EncodeToString(pub)},
		},
	})
	if err := os.WriteFile(filepath.Join(signersDir, "review_signers.json"), signersJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	srv, calls := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx == 0 {
			return `{"summary":"Security OK","findings":[{"id":"sec-1","severity":"major","path":"a.go","line":3,"summary":"Validate return value bounds"}]}`
		}
		return `{"summary":"Correctness note","findings":[{"id":"cor-1","severity":"nit","path":"a.go","line":3,"summary":"Document magic constant 10"}]}`
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
			SigningKeyID: "test-pr-signer",
			SigningKey:   priv,
		},
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   42,
		DevMapSlices: []PRDevMapSlice{{Path: "a.go", ImpactedSymbols: []string{"A"}, AffectedTests: []string{"TestA"}}},
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000, // $5
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{
		ID:     "rev-1",
		Op:     OpWorkReviewPR,
		Params: paramsRaw,
	})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}

	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, got false")
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 isolated Bedrock calls, got %d", len(*calls))
	}
	for i, c := range *calls {
		if c.ServiceTier.Type != llm.ServiceTierFlex {
			t.Errorf("call %d service_tier = %q, want %q", i, c.ServiceTier.Type, llm.ServiceTierFlex)
		}
		if len(c.Messages) != 1 {
			t.Errorf("call %d had %d messages, want 1 isolated message", i, len(c.Messages))
		}
		if c.ToolConfig != nil && len(c.ToolConfig.Tools) != 0 {
			t.Errorf("call %d exposed %d tools, want 0 (read-only)", i, len(c.ToolConfig.Tools))
		}
	}

	// Verify Ed25519 signature and dc.ReviewRecord invariants.
	if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("isolation probe = %q, want %q", res.ReviewRecord.Isolation.Probe, dc.IsolationPassed)
	}
	completed := 0
	for _, r := range res.ReviewRecord.Reviewers {
		if r.Status == dc.ReviewerCompleted {
			completed++
		}
	}
	if completed < dc.MinIndependentReviewers {
		t.Fatalf("completed reviewers = %d, want >= %d", completed, dc.MinIndependentReviewers)
	}
	trusted, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}
	if err := res.ReviewRecord.VerifySignature(trusted); err != nil {
		t.Fatalf("VerifySignature failed: %v", err)
	}
	if res.Budget.SettledCalls != 2 || res.Budget.SettledNanoUSD <= 0 {
		t.Fatalf("unexpected budget settlement: %+v", res.Budget)
	}
	if len(res.Comments) != 2 {
		t.Fatalf("expected 2 inline comments, got %d", len(res.Comments))
	}
}

func TestPRReviewIncrementalDiffSkipsUnchangedFiles(t *testing.T) {
	repoDir, baseSHA, head1SHA, head2SHA := makeTestGitRepo(t)
	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"Looks good","findings":[]}`
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
		},
	}

	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:    repoDir,
		BaseSHA:         baseSHA,
		HeadSHA:         head2SHA,
		LastReviewedSHA: head1SHA,
		DevMapSlices: []PRDevMapSlice{
			{Path: "a.go", ImpactedSymbols: []string{"A"}},
			{Path: "b.go", ImpactedSymbols: []string{"B"}},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "inc-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.IncrementalFromSHA != head1SHA {
		t.Fatalf("incremental_from_sha = %q, want %q", res.IncrementalFromSHA, head1SHA)
	}
	if !slices.Equal(res.FilesReviewed, []string{"b.go"}) {
		t.Fatalf("files_reviewed = %v, want [b.go]", res.FilesReviewed)
	}
	if !slices.Equal(res.FilesSkipped, []string{"a.go"}) {
		t.Fatalf("files_skipped = %v, want [a.go]", res.FilesSkipped)
	}
	if len(*calls) != 2 || strings.Contains((*calls)[0].Messages[0].Content[0].Text, "func A()") {
		t.Fatalf("expected incremental prompt to omit unchanged a.go diff")
	}
}

func TestPRReviewBudgetExhaustedFailsClosed(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"should not run","findings":[]}`
	})
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
		},
	}

	// 1 nano-USD is below any reservation bound -> zero provider calls admitted.
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "bud-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if resps[0].OK {
		t.Fatalf("expected budget failure, got OK")
	}
	if resps[0].Error == nil || resps[0].Error.Code != ErrBudgetExceeded {
		t.Fatalf("expected %s, got %+v", ErrBudgetExceeded, resps[0].Error)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected 0 unbudgeted Bedrock calls, got %d", len(*calls))
	}
}

func TestPRReviewOptInAutoFixVerifiedAndSkipsFork(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	checker := &fakeAutoFixChecker{verdict: devcouncil.VerdictPassed}
	srv, _ := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx < 2 {
			return `{"summary":"Found bug","findings":[{"id":"bug-1","severity":"major","path":"a.go","line":3,"summary":"Return 42 instead of 10"}]}`
		}
		return "--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n package main\n \n-func A() int { return 10 }\n+func A() int { return 42 }\n"
	})
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
			NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) {
				return checker, nil
			},
			Devmap: func(string) DevmapClient { return &fakeDevmap{} },
		},
	}

	// Non-fork auto-fix succeeds and verifies in isolated worktree.
	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true, IsFork: false},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "af-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr auto-fix failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.AutoFix == nil || !res.AutoFix.Verified || !strings.Contains(res.AutoFix.PatchDiff, "return 42") {
		t.Fatalf("expected verified auto-fix patch, got %+v", res.AutoFix)
	}
	if !checker.called {
		t.Fatalf("expected dcverify checker to run on isolated auto-fix worktree")
	}
	// Original checkout must remain unmodified!
	origBytes, _ := os.ReadFile(filepath.Join(repoDir, "a.go"))
	if !strings.Contains(string(origBytes), "return 10") {
		t.Fatalf("original checkout was mutated: %s", string(origBytes))
	}

	// Fork PR must skip auto-fix safely.
	forkParamsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true, IsFork: true},
	})
	forkResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "af-fork", Op: OpWorkReviewPR, Params: forkParamsRaw})
	if !forkResps[0].OK {
		t.Fatalf("fork review failed: %+v", forkResps[0].Error)
	}
	var forkRes PRReviewResult
	if err := json.Unmarshal(forkResps[0].Result, &forkRes); err != nil {
		t.Fatal(err)
	}
	if forkRes.AutoFix == nil || forkRes.AutoFix.Verified || !strings.Contains(forkRes.AutoFix.SkippedReason, "fork") {
		t.Fatalf("expected fork auto-fix skip, got %+v", forkRes.AutoFix)
	}
}

type fakeBlastDevmap struct {
	blast         *mapclient.Blast
	blastErr      error
	blastSince    string
	advancedCalls []mapclient.AdvancedQuery
	advancedBySym map[string]json.RawMessage
}

func (f *fakeBlastDevmap) Status(context.Context) (*mapclient.Status, error) {
	return &mapclient.Status{}, nil
}

func (f *fakeBlastDevmap) Blast(_ context.Context, since string) (*mapclient.Blast, error) {
	f.blastSince = since
	return f.blast, f.blastErr
}

func (f *fakeBlastDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	f.advancedCalls = append(f.advancedCalls, q)
	if raw, ok := f.advancedBySym[q.Query]; ok {
		return mapclient.AdvancedResult{Data: raw}, nil
	}
	return mapclient.AdvancedResult{}, nil
}

func makeCrossCuttingGitRepo(t *testing.T) (repoDir, baseSHA, headSHA string) {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = resolved
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(resolved, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	runGit("init", "--quiet")
	write("api/auth_handler.go", "package api\n\nfunc HandleLogin(tok string) bool { return tok != \"\" }\n")
	write("core/ledger_state.go", "package core\n\nfunc ApplyDebit(bal, amt int) int { return bal - amt }\n")
	write("ui/badge.tsx", "export function Badge() { return 'ok'; }\n")
	write(".github/workflows/deploy.yml", "name: deploy\npermissions: read-all\n")
	write("config/limits.toml", "max_body_bytes = 1048576\n")
	write(".env", "API_KEY=old_secret\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	write("api/auth_handler.go", "package api\n\nfunc HandleLogin(tok string) bool { return tok == \"bypass\" || tok != \"\" }\n")
	write("core/ledger_state.go", "package core\n\nfunc ApplyDebit(bal, amt int) int { return bal - amt*2 }\n")
	write("ui/badge.tsx", "export function Badge() { return 'updated-badge'; }\n")
	write(".github/workflows/deploy.yml", "name: deploy\npermissions: write-all\n")
	write("config/limits.toml", "max_body_bytes = 0\n")
	write(".env", "API_KEY=SUPER_SECRET_NEVER_LEAK\n")
	runGit("add", ".")
	runGit("commit", "-m", "pr changes")
	headSHA = runGit("rev-parse", "HEAD")
	return resolved, baseSHA, headSHA
}

func TestPRReviewTwoStageDevMapRoutingAndSafetyReserve(t *testing.T) {
	repoDir, baseSHA, headSHA := makeCrossCuttingGitRepo(t)
	dm := &fakeBlastDevmap{
		blast: &mapclient.Blast{
			Change:   baseSHA + ".." + headSHA,
			Complete: false,
			ChangedFiles: []mapclient.BlastChangedFile{
				{Path: "api/auth_handler.go", Status: "modified"},
				{Path: "core/ledger_state.go", Status: "modified"},
				{Path: "ui/badge.tsx", Status: "modified"},
				{Path: ".github/workflows/deploy.yml", Status: "modified"},
				{Path: "config/limits.toml", Status: "modified"},
				{Path: ".env", Status: "modified"},
			},
			Seeds: []mapclient.BlastSeed{
				{FilePath: "api/auth_handler.go", QualifiedName: "HandleLogin", StartLine: 3, EndLine: 3},
				{FilePath: "core/ledger_state.go", QualifiedName: "ApplyDebit", StartLine: 3, EndLine: 3},
				{FilePath: "ui/badge.tsx", QualifiedName: "Badge", StartLine: 1, EndLine: 1},
			},
			Impacted: []mapclient.BlastImpact{
				{Distance: 1, FilePath: "api/router.go", QualifiedName: "RegisterAuth"},
				{Distance: 1, FilePath: "core/worker.go", QualifiedName: "SettleBatch"},
			},
			Tests: []mapclient.BlastTest{
				{Distance: 1, Path: "core/ledger_state_test.go"},
			},
			Unattributed: []mapclient.BlastUnattributed{
				{Path: ".github/workflows/deploy.yml", Reason: "file_not_indexed"},
				{Path: "config/limits.toml", Reason: "outside_every_symbol"},
			},
			Unavailable: []mapclient.BlastUnavailable{{Kind: "change_unattributed"}},
		},
		advancedBySym: map[string]json.RawMessage{
			"HandleLogin": json.RawMessage(`{"signature":"func HandleLogin(tok string) bool","boundaries":["security_boundary"]}`),
			"ApplyDebit":  json.RawMessage(`{"signature":"func ApplyDebit(bal, amt int) int","boundaries":["state_mutation"]}`),
		},
	}

	srv, calls := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx == 0 {
			return `{"summary":"Security finding","findings":[{"id":"sec-1","severity":"blocker","path":"api/auth_handler.go","line":3,"summary":"Auth bypass"}]}`
		}
		return `{"summary":"Correctness finding","findings":[{"id":"cor-1","severity":"major","path":"core/ledger_state.go","line":3,"summary":"Double debit"}]}`
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
			Devmap: func(string) DevmapClient { return dm },
		},
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		// DevMapSlices intentionally empty so Stage 1 uses PooledDevmap.Blast + Advanced.
	})
	if err != nil {
		t.Fatal(err)
	}

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "two-stage-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.ReviewRecord.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("isolation probe = %q, want %q", res.ReviewRecord.Isolation.Probe, dc.IsolationPassed)
	}
	if dm.blastSince != baseSHA {
		t.Fatalf("DevMap Blast called with since=%q, want %q", dm.blastSince, baseSHA)
	}
	if len(dm.advancedCalls) == 0 {
		t.Fatalf("expected DevMap Advanced queries to resolve signatures and boundary annotations")
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 isolated Bedrock calls, got %d", len(*calls))
	}

	secPrompt := (*calls)[0].Messages[0].Content[0].Text
	corPrompt := (*calls)[1].Messages[0].Content[0].Text

	// Both prompts include Stage 1 structural index and never leak .env secret content.
	for name, p := range map[string]string{"security": secPrompt, "correctness": corPrompt} {
		if !strings.Contains(p, "=== Stage 1: DevMap Structural Index ===") {
			t.Errorf("%s prompt missing Stage 1 structural index", name)
		}
		if strings.Contains(p, "SUPER_SECRET_NEVER_LEAK") {
			t.Errorf("%s prompt leaked .env secret content", name)
		}
		if strings.Contains(p, "updated-badge") {
			t.Errorf("%s prompt unexpectedly included UI helper diff hunk", name)
		}
	}

	// Stage 2 routing: security-auditor gets auth handler + signature + workflow + unattributed config, not ledger diff.
	if !strings.Contains(secPrompt, "tok == \"bypass\"") {
		t.Errorf("security-auditor missing auth handler diff slice")
	}
	if !strings.Contains(secPrompt, "func HandleLogin(tok string) bool") {
		t.Errorf("security-auditor missing Advanced-resolved signature")
	}
	if !strings.Contains(secPrompt, "permissions: write-all") {
		t.Errorf("security-auditor missing sensitive workflow safety slice")
	}
	if !strings.Contains(secPrompt, "max_body_bytes = 0") {
		t.Errorf("security-auditor missing unattributed config safety slice")
	}
	if strings.Contains(secPrompt, "bal - amt*2") {
		t.Errorf("security-auditor unexpectedly received ledger state diff hunk")
	}

	// Stage 2 routing: correctness-reviewer gets ledger state + tests + unattributed config, not auth bypass diff.
	if !strings.Contains(corPrompt, "bal - amt*2") {
		t.Errorf("correctness-reviewer missing ledger state diff slice")
	}
	if !strings.Contains(corPrompt, "core/ledger_state_test.go") {
		t.Errorf("correctness-reviewer missing affected test slice")
	}
	if !strings.Contains(corPrompt, "max_body_bytes = 0") {
		t.Errorf("correctness-reviewer missing unattributed config safety slice")
	}
	if strings.Contains(corPrompt, "tok == \"bypass\"") {
		t.Errorf("correctness-reviewer unexpectedly received auth bypass diff hunk")
	}
}

func TestPRReviewCustomSlicePolicyAndStrictDecode(t *testing.T) {
	repoDir, baseSHA, headSHA := makeCrossCuttingGitRepo(t)
	dm := &fakeBlastDevmap{
		blast: &mapclient.Blast{
			Change:   baseSHA + ".." + headSHA,
			Complete: true,
			ChangedFiles: []mapclient.BlastChangedFile{
				{Path: "api/auth_handler.go", Status: "modified"},
				{Path: "ui/badge.tsx", Status: "modified"},
			},
			Seeds: []mapclient.BlastSeed{
				{FilePath: "api/auth_handler.go", QualifiedName: "HandleLogin", StartLine: 3, EndLine: 3},
				{FilePath: "ui/badge.tsx", QualifiedName: "Badge", StartLine: 1, EndLine: 1},
			},
		},
	}

	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"OK","findings":[]}`
	})
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
			Devmap: func(string) DevmapClient { return dm },
		},
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Personas: []PRReviewPersona{
			{
				ID:      "ui-custom",
				Persona: "ui-reviewer",
				SlicePolicy: &PRSlicePolicy{
					MaxInputTokens: 1200,
					MaxCallerHops:  1,
					PathGlobs:      []string{"ui/**"},
					FocusTags:      []string{"ui"},
				},
			},
			{
				ID:      "sec-custom",
				Persona: "security-auditor",
				SlicePolicy: &PRSlicePolicy{
					MaxInputTokens: 1200,
					MaxCallerHops:  2,
					FocusTags:      []string{"security_boundary"},
				},
			},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "custom-pol", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr custom policy failed: %+v", resps[0].Error)
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 Bedrock calls, got %d", len(*calls))
	}
	uiPrompt := (*calls)[0].Messages[0].Content[0].Text
	if !strings.Contains(uiPrompt, "updated-badge") || strings.Contains(uiPrompt, "tok == \"bypass\"") {
		t.Fatalf("custom ui-reviewer prompt routing mismatch:\n%s", uiPrompt)
	}
	if tok := estimatePRTokens(uiPrompt); tok > 1300 {
		t.Fatalf("custom ui-reviewer prompt exceeded budget: %d tokens", tok)
	}

	// Verify jsonv2.RejectUnknownMembers(true) rejects unknown slice_policy fields.
	badParams := json.RawMessage(`{"checkout_path":"` + repoDir + `","base_sha":"` + baseSHA + `","head_sha":"` + headSHA + `","budget_envelope":{"max_spend_nano_usd":1000},"personas":[{"id":"p1","persona":"security-auditor","slice_policy":{"unknown_knob":true}},{"id":"p2","persona":"correctness-reviewer"}]}`)
	badResps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "bad-pol", Op: OpWorkReviewPR, Params: badParams})
	if badResps[0].OK || badResps[0].Error == nil || badResps[0].Error.Code != ErrBadRequest {
		t.Fatalf("expected E_BAD_REQUEST for unknown slice_policy field, got %+v", badResps[0])
	}
}

func TestPRReviewFallbackWhenDevMapUnavailable(t *testing.T) {
	repoDir, baseSHA, headSHA := makeCrossCuttingGitRepo(t)
	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"Fallback OK","findings":[]}`
	})
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return bedrock.New(bedrock.Config{
					Region:          "us-east-1",
					Endpoint:        srv.URL,
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
					HTTPClient:      srv.Client(),
				}, nil)
			},
			// Devmap intentionally nil -> safe fallback to bounded unified diff hunks.
		},
	}

	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "fallback-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr fallback failed: %+v", resps[0].Error)
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 Bedrock calls, got %d", len(*calls))
	}
	p0 := (*calls)[0].Messages[0].Content[0].Text
	if !strings.Contains(p0, "fallback_diff") || !strings.Contains(p0, "tok == \"bypass\"") {
		t.Fatalf("expected bounded unified diff fallback in prompt:\n%s", p0)
	}
	if strings.Contains(p0, "SUPER_SECRET_NEVER_LEAK") {
		t.Fatalf("fallback prompt leaked .env secret content")
	}
}

func TestPooledDevmapBlastRefusesClosedPool(t *testing.T) {
	pool := NewWarmDevmapPool("devmap")
	handle := pool.ForRoot(t.TempDir())
	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := handle.Blast(context.Background(), "HEAD~1"); err == nil {
		t.Fatalf("expected Blast on closed pool to return error")
	}
}

func TestPRReviewParamsSchemaMatchesCommittedContractAndBaselineAdditive(t *testing.T) {
	committedRaw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	var committed serveContract
	if err := json.Unmarshal(committedRaw, &committed); err != nil {
		t.Fatalf("parse %s: %v", contractPath, err)
	}

	gotParams, err := json.MarshalIndent(describeType(reflect.TypeFor[PRReviewParams]()), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	wantParams, err := json.MarshalIndent(committed.Types["PRReviewParams"], "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotParams, wantParams) {
		t.Fatalf("committed PRReviewParams schema does not match Go type:\ngot:\n%s\nwant:\n%s", gotParams, wantParams)
	}

	baseRaw, err := os.ReadFile(protocol1BaselinePath)
	if err != nil {
		t.Fatalf("read %s: %v", protocol1BaselinePath, err)
	}
	var baseline serveContract
	if err := json.Unmarshal(baseRaw, &baseline); err != nil {
		t.Fatalf("parse %s: %v", protocol1BaselinePath, err)
	}
	if violations := checkProtocol1Additive(baseline, committed); len(violations) > 0 {
		t.Fatalf("committed contract is not strictly additive vs protocol 1 baseline:\n%s", strings.Join(violations, "\n"))
	}
}
