package serve

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// startFakeLappiSocket starts a real Unix-socket server in /tmp (keeping path
// under the 104-byte sun_path cap) that handles one JSON line per connection.
func startFakeLappiSocket(t *testing.T, handler func(reqLine []byte) []byte) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lappi-pr-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "qd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				line, err := r.ReadBytes('\n')
				if err != nil && len(line) == 0 {
					return
				}
				reply := handler(line)
				if reply != nil {
					_, _ = c.Write(append(reply, '\n'))
				}
			}(conn)
		}
	}()
	return sock
}

func lappiOKReply(decision string, score float64, noul bool) []byte {
	val := "null"
	conformal := "null"
	if !noul {
		raw, _ := json.Marshal(decision)
		val = string(raw)
		conformal = "[" + val + "]"
	}
	payload := `{"status":"ok","schema_version":1,"backend":"qd-metal/test","degraded":false,"slots":{"` + LappiPRSlot + `":{"value":` + val + `,"conformal_set":` + conformal + `,"score":0.95,"noul":` + map[bool]string{true: "true", false: "false"}[noul] + `,"degraded":false}}}`
	_ = score
	return []byte(payload)
}

func setupCleanLappiPRRepo(t *testing.T, newA string) (root, base, head, covPath string, dm DevmapClient) {
	t.Helper()
	t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
	root, base, head = linearRepo(t, newA)
	dm = &fakeBlastDevmap{
		data: blastFixture{
			root: root, since: base, head: head, complete: true,
			seeds: []blastSym{{"a.go", "A", 0}},
		}.json(t),
		byKind: map[devmap.QueryKind]string{
			devmapext.QueryClones:   `{"groups":{"items":[]}}`,
			devmapext.QuerySuspects: `{"complete":true,"suspects":[]}`,
		},
	}
	covPath = filepath.Join(t.TempDir(), "cover.out")
	if err := os.WriteFile(covPath, []byte("mode: set\na.go:1.1,5.1 1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, base, head, covPath, dm
}

func TestPRReviewLappiAdapterRealSocketCleanPassSkipsPersonas(t *testing.T) {
	root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")

	var sawReq lappi.Request
	var lappiCalls atomic.Int32
	sock := startFakeLappiSocket(t, func(line []byte) []byte {
		lappiCalls.Add(1)
		if err := json.Unmarshal(line, &sawReq); err != nil {
			t.Errorf("unmarshal lappi request: %v", err)
		}
		return lappiOKReply(LappiPRDecisionPass, 0.95, false)
	})

	srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		return `{"summary":"should not run","findings":[]}`
	})
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
			Devmap:                func(string) DevmapClient { return dm },
			AllowBuiltinRedaction: true,
			SigningKeyID:          "pinned-lappi-test-key",
			SigningKey:            priv,
			LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
		},
	}

	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:  root,
		BaseSHA:       base,
		HeadSHA:       head,
		Repository:    "o/r",
		PullNumber:    42,
		Title:         "Update A to return 2",
		CoveragePath:  covPath,
		EgressConsent: &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 1_000_000_000,
		},
	})
	if rpcErr != nil {
		t.Fatalf("RunPRReview error: %+v", rpcErr)
	}
	if lappiCalls.Load() != 1 {
		t.Fatalf("lappi calls = %d, want 1", lappiCalls.Load())
	}
	if len(*calls) != 0 {
		t.Fatalf("LLM persona calls = %d, want 0 on verified clean Lappi-PR pass", len(*calls))
	}

	// Verify wire request shape sent through devcouncil/lappi.Client.Ask.
	if sawReq.SchemaVersion != 1 || sawReq.Task != LappiPRTask {
		t.Fatalf("lappi request header = (v=%d, task=%q), want (1, %q)", sawReq.SchemaVersion, sawReq.Task, LappiPRTask)
	}
	if len(sawReq.Slots) != 1 || sawReq.Slots[0].Name != LappiPRSlot || sawReq.Slots[0].Type != lappi.SlotChoice {
		t.Fatalf("lappi request slots = %+v, want single choice slot %q", sawReq.Slots, LappiPRSlot)
	}
	decodedCtx, err := base64.StdEncoding.DecodeString(sawReq.ContextB64)
	if err != nil {
		t.Fatalf("decode context_b64: %v", err)
	}
	if len(decodedCtx) != sawReq.ContextLen {
		t.Fatalf("context_len = %d, decoded len = %d", sawReq.ContextLen, len(decodedCtx))
	}
	if !strings.Contains(string(decodedCtx), "func A() int { return 2 }") {
		t.Fatalf("lappi context missing diff content:\n%s", string(decodedCtx))
	}

	// Verify result and signed attestation.
	if !res.OK {
		t.Fatalf("res.OK = false, want true on verified clean Lappi-PR pass")
	}
	if res.Verdict == nil || res.Verdict.Recommendation != PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v, want %s", res.Verdict, PRVerdictNoConcerns)
	}
	if res.LappiFirstPass == nil {
		t.Fatal("res.LappiFirstPass is nil")
	}
	if !res.LappiFirstPass.Enabled || res.LappiFirstPass.Reading != lappi.ModelAnswered.String() || res.LappiFirstPass.Decision != LappiPRDecisionPass || res.LappiFirstPass.Escalated {
		t.Fatalf("unexpected LappiFirstPass = %+v", res.LappiFirstPass)
	}
	if res.Attestation == nil || res.Attestation.LappiFirstPass == nil {
		t.Fatalf("Attestation.LappiFirstPass missing: %+v", res.Attestation)
	}
	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
		t.Fatalf("VerifyPRReviewAttestation failed: %v", err)
	}

	// Tampering with LappiFirstPass in attestation must fail verification.
	tampered := *res.Attestation
	tamperedLappi := *tampered.LappiFirstPass
	tamperedLappi.Escalated = true
	tampered.LappiFirstPass = &tamperedLappi
	if err := VerifyPRReviewAttestation(tampered, res.ReviewRecord.Signature, *res.PRGate, pub); err == nil {
		t.Fatal("tampered attestation.LappiFirstPass verified unexpectedly")
	}
}

