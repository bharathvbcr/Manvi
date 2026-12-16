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

type ablationStaticStream struct {
	resp llm.Response
}

func (s *ablationStaticStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *ablationStaticStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *ablationStaticStream) Close() error                    { return nil }

type capturePromptProvider struct {
	prompts []string
}

func (p *capturePromptProvider) Name() string { return "anthropic" }

func (p *capturePromptProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 128000, MaxOutputTokens: 8192}, true
}

func (p *capturePromptProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	var b strings.Builder
	for _, m := range req.Messages {
		for _, c := range m.Content {
			if tb, ok := c.(llm.TextBlock); ok {
				b.WriteString(tb.Text)
			}
		}
	}
	p.prompts = append(p.prompts, b.String())
	return &ablationStaticStream{
		resp: llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: `{"summary":"ok","findings":[]}`}},
			},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 60, OutputTokens: 20},
		},
	}, nil
}

func initAblationGitRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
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

func TestPRReviewAblationFlags(t *testing.T) {
	repo, base, head := initAblationGitRepo(t)

	t.Run("disable_devmap_skips_impact_context_and_slices", func(t *testing.T) {
		prov := &capturePromptProvider{}
		devmapCalled := false
		mod := &PRReviewModule{
			noGateRigor: true,
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return prov, "fake-model", nil
				},
				Devmap: func(string) DevmapClient {
					devmapCalled = true
					return nil
				},
				AllowBuiltinRedaction: true,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath: repo,
			BaseSHA:      base,
			HeadSHA:      head,
			EgressConsent: &PRReviewEgressConsent{
				Approved: true,
				Provider: PRReviewEndpointAnthropicAPI,
			},
			DevMapSlices: []PRDevMapSlice{{
				Path:            "main.go",
				ImpactedSymbols: []string{"pkg.ShouldBeOmitted"},
			}},
			DisableDevMap: true,
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview failed: %+v", rpcErr)
		}
		if devmapCalled {
			t.Fatal("expected Devmap client not to be invoked when DisableDevMap is true")
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactSkipped {
			t.Fatalf("DevMapImpact = %+v, want status=skipped", res.DevMapImpact)
		}
		if !strings.Contains(res.DevMapImpact.Reason, "--no-devmap") {
			t.Fatalf("DevMapImpact.Reason = %q, want mention of --no-devmap", res.DevMapImpact.Reason)
		}
		if res.DevMapContext == nil || res.DevMapContext.Clones.Status != PRDevMapImpactSkipped {
			t.Fatalf("DevMapContext = %+v, want clones skipped", res.DevMapContext)
		}
		for _, prompt := range prov.prompts {
			if strings.Contains(prompt, "pkg.ShouldBeOmitted") {
				t.Fatalf("expected caller DevMapSlices to be omitted from prompt when DisableDevMap is true")
			}
			if strings.Contains(prompt, "DevMap call-graph slices") {
				t.Fatalf("expected DevMap slices section to be omitted when DisableDevMap is true")
			}
		}
	})

	t.Run("disable_devcouncil_skips_prgate_and_prompt_section", func(t *testing.T) {
		prov := &capturePromptProvider{}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return prov, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath: repo,
			BaseSHA:      base,
			HeadSHA:      head,
			EgressConsent: &PRReviewEgressConsent{
				Approved: true,
				Provider: PRReviewEndpointAnthropicAPI,
			},
			DisableDevCouncil: true,
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview failed: %+v", rpcErr)
		}
		if res.PRGate == nil {
			t.Fatal("expected PRGate report to be present with skipped outcome")
		}
		if res.PRGate.Mode != "off" || res.PRGate.Outcome != prgate.OutcomeSkipped {
			t.Fatalf("PRGate = {Mode:%q Outcome:%q}, want {Mode:\"off\" Outcome:%q}", res.PRGate.Mode, res.PRGate.Outcome, prgate.OutcomeSkipped)
		}
		if res.Coverage == nil || !strings.Contains(res.Coverage.SkippedReason, "--no-devcouncil") {
			t.Fatalf("Coverage = %+v, want skipped reason mentioning --no-devcouncil", res.Coverage)
		}
		for _, prompt := range prov.prompts {
			if strings.Contains(prompt, "DevCouncil PR gate") {
				t.Fatalf("expected DevCouncil PR gate section to be omitted from prompt when DisableDevCouncil is true")
			}
		}
	})

	t.Run("disable_both_devmap_and_devcouncil", func(t *testing.T) {
		prov := &capturePromptProvider{}
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return prov, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
			},
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath: repo,
			BaseSHA:      base,
			HeadSHA:      head,
			EgressConsent: &PRReviewEgressConsent{
				Approved: true,
				Provider: PRReviewEndpointAnthropicAPI,
			},
			DisableDevMap:     true,
			DisableDevCouncil: true,
			BudgetEnvelope: PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: 1_000_000_000,
			},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview failed: %+v", rpcErr)
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != PRDevMapImpactSkipped {
			t.Fatalf("DevMapImpact = %+v, want skipped", res.DevMapImpact)
		}
		if res.PRGate == nil || res.PRGate.Outcome != prgate.OutcomeSkipped {
			t.Fatalf("PRGate = %+v, want skipped", res.PRGate)
		}
	})
}
