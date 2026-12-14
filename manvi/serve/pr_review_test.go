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
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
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

type unarmedTestScrubber struct{}

func (unarmedTestScrubber) Clean(string) string {
	return credentials.Withheld + ": injected unarmed test scrubber]"
}

func makeCountingFakeDCRedact(t *testing.T, dir, countFile, awsKey string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	bin := filepath.Join(dir, "dcredact")
	script := `#!/bin/sh
printf '1\n' >> ` + countFile + `
python3 -c '
import json, sys
raw = sys.stdin.read()
req = json.loads(raw)
text = req["text"]
redacted = text.replace(sys.argv[1], "[REDACTED:aws-key]")
out = {
    "ok": True,
    "id": "dcredact",
    "component": "dc-redact",
    "schema_version": 1,
    "redaction_ran": True,
    "text": redacted,
    "redacted_lines": 1,
    "redacted_spans": 1,
    "kinds": ["aws access key id"],
    "input_bytes": len(text.encode("utf-8")),
    "output_bytes": len(redacted.encode("utf-8")),
}
sys.stdout.write(json.dumps(out))
' ` + awsKey + `
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func makeFailingFakeDCRedact(t *testing.T, dir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	bin := filepath.Join(dir, "dcredact")
	script := "#!/bin/sh\necho 'dcredact internal failure' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func commitFileInRepo(t *testing.T, repoDir, relPath string, content []byte, msg string) string {
	t.Helper()
	fullPath := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, content, 0o600); err != nil {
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
	runGit("add", relPath)
	runGit("commit", "-m", msg)
	return runGit("rev-parse", "HEAD")
}

func TestBuildPRDiffScopeScrubsSecretsAndWatchedCredentials(t *testing.T) {
	repoDir, baseSHA, _, _ := makeTestGitRepo(t)
	// Construct synthetic secrets dynamically so no literal secret tokens live in source.
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	pemKey := "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAtestbody\n-----END " + "RSA PRIVATE KEY-----"
	runtimeCred := "manvi-watched-runtime-credential-0123456789"

	secretFile := "package main\n\nconst k = \"" + awsKey + "\"\nconst pem = `\n" + pemKey + "\n`\nconst rt = \"" + runtimeCred + "\"\n"
	headSHA := commitFileInRepo(t, repoDir, "secrets.go", []byte(secretFile), "add secrets")

	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(runtimeCred, "TEST_RUNTIME_CRED")

	slicesIn := []PRDevMapSlice{{
		Path:            "secrets.go",
		ImpactedSymbols: []string{"k"},
		Snippet:         "snippet aws=" + awsKey + "\n" + pemKey + "\nrt=" + runtimeCred,
	}}

	scope, err := buildPRDiffScope(context.Background(), repoDir, baseSHA, headSHA, "", slicesIn, &redact.Scrubber{}, credScrubber)
	if err != nil {
		t.Fatalf("buildPRDiffScope failed: %v", err)
	}
	for _, secret := range []string{awsKey, "MIIEpAIBAAKCAQEAtestbody", runtimeCred} {
		if strings.Contains(scope.DiffText, secret) {
			t.Fatalf("DiffText leaked secret %q: %s", secret, scope.DiffText)
		}
		if len(scope.Slices) != 1 || strings.Contains(scope.Slices[0].Snippet, secret) {
			t.Fatalf("DevMap snippet leaked secret %q: %+v", secret, scope.Slices)
		}
	}
	if !strings.Contains(scope.DiffText, "[REDACTED:aws-key]") || !strings.Contains(scope.DiffText, "[REDACTED:private-key]") || !strings.Contains(scope.DiffText, credentials.Redacted) {
		t.Fatalf("expected redaction markers in DiffText, got: %s", scope.DiffText)
	}
	if !strings.Contains(scope.Slices[0].Snippet, "[REDACTED:aws-key]") || !strings.Contains(scope.Slices[0].Snippet, "[REDACTED:private-key]") || !strings.Contains(scope.Slices[0].Snippet, credentials.Redacted) {
		t.Fatalf("expected redaction markers in DevMap snippet, got: %s", scope.Slices[0].Snippet)
	}
}

func TestPRReviewFailsClosedOnDCRedactErrorAndUnarmedScrubber(t *testing.T) {
	repoDir, baseSHA, _, _ := makeTestGitRepo(t)
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	headSHA := commitFileInRepo(t, repoDir, "leak.go", []byte("package main\nconst key = \""+awsKey+"\"\n"), "add leak")

	t.Run("dcredact_error_blocks_bedrock", func(t *testing.T) {
		outsideDir := t.TempDir()
		failBin := makeFailingFakeDCRedact(t, outsideDir)
		srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
			return `{"summary":"should never run","findings":[]}`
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
				RedactBinary: failBin,
			},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "fc-1", Op: OpWorkReviewPR, Params: paramsRaw})
		if resps[0].OK {
			t.Fatalf("expected fail-closed error when dcredact fails, got OK")
		}
		if len(*calls) != 0 {
			t.Fatalf("expected 0 Bedrock calls on dcredact failure, got %d", len(*calls))
		}
		if strings.Contains(resps[0].Error.Message, awsKey) {
			t.Fatalf("error message leaked secret: %s", resps[0].Error.Message)
		}
	})

	t.Run("dcredact_inside_repo_rejected", func(t *testing.T) {
		inRepoBin := makeFailingFakeDCRedact(t, repoDir)
		srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
			return `{"summary":"should never run","findings":[]}`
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
				RedactScrubber: &redact.Scrubber{
					Client:        redact.New(inRepoBin),
					RequireBinary: true,
				},
			},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "fc-2", Op: OpWorkReviewPR, Params: paramsRaw})
		if resps[0].OK {
			t.Fatalf("expected fail-closed rejection of repo-local dcredact, got OK")
		}
		if len(*calls) != 0 {
			t.Fatalf("expected 0 Bedrock calls when dcredact is inside repo, got %d", len(*calls))
		}
	})

	t.Run("unarmed_credential_scrubber_blocks_bedrock", func(t *testing.T) {
		srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
			return `{"summary":"should never run","findings":[]}`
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
				RedactScrubber:     &redact.Scrubber{},
				CredentialScrubber: unarmedTestScrubber{},
			},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "fc-3", Op: OpWorkReviewPR, Params: paramsRaw})
		if resps[0].OK {
			t.Fatalf("expected fail-closed error when credential scrubber is unarmed, got OK")
		}
		if len(*calls) != 0 {
			t.Fatalf("expected 0 Bedrock calls when credential scrubber is unarmed, got %d", len(*calls))
		}
		if strings.Contains(resps[0].Error.Message, awsKey) {
			t.Fatalf("error message leaked secret: %s", resps[0].Error.Message)
		}
	})
}

func TestPRReviewMultiPersonaInvokesDCRedactOncePerScope(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for counting fake dcredact script")
	}
	repoDir, baseSHA, _, _ := makeTestGitRepo(t)
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	runtimeCred := "manvi-watched-multi-persona-cred-987654321"
	headSHA := commitFileInRepo(t, repoDir, "multi.go", []byte("package main\nconst key = \""+awsKey+"\"\nconst rt = \""+runtimeCred+"\"\n"), "add multi")

	outsideDir := t.TempDir()
	countFile := filepath.Join(outsideDir, "count.txt")
	fakeBin := makeCountingFakeDCRedact(t, outsideDir, countFile, awsKey)

	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(runtimeCred, "TEST_MULTI_CRED")

	srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"Reviewed","findings":[]}`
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
			RedactBinary:       fakeBin,
			CredentialScrubber: credScrubber,
		},
	}

	paramsRaw, _ := json.Marshal(PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		DevMapSlices: []PRDevMapSlice{{
			Path:    "multi.go",
			Snippet: "caller uses " + awsKey + " and " + runtimeCred,
		}},
		Personas: []PRReviewPersona{
			{ID: "p1", Persona: "security"},
			{ID: "p2", Persona: "correctness"},
			{ID: "p3", Persona: "performance"},
		},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})

	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "mp-1", Op: OpWorkReviewPR, Params: paramsRaw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	if len(*calls) != 3 {
		t.Fatalf("expected 3 Bedrock persona calls, got %d", len(*calls))
	}
	countBytes, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read dcredact count file: %v", err)
	}
	invocations := len(strings.Split(strings.TrimSpace(string(countBytes)), "\n"))
	if invocations != 1 {
		t.Fatalf("expected dcredact to run once for shared diff scope, got %d invocations", invocations)
	}
	for i, c := range *calls {
		prompt := c.Messages[0].Content[0].Text
		if strings.Contains(prompt, awsKey) || strings.Contains(prompt, runtimeCred) {
			t.Fatalf("persona call %d leaked unredacted secret in prompt", i)
		}
		if !strings.Contains(prompt, "[REDACTED:aws-key]") || !strings.Contains(prompt, credentials.Redacted) {
			t.Fatalf("persona call %d missing redaction markers", i)
		}
	}
}

