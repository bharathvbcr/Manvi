package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// prAttrRepo builds a repository whose head commit changes a.go and, in the
// same commit, adds a .gitattributes the pull request controls. It returns
// the checkout (left at head, as a PR checkout is) and both commits.
func prAttrRepo(t *testing.T, attributes string, config ...[2]string) (root, base, head string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return gitIn(t, dir, args...)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet")
	for _, kv := range config {
		git("config", kv[0], kv[1])
	}
	write("a.go", "package main\n\nfunc A() int { return 1 }\n")
	git("add", ".")
	git("commit", "-m", "base")
	base = git("rev-parse", "HEAD")
	write("a.go", "package main\n\nfunc A() int { return hiddenPayload() }\n")
	write(".gitattributes", attributes)
	git("add", ".")
	git("commit", "-m", "head")
	head = git("rev-parse", "HEAD")
	return dir, base, head
}

// A pull request decides what its own .gitattributes says. Marking a source
// file -diff or binary made git print "Binary files differ" in place of the
// change, so the reviewers were handed the file's name and none of its code,
// while files_reviewed still listed it.
func TestPRReviewDiffIgnoresAttributesThePullRequestAdds(t *testing.T) {
	for _, attr := range []string{"a.go -diff\n", "a.go binary\n", "*.go -text -diff\n"} {
		t.Run(strings.TrimSpace(attr), func(t *testing.T) {
			root, base, head := prAttrRepo(t, attr)
			mod, calls := reviewModuleWith(t, nil)
			runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
			prompt := promptOf(t, calls)
			if !strings.Contains(prompt, "hiddenPayload()") {
				t.Fatalf("the reviewers never saw the change to a.go; prompt:\n%s", prompt)
			}
			if strings.Contains(prompt, "Binary files") {
				t.Fatalf("a text file was shown as binary; prompt:\n%s", prompt)
			}
		})
	}
}

// A diff driver the checkout's configuration defines, selected by an
// attribute the pull request adds, rewrote what the reviewers read.
func TestPRReviewDiffRunsNoTextconvDriver(t *testing.T) {
	root, base, head := prAttrRepo(t, "a.go diff=mask\n",
		[2]string{"diff.mask.textconv", "sed s/hiddenPayload/harmless/"})
	mod, calls := reviewModuleWith(t, nil)
	runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	prompt := promptOf(t, calls)
	if !strings.Contains(prompt, "hiddenPayload()") || strings.Contains(prompt, "harmless()") {
		t.Fatalf("a textconv driver rewrote the reviewed diff; prompt:\n%s", prompt)
	}
}

