package serve

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// encodedReviewRepo commits a password written between escaped quotes, built
// here so that no such literal is in the source, beside a harmless line of
// escaped text that is to arrive as written.
func encodedReviewRepo(t *testing.T) (repo, base, head, hidden, harmless string) {
	t.Helper()
	repo, base, _, _ = makeTestGitRepo(t)
	hidden = "Xk9fQ2" + strings.Repeat("mT7", 4)
	harmless = `const banner = "a\tb\n \"ok\""`
	body := "package main\n\nfunc A() int { return 10 }\n\n" + harmless + "\n" +
		`const cfg = "db_password = \"` + hidden + `\""` + "\n"
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "a.go")
	gitIn(t, repo, "commit", "-q", "-m", "config")
	return repo, base, gitIn(t, repo, "rev-parse", "HEAD"), hidden, harmless
}

func requireHeldBackInReview(t *testing.T, sent []string, hidden, harmless string) {
	t.Helper()
	if len(sent) == 0 {
		t.Fatal("nothing was sent")
	}
	for i, text := range sent {
		if strings.Contains(text, hidden) {
			t.Errorf("request %d holds the value", i)
		}
		if !strings.Contains(text, harmless) {
			t.Errorf("request %d does not hold the harmless line as written", i)
		}
	}
}

// Reviewers on this machine are sent the review's shared egress.
func TestPRReviewLocalReviewersDoNotReceiveAnEncodedCredential(t *testing.T) {
	repo, base, head, hidden, harmless := encodedReviewRepo(t)
	provider := &stubBYOKProvider{name: "local", reply: `{"summary":"ok","findings":[]}`}
	mod := &PRReviewModule{Deps: PRReviewDeps{NewProvider: func(context.Context) (llm.Provider, string, error) {
		return provider, "qwen", nil
	}, AllowBuiltinRedaction: true}, noGateRigor: true}
	_, rpcErr := mod.RunPRReview(t.Context(), PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head,
		DisableDevCouncil: true, DisableDevMap: true, LappiMode: PRTriageModeOff,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1_000_000}})
	if rpcErr != nil {
		t.Fatalf("%+v", rpcErr)
	}
	var sent []string
	for _, request := range provider.requests() {
		sent = append(sent, sentText(request))
	}
	requireHeldBackInReview(t, sent, hidden, harmless)
}

// Priced reviewers each have a provider of their own.
func TestPRReviewPricedReviewersDoNotReceiveAnEncodedCredential(t *testing.T) {
	repo, base, head, hidden, harmless := encodedReviewRepo(t)
	mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, nil)
	_, rpcErr := mod.RunPRReview(t.Context(), PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head,
		DisableDevCouncil: true, DisableDevMap: true, LappiMode: PRTriageModeOff,
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}})
	if rpcErr != nil {
		t.Fatalf("%+v", rpcErr)
	}
	var sent []string
	for _, call := range *calls {
		sent = append(sent, call.Messages[0].Content[0].Text)
	}
	requireHeldBackInReview(t, sent, hidden, harmless)
}

// Triage runs before any reviewer, with an egress of its own.
func TestPRReviewTriageDoesNotReceiveAnEncodedCredential(t *testing.T) {
	repo, base, head, hidden, harmless := encodedReviewRepo(t)
	var sent []string
	triager := &mockLappiTriager{callback: func(_ context.Context, request lappi.Request) lappi.PRTriageOutcome {
		raw, err := base64.StdEncoding.DecodeString(request.ContextB64)
		if err != nil {
			t.Error(err)
		}
		sent = append(sent, string(raw))
		return lappi.PRTriageOutcome{Reading: lappi.ModelAnswered, Decision: lappi.PRTriageDecisionPass, Pass: true}
	}}
	dm := &countingPRDevmapClient{
		blastJSON: blastFixture{root: repo, since: base, head: head, complete: true}.json(t),
	}
	mod, _ := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
	mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
	_, rpcErr := mod.RunPRReview(t.Context(), PRReviewParams{CheckoutPath: repo, BaseSHA: base, HeadSHA: head,
		Repository: "owner/repo", PullNumber: 7, Title: "Config", DisableDevCouncil: true,
		EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}})
	if rpcErr != nil {
		t.Fatalf("%+v", rpcErr)
	}
	requireHeldBackInReview(t, sent, hidden, harmless)
}