func TestPRReviewLappiRedactionAndSecretPathFiltering(t *testing.T) {
	t.Run("scrubs_secrets_and_withholds_secret_paths_before_lappi", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		write := func(name, body string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
		write("main.go", "package main\n")
		gitIn(t, dir, "add", ".")
		gitIn(t, dir, "commit", "-qm", "base")
		base := gitIn(t, dir, "rev-parse", "HEAD")

		processSecret := "MY-SUPER-SECRET-PROCESS-TOKEN-99887766"
		awsKey := "AKIAIOSFODNN7EXAMPLE"
		write("main.go", "package main\n\nconst tok = \""+processSecret+"\"\nconst key = \""+awsKey+"\"\n")
		write(".env", "DB_PASS=UNIQUE-DOTENV-SECRET-VALUE\n")
		gitIn(t, dir, "add", ".")
		gitIn(t, dir, "commit", "-qm", "head")
		head := gitIn(t, dir, "rev-parse", "HEAD")

		scrubber := credentials.NewScrubber()
		scrubber.WatchValue(processSecret, "test")

		var capturedContext string
		fakeLappi := lappiFunc(func(_ context.Context, req lappi.Request) lappi.Result {
			raw, _ := base64.StdEncoding.DecodeString(req.ContextB64)
			capturedContext = string(raw)
			return lappi.Result{Reading: lappi.ModelAbstained}
		})
		fakeLLM := &capturePromptProvider{reply: `{"summary":"ok","findings":[]}`}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return fakeLLM, "fake-model", nil
				},
				CredentialsScrubber:   scrubber,
				AllowBuiltinRedaction: true,
				LappiFirstPass:        fakeLappi,
			},
		}

		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:  dir,
			BaseSHA:       base,
			HeadSHA:       head,
			Title:         "Leak check " + processSecret,
			Description:   "Also " + awsKey,
			EgressConsent: &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAnthropicAPI},
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		for _, leak := range []string{processSecret, awsKey, "UNIQUE-DOTENV-SECRET-VALUE"} {
			if strings.Contains(capturedContext, leak) {
				t.Fatalf("secret %q leaked into Lappi-PR request context:\n%s", leak, capturedContext)
			}
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated {
			t.Fatalf("expected escalation when .env is omitted and Lappi abstained: %+v", res.LappiFirstPass)
		}
	})

	t.Run("redaction_error_fails_closed_without_calling_lappi", func(t *testing.T) {
		repoDir, base, head := initAblationTestRepo(t)
		unarmed := unarmedCredentialCleaner{} // Clean returns credentials.Withheld
		var lappiCalled atomic.Bool
		fakeLappi := lappiFunc(func(_ context.Context, _ lappi.Request) lappi.Result {
			lappiCalled.Store(true)
			return lappi.Result{Reading: lappi.ModelAnswered}
		})
		fakeLLM := &capturePromptProvider{reply: `{"summary":"ok","findings":[]}`}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return fakeLLM, "fake-model", nil
				},
				CredentialsScrubber:   unarmed,
				AllowBuiltinRedaction: true,
				LappiFirstPass:        fakeLappi,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:  repoDir,
			BaseSHA:       base,
			HeadSHA:       head,
			EgressConsent: &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAnthropicAPI},
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if lappiCalled.Load() {
			t.Fatal("LappiFirstPass.Ask must NOT be called when egress.ScrubText fails")
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || res.LappiFirstPass.Reading != lappi.NotAsked.String() || !strings.Contains(res.LappiFirstPass.EscalationReason, "redaction") {
			t.Fatalf("unexpected LappiFirstPass on redaction failure: %+v", res.LappiFirstPass)
		}
	})
}