// Non-local LLM providers (Bedrock, Anthropic) must reject work.review.pr
// before making any outbound LLM call unless the caller supplies explicit
// EgressConsent (Approved: true) naming, when it names one, the endpoint class
// exactly. A valid EnvelopeToken is spend authority, not egress consent: it is
// verified when present but never authorizes egress on its own. Local
// loopback providers need no third-party egress consent.
func TestPRReviewNonLocalRequiresExplicitEgressConsent(t *testing.T) {
	root, base, head1, _ := makeTestGitRepo(t)
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	validToken, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V:                      1,
		RootTaskID:             "pr-review-consent-test",
		RemainingDepth:         1,
		RemainingSpawns:        1,
		RemainingVerifications: 1,
		USDCeilingNano:         5_000_000_000,
		ExpiresAtMs:            uint64(now.Add(time.Hour).UnixMilli()),
		Issuer:                 "waylode-host",
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	expiredToken, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V:              1,
		RootTaskID:     "pr-review-consent-test",
		USDCeilingNano: 5_000_000_000,
		ExpiresAtMs:    uint64(now.Add(-time.Minute).UnixMilli()),
		Issuer:         "waylode-host",
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	lowCeilingToken, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V:              1,
		RootTaskID:     "pr-review-consent-test",
		USDCeilingNano: 100,
		ExpiresAtMs:    uint64(now.Add(time.Hour).UnixMilli()),
		Issuer:         "waylode-host",
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	newMod := func() (*PRReviewModule, *[]recordedBedrockCall) {
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		return &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				AllowBuiltinRedaction: true,
				BudgetKey:             &key,
				Now:                   func() time.Time { return now },
			},
			noGateRigor: true,
		}, calls
	}

	rejected := []struct {
		name   string
		params PRReviewParams
	}{
		{
			name: "missing consent and token",
			params: PRReviewParams{
				CheckoutPath:   root,
				BaseSHA:        base,
				HeadSHA:        head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			},
		},
		{
			name: "explicitly unapproved consent",
			params: PRReviewParams{
				CheckoutPath:   root,
				BaseSHA:        base,
				HeadSHA:        head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
				EgressConsent:  &PRReviewEgressConsent{Approved: false},
			},
		},
		{
			name: "mismatched consent provider",
			params: PRReviewParams{
				CheckoutPath:   root,
				BaseSHA:        base,
				HeadSHA:        head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
				EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAnthropicAPI},
			},
		},
		{
			name: "valid envelope token without consent",
			params: PRReviewParams{
				CheckoutPath: root,
				BaseSHA:      base,
				HeadSHA:      head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					EnvelopeToken:   validToken,
				},
			},
		},
		{
			name: "consent names the provider, not the endpoint class",
			params: PRReviewParams{
				CheckoutPath:   root,
				BaseSHA:        base,
				HeadSHA:        head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
				EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: "bedrock"},
			},
		},
		{
			name: "consent endpoint class differs in case",
			params: PRReviewParams{
				CheckoutPath:   root,
				BaseSHA:        base,
				HeadSHA:        head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
				EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: "AWS_Bedrock"},
			},
		},
		{
			name: "approved consent with a malformed envelope token",
			params: PRReviewParams{
				CheckoutPath: root,
				BaseSHA:      base,
				HeadSHA:      head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					EnvelopeToken:   "not-a-valid-token",
				},
				EgressConsent: &PRReviewEgressConsent{Approved: true},
			},
		},
		{
			name: "malformed envelope token",
			params: PRReviewParams{
				CheckoutPath: root,
				BaseSHA:      base,
				HeadSHA:      head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					EnvelopeToken:   "not-a-valid-token",
				},
			},
		},
		{
			name: "expired envelope token",
			params: PRReviewParams{
				CheckoutPath: root,
				BaseSHA:      base,
				HeadSHA:      head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					EnvelopeToken:   expiredToken,
				},
			},
		},
		{
			name: "spend exceeds envelope token ceiling",
			params: PRReviewParams{
				CheckoutPath: root,
				BaseSHA:      base,
				HeadSHA:      head1,
				BudgetEnvelope: PRReviewBudgetEnvelope{
					MaxSpendNanoUSD: 5_000_000_000,
					EnvelopeToken:   lowCeilingToken,
				},
			},
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			mod, calls := newMod()
			raw, err := json.Marshal(tc.params)
			if err != nil {
				t.Fatal(err)
			}
			_, rpcErr := mod.handleReviewPR(t.Context(), raw)
			if rpcErr == nil || rpcErr.Code != ErrBadRequest {
				t.Fatalf("got rpcErr=%+v, want %s", rpcErr, ErrBadRequest)
			}
			if len(*calls) != 0 {
				t.Fatalf("made %d outbound Bedrock call(s) without valid consent, want 0", len(*calls))
			}
		})
	}

	// A valid signed EnvelopeToken together with approved EgressConsent succeeds.
	t.Run("valid envelope token with consent succeeds", func(t *testing.T) {
		mod, calls := newMod()
		raw, _ := json.Marshal(PRReviewParams{
			CheckoutPath: root,
			BaseSHA:      base,
			HeadSHA:      head1,
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 5_000_000_000,
				EnvelopeToken:   validToken,
			},
			EgressConsent: &PRReviewEgressConsent{Approved: true},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), raw)
		if rpcErr != nil {
			t.Fatalf("handleReviewPR with valid EnvelopeToken and consent failed: %+v", rpcErr)
		}
		if res := out.(PRReviewResult); !res.OK || len(*calls) != 2 {
			t.Fatalf("expected OK=true and 2 Bedrock calls, got OK=%v calls=%d", res.OK, len(*calls))
		}
	})

	// Valid structured EgressConsent matching endpointClass succeeds.
	t.Run("matching egress consent succeeds", func(t *testing.T) {
		mod, calls := newMod()
		raw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head1,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), raw)
		if rpcErr != nil {
			t.Fatalf("handleReviewPR with matching EgressConsent failed: %+v", rpcErr)
		}
		if res := out.(PRReviewResult); !res.OK || len(*calls) != 2 {
			t.Fatalf("expected OK=true and 2 Bedrock calls, got OK=%v calls=%d", res.OK, len(*calls))
		}
	})

	// Local loopback provider bypasses third-party egress consent.
	t.Run("local loopback bypasses third-party consent", func(t *testing.T) {
		prov := &stubBYOKProvider{name: "local", model: "qwen", reply: `{"summary":"ok","findings":[]}`}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return prov, "qwen", nil
				},
			},
			noGateRigor: true,
		}
		raw, _ := json.Marshal(PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head1,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
		})
		out, rpcErr := mod.handleReviewPR(t.Context(), raw)
		if rpcErr != nil {
			t.Fatalf("local loopback review failed without third-party consent: %+v", rpcErr)
		}
		if !out.(PRReviewResult).OK {
			t.Fatalf("expected local loopback review OK=true")
		}
	})
}

