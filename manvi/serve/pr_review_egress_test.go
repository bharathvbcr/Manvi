package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// abbreviatedRedaction is the marker the dcredact binary (DevCouncil
// rust/dc-redact) writes in place of a token: a short kept prefix, an
// ellipsis and the original length, e.g. "AKIA… (20 chars)".
var abbreviatedRedaction = regexp.MustCompile(`\S{0,10}… \(\d+ chars\)`)

// hasRedactionMarker reports whether s carries a redaction marker from either
// scrubber the egress path can resolve: the in-process fallback writes
// "[REDACTED:<kind>]", and an installed dcredact writes the abbreviated form.
// Callers separately assert that no seeded secret survives, so accepting
// either form does not accept an unredacted surface.
func hasRedactionMarker(s string) bool {
	return strings.Contains(s, "[REDACTED") || abbreviatedRedaction.MatchString(s)
}

func seededEgressSecrets() (awsKey, ghpTok, antKey, stripeKey string) {
	awsKey = "AKIA" + "IOSFODNN7EXAMPLE"
	ghpTok = "ghp_" + "1234567890abcdefghij1234567890abcdef"
	antKey = "sk-ant-" + "api03-abcdefghijklmnop123456"
	stripeKey = "sk_live_" + "1234567890abcdef1234"
	return awsKey, ghpTok, antKey, stripeKey
}

func TestPRReviewEgressScrubsAllSurfacesAndSignsRedactedRecord(t *testing.T) {
	awsKey, ghpTok, antKey, stripeKey := seededEgressSecrets()
	allSecrets := []string{awsKey, ghpTok, antKey, stripeKey}

	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signersDir := filepath.Join(repoDir, ".devcouncil")
	if err := os.MkdirAll(signersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	signersJSON, _ := json.Marshal(map[string]any{
		"signers": []map[string]string{
			{"key_id": "egress-test-signer", "public_key": base64.StdEncoding.EncodeToString(pub)},
		},
	})
	if err := os.WriteFile(filepath.Join(signersDir, "review_signers.json"), signersJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	trustedSigners, err := dc.LoadReviewSigners(repoDir)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}

	// Add a second file whose path embeds a synthetic secret to verify path
	// withholding in ReviewRecord.Findings and inline comment dropping.
	secretPath := "pkg/" + awsKey + "/leak.go"
	if err := os.MkdirAll(filepath.Join(repoDir, filepath.Dir(secretPath)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, secretPath), []byte("package leak\n\nfunc Leak() int { return 99 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repoDir, "add", secretPath)
	gitIn(t, repoDir, "commit", "-qm", "add secret path file")
	headSHA := gitIn(t, repoDir, "rev-parse", "HEAD")
	_ = head1SHA

	autoFixDiff := "```diff\n" +
		"--- a/a.go\n" +
		"+++ b/a.go\n" +
		"@@ -1,3 +1,4 @@\n" +
		" package main\n" +
		" \n" +
		"-func A() int { return 10 }\n" +
		"+// token " + stripeKey + "\n" +
		"+func A() int { return 11 }\n" +
		"```\n"

	srv, _ := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		switch idx {
		case 0:
			return fmt.Sprintf(`{"summary":"Reviewer1 saw %s","findings":[{"id":"sec-1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Leaked token %s in return path"},{"id":"sec-quote","severity":"nit","path":"a.go","line":99,"quote":"const key = %s","summary":"Unanchored quote check"}]}`,
				ghpTok, ghpTok, antKey)
		case 1:
			return fmt.Sprintf(`{"summary":"Reviewer2 saw %s","findings":[{"id":"cor-1","severity":"nit","path":"%s","line":3,"quote":"func Leak() int { return 99 }","summary":"Secret path finding %s"}]}`,
				antKey, secretPath, awsKey)
		default:
			return autoFixDiff
		}
	})

	checker := &fakeAutoFixChecker{verdict: "passed"}
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return fakeBedrockProvider(srv)
			},
			AllowBuiltinRedaction: true,
			SigningKeyID:          "egress-test-signer",
			SigningKey:            priv,
			NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) {
				return checker, nil
			},
			RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
				return PRVerifyCmdResult{
					ExitCode:   -1,
					Err:        fmt.Errorf("runner failed with secret %s: %w", stripeKey, os.ErrNotExist),
					Output:     "FAIL: test leaked " + awsKey + " and " + ghpTok,
					DurationMS: 12,
				}
			},
		},
	}

	res, runErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Repository:   "acme/widget",
		PullNumber:   77,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
		},
		EgressConsent: &PRReviewEgressConsent{Approved: true},
		RequiredChecks: []PRRequiredCheck{
			{Name: "unit-check", Command: []string{"go", "test", "./..."}},
		},
		AutoFix: &PRReviewAutoFixConfig{
			Enabled:  true,
			MaxFiles: 2,
		},
	})
	if runErr != nil {
		t.Fatalf("RunPRReview failed: %v", runErr)
	}

	// 1. Ed25519 signature must verify over the redacted ReviewRecord.
	if err := res.ReviewRecord.VerifySignature(trustedSigners); err != nil {
		t.Fatalf("redacted ReviewRecord signature verification failed: %v", err)
	}
	if err := res.ReviewRecord.Validate(); err != nil {
		t.Fatalf("redacted ReviewRecord validation failed: %v", err)
	}

	// 2. Zero seeded secrets may appear anywhere in PRReviewResult JSON.
	rawJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal PRReviewResult: %v", err)
	}
	jsonText := string(rawJSON)
	for _, secret := range allSecrets {
		if strings.Contains(jsonText, secret) {
			t.Errorf("PRReviewResult JSON leaked secret %q", secret)
		}
	}

	// 3. Clean-path inline comment must survive with redacted body/quote, while
	// secret-bearing path must be dropped from Comments and withheld in ReviewRecord.
	if len(res.Comments) != 1 {
		t.Fatalf("expected 1 surviving clean-path inline comment, got %d: %+v", len(res.Comments), res.Comments)
	}
	if res.Comments[0].Path != "a.go" {
		t.Errorf("surviving inline comment path = %q, want a.go", res.Comments[0].Path)
	}
	if !hasRedactionMarker(res.Comments[0].Body) {
		t.Errorf("expected redacted marker in inline comment body, got %q", res.Comments[0].Body)
	}

	var withheldLocationFound bool
	for _, f := range res.ReviewRecord.Findings {
		if strings.Contains(f.Summary, "Secret path finding") {
			if f.Location != "" {
				t.Errorf("expected secret-bearing finding Location to be withheld, got %q", f.Location)
			}
			withheldLocationFound = true
		}
	}
	if !withheldLocationFound {
		t.Errorf("expected secret-path finding to remain in ReviewRecord.Findings with withheld location; got %+v", res.ReviewRecord.Findings)
	}

	// 4. Verification output and reason must be redacted.
	if res.Verification == nil {
		t.Fatalf("expected Verification to be populated")
	}
	var checkedVerify bool
	for _, chk := range res.Verification.Checks {
		if chk.Name == "unit-check" {
			checkedVerify = true
			if !hasRedactionMarker(chk.OutputExcerpt) {
				t.Errorf("expected redacted marker in verification OutputExcerpt, got %q", chk.OutputExcerpt)
			}
			if !hasRedactionMarker(chk.Reason) {
				t.Errorf("expected redacted marker in verification Reason, got %q", chk.Reason)
			}
		}
	}
	if !checkedVerify {
		t.Errorf("expected unit-check in Verification.Checks, got %+v", res.Verification.Checks)
	}

	// 5. AutoFix patch diff must be present and redacted.
	if res.AutoFix == nil || !res.AutoFix.Verified || res.AutoFix.PatchDiff == "" {
		t.Fatalf("expected verified AutoFix with PatchDiff, got %+v", res.AutoFix)
	}
	if !hasRedactionMarker(res.AutoFix.PatchDiff) {
		t.Errorf("expected redacted marker in AutoFix.PatchDiff, got %q", res.AutoFix.PatchDiff)
	}
}

