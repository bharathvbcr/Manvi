package serve

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func initAblationTestRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(childenv.Git(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Foo() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "main.go")
	git("commit", "-qm", "base")
	base = git("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Foo() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("commit", "-qam", "head")
	head = git("rev-parse", "HEAD")
	return dir, base, head
}

func TestPRReviewAblationControls(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)

	extractPromptText := func(req llm.Request) []string {
		var texts []string
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if tb, ok := b.(llm.TextBlock); ok && tb.Text != "" {
					texts = append(texts, tb.Text)
				}
			}
		}
		return texts
	}

	t.Run("disable_devmap_suppresses_devmap_calls_and_slices", func(t *testing.T) {
		devmapCalled := false
		var seenPrompts []string
		fake := &capturePromptProvider{
			reply: `{"summary":"ok","findings":[]}`,
			onReq: func(req llm.Request) {
				seenPrompts = append(seenPrompts, extractPromptText(req)...)
			},
		}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return fake, "fake-model", nil
				},
				Devmap: func(context.Context, string) DevmapClient {
					devmapCalled = true
					return nil
				},
				AllowBuiltinRedaction: true,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:  repoDir,
			BaseSHA:       base,
			HeadSHA:       head,
			DevMapSlices:  []PRDevMapSlice{{Path: "main.go", ImpactedSymbols: []string{"pkg.ShouldBeOmitted"}}},
			DisableDevMap: true,
			EgressConsent: &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAnthropicAPI},
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if devmapCalled {
			t.Fatal("Devmap factory must not be called when DisableDevMap is true")
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactSkipped {
			t.Fatalf("DevMapImpact = %+v, want skipped", res.DevMapImpact)
		}
		if !strings.Contains(res.DevMapImpact.Reason, "--no-devmap") {
			t.Fatalf("DevMapImpact.Reason = %q, want mention of --no-devmap", res.DevMapImpact.Reason)
		}
		if res.DevMapContext == nil || res.DevMapContext.Clones.Status != PRDevMapImpactSkipped {
			t.Fatalf("DevMapContext = %+v, want clones skipped", res.DevMapContext)
		}
		for _, p := range seenPrompts {
			if strings.Contains(p, "pkg.ShouldBeOmitted") {
				t.Fatalf("prompt should not include caller DevMap slices when DisableDevMap is true")
			}
			if strings.Contains(p, "DevMap call-graph slices") {
				t.Fatalf("prompt should not include DevMap slices when DisableDevMap is true")
			}
		}
	})

	t.Run("disable_devcouncil_skips_prgate_and_omits_gate_prompt_section", func(t *testing.T) {
		var seenPrompts []string
		fake := &capturePromptProvider{
			reply: `{"summary":"ok","findings":[]}`,
			onReq: func(req llm.Request) {
				seenPrompts = append(seenPrompts, extractPromptText(req)...)
			},
		}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return fake, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAnthropicAPI},
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if res.PRGate == nil || res.PRGate.Mode != "off" || res.PRGate.Outcome != prgate.OutcomeSkipped {
			t.Fatalf("PRGate = %+v, want mode=off outcome=skipped", res.PRGate)
		}
		if res.Coverage == nil || !strings.Contains(res.Coverage.SkippedReason, "--no-devcouncil") {
			t.Fatalf("Coverage = %+v, want skipped reason mentioning --no-devcouncil", res.Coverage)
		}
		for _, p := range seenPrompts {
			if strings.Contains(p, "--- DevCouncil PR gate") {
				t.Fatalf("prompt should not include DevCouncil PR gate section when DisableDevCouncil is true")
			}
		}
	})

	t.Run("disable_both_devmap_and_devcouncil", func(t *testing.T) {
		fake := &capturePromptProvider{
			reply: `{"summary":"ok","findings":[]}`,
		}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return fake, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableDevMap:     true,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAnthropicAPI},
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactSkipped {
			t.Fatalf("DevMapImpact = %+v, want skipped", res.DevMapImpact)
		}
		if res.PRGate == nil || res.PRGate.Outcome != prgate.OutcomeSkipped {
			t.Fatalf("PRGate = %+v, want skipped", res.PRGate)
		}
	})
}

type capturePromptProvider struct {
	reply string
	onReq func(llm.Request)
}

func (p *capturePromptProvider) Name() string { return "anthropic" }

func (p *capturePromptProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 128000, MaxOutputTokens: 8192}, true
}

func (p *capturePromptProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	if p.onReq != nil {
		p.onReq(req)
	}
	return &ablationStaticStream{
		resp: llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: p.reply}},
			},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
		},
	}, nil
}

type ablationStaticStream struct {
	resp llm.Response
}

func (s *ablationStaticStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *ablationStaticStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *ablationStaticStream) Close() error                    { return nil }