func TestPRReviewLappiFailClosedEscalations(t *testing.T) {
	t.Run("timeout_escalates", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			time.Sleep(500 * time.Millisecond)
			return lappiOKReply(LappiPRDecisionPass, 0.95, false)
		})
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			LappiTimeoutMS: 80,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(*calls) < 2 {
			t.Fatalf("expected full multi-persona review on timeout, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || res.LappiFirstPass.Reading != lappi.Unavailable.String() || res.LappiFirstPass.Kind != lappi.UnavailableDeadline {
			t.Fatalf("unexpected LappiFirstPass on timeout: %+v", res.LappiFirstPass)
		}
	})

	t.Run("calibration_entry_missing_refusal_escalates", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			return []byte(`{"status":"refused","schema_version":1,"refusal":{"kind":"calibration_entry_missing"},"message":"no calibration"}`)
		})
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(*calls) < 2 {
			t.Fatalf("expected escalation on calibration_entry_missing refusal, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || res.LappiFirstPass.Reading != lappi.RequestRefused.String() || res.LappiFirstPass.Kind != "calibration_entry_missing" {
			t.Fatalf("unexpected LappiFirstPass on refusal: %+v", res.LappiFirstPass)
		}
	})

	t.Run("abstention_escalates", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			return lappiOKReply("", 0.0, true)
		})
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(*calls) < 2 {
			t.Fatalf("expected escalation on abstention, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || res.LappiFirstPass.Reading != lappi.ModelAbstained.String() {
			t.Fatalf("unexpected LappiFirstPass on abstention: %+v", res.LappiFirstPass)
		}
	})

	t.Run("socket_error_escalates", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		missingSock := filepath.Join("/tmp", "nonexistent-lappi-pr-test.sock")
		_ = os.Remove(missingSock)
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(missingSock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(*calls) < 2 {
			t.Fatalf("expected escalation on missing socket, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || res.LappiFirstPass.Reading != lappi.Unavailable.String() || res.LappiFirstPass.Kind != lappi.UnavailableSocketNotFound {
			t.Fatalf("unexpected LappiFirstPass on socket error: %+v", res.LappiFirstPass)
		}
	})

	t.Run("pr_gate_failure_escalates_even_when_lappi_passes", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A is a stub.\nfunc A() int {\n\tpanic(\"not implemented\")\n}\n")
		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			return lappiOKReply(LappiPRDecisionPass, 0.99, false)
		})
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if res.PRGate == nil || res.PRGate.Outcome != prgate.OutcomeFailure {
			t.Fatalf("expected PRGate failure on stub, got %+v", res.PRGate)
		}
		if len(*calls) < 2 {
			t.Fatalf("expected escalation on PRGate blocker even when Lappi returned pass, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || !strings.Contains(res.LappiFirstPass.EscalationReason, "pr_gate") {
			t.Fatalf("unexpected LappiFirstPass on PRGate failure: %+v", res.LappiFirstPass)
		}
	})

	t.Run("omitted_files_escalate_even_when_lappi_passes", func(t *testing.T) {
		root, base, _, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		// Add a secret-path file so buildPRDiffScope records it in FilesOmitted.
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, root, "add", ".env")
		gitIn(t, root, "commit", "-qm", "add env")
		head := gitIn(t, root, "rev-parse", "HEAD")

		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			return lappiOKReply(LappiPRDecisionPass, 0.99, false)
		})
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"ok","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(res.FilesOmitted) == 0 {
			t.Fatal("expected .env in FilesOmitted")
		}
		if len(*calls) < 2 {
			t.Fatalf("expected escalation when files are omitted even when Lappi returned pass, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || !strings.Contains(res.LappiFirstPass.EscalationReason, "files_omitted") {
			t.Fatalf("unexpected LappiFirstPass on omitted files: %+v", res.LappiFirstPass)
		}
	})
}