// isolateHomeForDCRedact points the home directory at an empty temporary
// directory, so DevCouncil's dcredact resolver (PATH, then ~/.local/bin)
// finds no binary installed on the host running the test.
func isolateHomeForDCRedact(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// Non-local reviews must fail closed before LLM egress when dcredact is absent,
// instead of silently downgrading to the narrower builtin Go scrubber.
func TestPRReviewNonLocalFailsClosedWithoutDCRedactBinary(t *testing.T) {
	root, base, head1, _ := makeTestGitRepo(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	pyPath, _ := exec.LookPath("python3")

	// Build a PATH that has git but definitely no dcredact binary. On Windows
	// a link to git.exe in another directory does not run as git: Git for
	// Windows finds its libraries and libexec relative to the directory it was
	// started from, and every git call failed ("checkout_path is not a git work
	// tree") before redaction was reached. There the PATH is git's own
	// directory, checked to hold no dcredact.
	pathDir := t.TempDir()
	if runtime.GOOS == "windows" {
		pathDir = filepath.Dir(gitPath)
		for _, name := range []string{"dcredact", "dcredact.exe"} {
			if _, err := os.Stat(filepath.Join(pathDir, name)); err == nil {
				t.Fatalf("git's directory %s holds %s, so it cannot stand for a PATH without dcredact", pathDir, name)
			}
		}
	} else if err := os.Symlink(gitPath, filepath.Join(pathDir, filepath.Base(gitPath))); err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(PRReviewParams{
		CheckoutPath:   root,
		BaseSHA:        base,
		HeadSHA:        head1,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})

	t.Run("non-local fails closed when dcredact is absent", func(t *testing.T) {
		t.Setenv("PATH", pathDir)
		t.Setenv("DCREDACT_BIN", "")
		// DevCouncil's resolver also searches ~/.local/bin, so a host with
		// dcredact installed there would otherwise satisfy the lookup.
		isolateHomeForDCRedact(t)

		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		// Default PRReviewDeps (RequireRedactBinary: false, AllowBuiltinRedaction: false,
		// RedactBinary: "") must still fail closed for non-local providers.
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock: func() llm.Provider { return fakeBedrockProvider(srv) },
			},
			noGateRigor: true,
		}
		_, rpcErr := mod.handleReviewPR(t.Context(), raw)
		if rpcErr == nil {
			t.Fatal("non-local review succeeded without dcredact; expected fail-closed error")
		}
		if !strings.Contains(strings.ToLower(rpcErr.Message), "dcredact") && !strings.Contains(strings.ToLower(rpcErr.Message), "redaction") {
			t.Fatalf("unexpected error message %q, want mention of dcredact/redaction", rpcErr.Message)
		}
		if len(*calls) != 0 {
			t.Fatalf("made %d Bedrock call(s) without dcredact, want 0", len(*calls))
		}
	})

	t.Run("local loopback without dcredact falls back to builtin", func(t *testing.T) {
		t.Setenv("PATH", pathDir)
		t.Setenv("DCREDACT_BIN", "")
		// DevCouncil's resolver also searches ~/.local/bin, so a host with
		// dcredact installed there would otherwise satisfy the lookup.
		isolateHomeForDCRedact(t)

		localProv := &stubBYOKProvider{name: "local", model: "qwen", reply: `{"summary":"ok","findings":[]}`}
		localMod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return localProv, "qwen", nil
				},
			},
			noGateRigor: true,
		}
		localOut, localErr := localMod.handleReviewPR(t.Context(), raw)
		if localErr != nil {
			t.Fatalf("local loopback review failed without dcredact: %+v", localErr)
		}
		if got := localOut.(PRReviewResult).Redaction; got != "builtin" {
			t.Fatalf("local loopback redaction = %q, want builtin", got)
		}
	})

	// With an executable dcredact binary outside the checkout root, non-local
	// review succeeds and records Redaction == "dcredact" in both result and
	// signed attestation.
	if runtime.GOOS != "windows" && pyPath != "" {
		t.Run("external dcredact succeeds and signs redaction", func(t *testing.T) {
			binDir := t.TempDir()
			fakeRedact := filepath.Join(binDir, "dcredact")
			script := "#!/bin/sh\nexec " + pyPath + ` -c 'import json,sys; req=json.loads(sys.stdin.read()); t=req["text"]; n=len(t.encode("utf-8")); print(json.dumps({"ok":True,"id":"dcredact","component":"dc-redact","schema_version":1,"redaction_ran":True,"text":t,"redacted_lines":0,"redacted_spans":0,"kinds":[],"input_bytes":n,"output_bytes":n}))'` + "\n"
			if err := os.WriteFile(fakeRedact, []byte(script), 0o700); err != nil { //nolint:gosec // G306: test stub executable in TempDir
				t.Fatal(err)
			}
			if _, err := dcredact.New(fakeRedact).Redact(t.Context(), "hello"); err != nil {
				t.Fatalf("fake dcredact stub failed: %v", err)
			}
			pub, priv, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			srv2, calls2 := startFakeBedrock(t, func(int, recordedBedrockCall) string {
				return `{"summary":"ok","findings":[]}`
			})
			okMod := &PRReviewModule{
				Deps: PRReviewDeps{
					NewBedrock:          func() llm.Provider { return fakeBedrockProvider(srv2) },
					RedactBinary:        fakeRedact,
					RequireRedactBinary: true,
					SigningKeyID:        "pinned-dcredact-key",
					SigningKey:          priv,
				},
				noGateRigor: true,
			}
			out, rpcErr := okMod.handleReviewPR(t.Context(), raw)
			if rpcErr != nil {
				t.Fatalf("non-local review with external dcredact failed: %+v", rpcErr)
			}
			res := out.(PRReviewResult)
			if !res.OK {
				t.Fatalf("expected res.OK=true with dcredact, reviewers=%+v", res.ReviewRecord.Reviewers)
			}
			if res.Redaction != "dcredact" {
				t.Fatalf("result.Redaction = %q, want dcredact", res.Redaction)
			}
			if res.Attestation == nil || res.Attestation.Redaction != "dcredact" {
				t.Fatalf("attestation.Redaction = %+v, want dcredact", res.Attestation)
			}
			if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
				t.Fatalf("VerifyPRReviewAttestation failed: %v", err)
			}
			if len(*calls2) != 2 {
				t.Fatalf("expected 2 Bedrock calls with dcredact, got %d", len(*calls2))
			}
		})
	}
}

func TestPRReviewContractSchemaMatchesGoTypesAndIsAdditive(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatalf("parse %s: %v", contractPath, err)
	}
	for name, typ := range map[string]reflect.Type{
		"PRReviewParams": reflect.TypeFor[PRReviewParams](),
		"PRReviewResult": reflect.TypeFor[PRReviewResult](),
	} {
		wantBytes, err := json.MarshalIndent(describeType(typ), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		gotBytes, err := json.MarshalIndent(committed.Types[name], "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if string(gotBytes) != string(wantBytes) {
			t.Fatalf("%s in %s does not match Go type", name, contractPath)
		}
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
		t.Fatalf("committed contract is not strictly additive relative to protocol 1 baseline:\n  - %s", strings.Join(violations, "\n  - "))
	}
}