func TestPRReviewEgressFailClosedOnScrubberError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake dcredact requires unix")
	}
	awsKey, ghpTok, _, _ := seededEgressSecrets()

	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	// Fake dcredact outside repo: succeeds on inbound prompts (passing text
	// through with valid schema) and fails closed when it sees the egress
	// trigger token returned by the reviewer.
	fakeBinDir := t.TempDir()
	fakeDCRedact := filepath.Join(fakeBinDir, "dcredact")
	script := `#!/bin/sh
if [ "$1" = "health" ]; then
  printf '{"ok":true,"id":"dcredact","component":"dc-redact","version":"0.1.0","schema_version":1}\n'
  exit 0
fi
INPUT="$(cat)"
case "$INPUT" in
  *TRIGGER_EGRESS_FAIL*)
    printf 'RAW_STDOUT_SECRET_%s\n' "` + awsKey + `"
    exit 1
    ;;
esac
python3 -c '
import json, sys
req = json.loads(sys.argv[1])
t = req["text"]
out = {
  "ok": True,
  "id": "dcredact",
  "component": "dc-redact",
  "schema_version": 1,
  "redaction_ran": True,
  "text": t,
  "redacted_lines": 0,
  "redacted_spans": 0,
  "kinds": [],
  "input_bytes": len(t.encode("utf-8")),
  "output_bytes": len(t.encode("utf-8")),
}
print(json.dumps(out))
' "$INPUT"
`
	if err := execfiletest.WriteFile(fakeDCRedact, []byte(script)); err != nil {
		t.Fatal(err)
	}

	srv, _ := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		return fmt.Sprintf(`{"summary":"ok","findings":[{"id":"f-%d","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"TRIGGER_EGRESS_FAIL leaked %s"}]}`,
			idx, ghpTok)
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock: func() llm.Provider {
				return fakeBedrockProvider(srv)
			},
			RedactScrubber: &dcredact.Scrubber{
				Client:        dcredact.New(fakeDCRedact),
				RequireBinary: true,
			},
			SigningKeyID: "failclosed-test-signer",
			SigningKey:   priv,
		},
	}

	res, runErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath: repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		Repository:   "acme/widget",
		PullNumber:   88,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
		},
		EgressConsent: &PRReviewEgressConsent{Approved: true},
	})
	if runErr == nil {
		t.Fatalf("expected RunPRReview to fail closed when egress scrubbing fails, got result: %+v", res)
	}
	var srvErr *Error
	if !errors.As(runErr, &srvErr) || srvErr.Code != ErrInternal {
		t.Fatalf("expected ErrInternal, got %T: %v", runErr, runErr)
	}
	errMsg := runErr.Error()
	for _, secret := range []string{awsKey, ghpTok, "RAW_STDOUT_SECRET", "TRIGGER_EGRESS_FAIL"} {
		if strings.Contains(errMsg, secret) {
			t.Errorf("egress redaction error leaked %q: %s", secret, errMsg)
		}
	}
}
