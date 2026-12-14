package serve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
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

type testWithheldCleaner struct{}

func (testWithheldCleaner) Clean(_ string) string {
	return credentials.Withheld + ": test unarmed]"
}

func TestPRReviewScrubsSecretsBeforeBedrockEgress(t *testing.T) {
	const (
		leakedAWSKey  = "AKIAIOSFODNN7EXAMPLE"
		leakedGHToken = "ghp_1234567890abcdefghijklmnopQRSTUV"
		procSecret    = "manvi-internal-process-secret-424242"
	)

	repoDir, baseSHA, _, _ := makeTestGitRepo(t)
	// Add a commit whose diff contains raw credentials.
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"),
		[]byte("package main\n\nconst key = \""+leakedAWSKey+"\"\nconst tok = \""+procSecret+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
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
	runGit("add", "a.go")
	runGit("commit", "-m", "leak secrets")
	secretHeadSHA := runGit("rev-parse", "HEAD")

	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"Reviewed","findings":[]}`
	})
	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(procSecret, "TEST_PROC_SECRET")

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
			CredentialsScrubber: credScrubber,
		},
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      secretHeadSHA,
		DevMapSlices: []PRDevMapSlice{{
			Path:    "a.go",
			Snippet: "snippet with " + leakedGHToken,
		}},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "scrub-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	if len(*calls) != 2 {
		t.Fatalf("expected 2 Bedrock calls, got %d", len(*calls))
	}
	for i, c := range *calls {
		body := c.Messages[0].Content[0].Text
		for _, forbidden := range []string{leakedAWSKey, leakedGHToken, procSecret} {
			if strings.Contains(body, forbidden) {
				t.Errorf("call %d leaked secret %q to Bedrock", i, forbidden)
			}
		}
	}
}

func TestPRReviewRejectsRepoLocalRedactBinary(t *testing.T) {
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	planted := filepath.Join(repoDir, "dcredact")
	if err := os.WriteFile(planted, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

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
			RedactBinary: planted,
		},
	}

	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "repo-bin-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if resps[0].OK {
		t.Fatalf("expected repo-local dcredact binary to be rejected")
	}
	if len(*calls) != 0 {
		t.Fatalf("expected 0 Bedrock calls when repo-local dcredact is rejected, got %d", len(*calls))
	}
}

func TestPRReviewUnarmedCredentialsFailsClosedWithZeroBudget(t *testing.T) {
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
			CredentialsScrubber: testWithheldCleaner{},
		},
	}

	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "unarmed-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("expected structured review result with failed reviewers, got RPC error: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.OK {
		t.Fatalf("expected PRReviewResult.OK=false when redaction fails closed")
	}
	if len(*calls) != 0 {
		t.Fatalf("expected 0 Bedrock calls when credentials scrubber is unarmed, got %d", len(*calls))
	}
	if res.Budget.SettledCalls != 0 || res.Budget.SettledNanoUSD != 0 || res.Budget.RetainedNanoUSD != 0 {
		t.Fatalf("expected zero budget usage on failed redaction, got %+v", res.Budget)
	}
}

func TestPRReviewAutoFixBoundsFileReadWindow(t *testing.T) {
	repoDir, baseSHA, _, _ := makeTestGitRepo(t)

	// Build a large file (500 lines, ~50 KiB) so full os.ReadFile would exceed
	// both the line window and maxAutoFixReadBytes.
	var big strings.Builder
	big.WriteString("package main\n")
	for i := 2; i <= 500; i++ {
		fmt.Fprintf(&big, "// LINE_%04d %s\n", i, strings.Repeat("x", 90))
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte(big.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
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
	runGit("add", "a.go")
	runGit("commit", "-m", "large file")
	largeHeadSHA := runGit("rev-parse", "HEAD")

	srv, calls := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx < 2 {
			return `{"summary":"Found issue","findings":[{"id":"bug-250","severity":"major","path":"a.go","line":250,"summary":"Fix line 250"}]}`
		}
		return "no patch"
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
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        largeHeadSHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true},
	})
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "af-bound-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	if len(*calls) != 3 {
		t.Fatalf("expected 3 Bedrock calls (2 personas + 1 auto-fix), got %d", len(*calls))
	}
	fixPrompt := (*calls)[2].Messages[0].Content[0].Text
	if !strings.Contains(fixPrompt, "LINE_0250") {
		t.Fatalf("expected auto-fix prompt to include target line 250")
	}
	if strings.Contains(fixPrompt, "LINE_0002") {
		t.Fatalf("expected auto-fix prompt to exclude distant line 2")
	}
	if strings.Contains(fixPrompt, "LINE_0500") {
		t.Fatalf("expected auto-fix prompt to exclude distant line 500")
	}
	if len(fixPrompt) > maxAutoFixReadBytes+2048 {
		t.Fatalf("auto-fix prompt too large: %d bytes (window cap %d)", len(fixPrompt), maxAutoFixReadBytes)
	}

	// Verify byte cap directly on a single huge minified line.
	hugePath := filepath.Join(t.TempDir(), "minified.js")
	if err := os.WriteFile(hugePath, []byte(strings.Repeat("a", 128<<10)), 0o600); err != nil {
		t.Fatal(err)
	}
	snippet, startLine, endLine, truncated, err := readBoundedLineWindow(hugePath, 1, autoFixContextLines, 4096)
	if err != nil {
		t.Fatalf("readBoundedLineWindow: %v", err)
	}
	if !truncated || startLine != 1 || endLine != 1 || len(snippet) != 4096 {
		t.Fatalf("unexpected bounded read result: start=%d end=%d truncated=%v len=%d", startLine, endLine, truncated, len(snippet))
	}
}