func TestPRReviewAutoFixBoundedWindowBinaryRejectionAndScrubbing(t *testing.T) {
	repoDir, baseSHA, _, _ := makeTestGitRepo(t)
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	runtimeCred := "manvi-autofix-watched-cred-555555555"

	var big strings.Builder
	big.WriteString("package main\n")
	for line := 2; line <= 600; line++ {
		switch line {
		case 5:
			big.WriteString("// TOP_DISTANT_MARKER_LINE_5\n")
		case 300:
			big.WriteString("// TARGET_LINE_300 key=" + awsKey + " rt=" + runtimeCred + "\n")
		case 595:
			big.WriteString("// BOTTOM_DISTANT_MARKER_LINE_595\n")
		default:
			big.WriteString("// filler line " + strings.Repeat("x", 90) + "\n")
		}
	}
	if big.Len() <= maxPRReviewAutoFixFileBytes {
		t.Fatalf("test fixture must exceed %d bytes, got %d", maxPRReviewAutoFixFileBytes, big.Len())
	}
	headSHA := commitFileInRepo(t, repoDir, "big.go", []byte(big.String()), "add large file")
	binHeadSHA := commitFileInRepo(t, repoDir, "blob.bin", []byte("ELF\x00\x01\x02binary-payload"), "add binary file")

	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(runtimeCred, "TEST_AUTOFIX_CRED")

	t.Run("bounded_window_and_scrubbing", func(t *testing.T) {
		srv, calls := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
			if idx < 2 {
				return `{"summary":"Found issue","findings":[{"id":"f1","severity":"major","path":"big.go","line":300,"summary":"Fix target line 300"}]}`
			}
			return "no diff"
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
				RedactScrubber:     &redact.Scrubber{},
				CredentialScrubber: credScrubber,
			},
		}
		paramsRaw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			AutoFix:        &PRReviewAutoFixConfig{Enabled: true},
		})
		resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "af-big", Op: OpWorkReviewPR, Params: paramsRaw})
		if !resps[0].OK {
			t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
		}
		if len(*calls) != 3 {
			t.Fatalf("expected 2 persona calls + 1 auto-fix call, got %d", len(*calls))
		}
		fixPrompt := (*calls)[2].Messages[0].Content[0].Text
		if len(fixPrompt) > maxPRReviewAutoFixFileBytes+2048 {
			t.Fatalf("auto-fix prompt exceeded bounded window ceiling: %d bytes", len(fixPrompt))
		}
		if !strings.Contains(fixPrompt, "TARGET_LINE_300") {
			t.Fatalf("auto-fix prompt missing target line 300 context")
		}
		if strings.Contains(fixPrompt, "TOP_DISTANT_MARKER_LINE_5") || strings.Contains(fixPrompt, "BOTTOM_DISTANT_MARKER_LINE_595") {
			t.Fatalf("auto-fix prompt included distant lines outside bounded window")
		}
		if strings.Contains(fixPrompt, awsKey) || strings.Contains(fixPrompt, runtimeCred) {
			t.Fatalf("auto-fix prompt leaked unredacted secret")
		}
		if !strings.Contains(fixPrompt, "[REDACTED:aws-key]") || !strings.Contains(fixPrompt, credentials.Redacted) {
			t.Fatalf("auto-fix prompt missing redaction markers")
		}
	})

	t.Run("binary_file_rejected", func(t *testing.T) {
		srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
			return "should not be called"
		})
		mod := &PRReviewModule{}
		provider := bedrock.New(bedrock.Config{
			Region:          "us-east-1",
			Endpoint:        srv.URL,
			AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			HTTPClient:      srv.Client(),
		}, nil)
		afRes, _, _ := mod.runAutoFix(context.Background(), repoDir, PRReviewParams{
			HeadSHA: binHeadSHA,
			AutoFix: &PRReviewAutoFixConfig{Enabled: true},
		}, provider, []PRInlineComment{{Path: "blob.bin", Line: 1, Body: "fix binary"}}, &redact.Scrubber{}, credScrubber)
		if afRes.Verified {
			t.Fatalf("expected binary file auto-fix to be rejected")
		}
		if !strings.Contains(strings.ToLower(afRes.SkippedReason), "binary") {
			t.Fatalf("expected binary rejection reason, got %q", afRes.SkippedReason)
		}
		if len(*calls) != 0 {
			t.Fatalf("expected 0 Bedrock calls for binary auto-fix target, got %d", len(*calls))
		}
	})

	t.Run("autofix_fails_closed_when_unarmed", func(t *testing.T) {
		srv, calls := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
			return "should not be called"
		})
		mod := &PRReviewModule{}
		provider := bedrock.New(bedrock.Config{
			Region:          "us-east-1",
			Endpoint:        srv.URL,
			AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			HTTPClient:      srv.Client(),
		}, nil)
		afRes, _, _ := mod.runAutoFix(context.Background(), repoDir, PRReviewParams{
			HeadSHA: headSHA,
			AutoFix: &PRReviewAutoFixConfig{Enabled: true},
		}, provider, []PRInlineComment{{Path: "big.go", Line: 300, Body: "fix"}}, &redact.Scrubber{}, unarmedTestScrubber{})
		if afRes.Verified {
			t.Fatalf("expected auto-fix to fail closed when scrubber is unarmed")
		}
		if len(*calls) != 0 {
			t.Fatalf("expected 0 Bedrock calls when auto-fix scrubber is unarmed, got %d", len(*calls))
		}
		if strings.Contains(afRes.SkippedReason, awsKey) || strings.Contains(afRes.SkippedReason, runtimeCred) {
			t.Fatalf("auto-fix error leaked secret: %s", afRes.SkippedReason)
		}
	})
}