func TestPRReviewLappiDisableFlag(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)
	var lappiCalled atomic.Bool
	fakeLappi := lappiFunc(func(_ context.Context, _ lappi.Request) lappi.Result {
		lappiCalled.Store(true)
		return lappi.Result{Reading: lappi.ModelAnswered}
	})
	srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		return `{"summary":"ok","findings":[]}`
	})
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
			AllowBuiltinRedaction: true,
			LappiFirstPass:        fakeLappi,
		},
	}
	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        base,
		HeadSHA:        head,
		DisableLappi:   true,
		EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1_000_000_000},
	})
	if rpcErr != nil {
		t.Fatalf("RunPRReview error: %+v", rpcErr)
	}
	if lappiCalled.Load() {
		t.Fatal("LappiFirstPass.Ask must not be called when DisableLappi is true")
	}
	if len(*calls) < 2 {
		t.Fatalf("expected full review when DisableLappi is true, got %d LLM calls", len(*calls))
	}
	if res.LappiFirstPass == nil || res.LappiFirstPass.Enabled || res.LappiFirstPass.Decision != LappiPRDecisionSkipped || !res.LappiFirstPass.Escalated || !strings.Contains(res.LappiFirstPass.EscalationReason, "--no-lappi") {
		t.Fatalf("unexpected LappiFirstPass with DisableLappi: %+v", res.LappiFirstPass)
	}
}

func TestPRReviewLappiShadowModeMissRateTelemetry(t *testing.T) {
	t.Run("records_miss_when_lappi_passes_but_reviewers_find_blocker", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			return lappiOKReply(LappiPRDecisionPass, 0.95, false)
		})
		srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"found bug","findings":[{"id":"b1","severity":"blocker","category":"logic","confidence":"high","path":"a.go","line":4,"quote":"func A() int { return 2 }","summary":"wrong return value"}]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			LappiShadow:    true,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(*calls) < 2 {
			t.Fatalf("shadow mode must still run full multi-persona review, got %d LLM calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Shadow || !res.LappiFirstPass.Escalated || res.LappiFirstPass.ShadowComparison == nil {
			t.Fatalf("unexpected LappiFirstPass in shadow mode: %+v", res.LappiFirstPass)
		}
		sc := res.LappiFirstPass.ShadowComparison
		if !sc.WouldHaveSkippedReviewers || !sc.MissedFinding || !sc.MissedBlockingOrMajor || sc.FullReviewFindingsCount != 1 || sc.FullReviewBlockingOrMajorCount != 1 {
			t.Fatalf("unexpected ShadowComparison: %+v", sc)
		}
	})

	t.Run("records_no_miss_when_reviewers_also_find_nothing", func(t *testing.T) {
		root, base, head, covPath, dm := setupCleanLappiPRRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		sock := startFakeLappiSocket(t, func(_ []byte) []byte {
			return lappiOKReply(LappiPRDecisionPass, 0.95, false)
		})
		srv, _ := startFakeBedrock(t, func(int, recordedBedrockCall) string {
			return `{"summary":"clean","findings":[]}`
		})
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				Devmap:                func(string) DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				LappiFirstPass:        NewLappiPRAdapter(sock, 2*time.Second),
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   root,
			BaseSHA:        base,
			HeadSHA:        head,
			CoveragePath:   covPath,
			LappiShadow:    true,
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 10_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.ShadowComparison == nil {
			t.Fatalf("expected ShadowComparison: %+v", res.LappiFirstPass)
		}
		sc := res.LappiFirstPass.ShadowComparison
		if !sc.WouldHaveSkippedReviewers || sc.MissedFinding || sc.MissedBlockingOrMajor || sc.FullReviewFindingsCount != 0 {
			t.Fatalf("unexpected ShadowComparison: %+v", sc)
		}
	})
}

type lappiFunc func(ctx context.Context, req lappi.Request) lappi.Result

func (f lappiFunc) Ask(ctx context.Context, req lappi.Request) lappi.Result {
	return f(ctx, req)
}

type unarmedCredentialCleaner struct{}

func (unarmedCredentialCleaner) Clean(string) string {
	return credentials.Withheld
}
