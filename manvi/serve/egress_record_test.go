package serve

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/dcredacttest"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

// What a person reads when the critic's request is held back: not judged, not
// passed, and what to install.
func TestVerifyWithoutDcredactIsRecordedAsNotJudged(t *testing.T) {
	t.Setenv(dcredact.BinaryEnv, filepath.Join(t.TempDir(), "absent"))
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	h.critic.answer = func(ctx context.Context, _ string, _ int) (string, error) {
		_, err := ModelEgress{}.Guard(ctx, h.repo, &enhancementTestProvider{name: "anthropic", cap: llm.Capability{Model: "test-model"}})
		return "", err
	}
	h.change()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "no criterion was judged")
	requireDegraded(t, record, "was not found")
	requireDegraded(t, record, "analysis suite")
	for _, criterion := range record.Criteria {
		if criterion.Status == devcouncil.CriterionMet {
			t.Fatalf("a criterion is met with no judgement: %+v", criterion)
		}
	}
}

func TestAutomaticSuggestionNamesTextOverTheLimit(t *testing.T) {
	dcredacttest.Use(t)
	runner, sent := egressProbe(t, "anthropic", "")
	_, err := runner.complete(context.Background(), "anthropic", "test-model",
		strings.Repeat("a ", dcredact.MaxTextBytes), []byte("task"), completionLimits{Redact: true})
	requireHeldBack(t, err, sent(), "1 MiB limit", false)
}

func TestEgressReasonNamesTheCause(t *testing.T) {
	failed := func(cause error) error { return fmt.Errorf("%w: %w", redact.ErrRedactionFailed, cause) }
	for want, err := range map[string]error{
		"credentials is not ready":     redact.ErrCredentialScrubberUnarmed,
		"1 MiB limit":                  failed(redact.ErrTextTooLarge),
		"did not finish in time":       failed(context.DeadlineExceeded),
		"did not give a usable answer": redact.ErrRedactionFailed,
	} {
		got := ExplainEgress(err)
		if !errors.Is(got, ErrEgressRedaction) || !strings.Contains(got.Error(), want) || strings.Contains(got.Error(), "install") {
			t.Errorf("%v explained as %v, want %q and no advice to install", err, got, want)
		}
	}
	other := errors.New("the model server is down")
	if got := ExplainEgress(other); got != other { //nolint:errorlint // identity is the point
		t.Errorf("an unrelated error was changed to %v", got)
	}
}

// The cut is matched to what criticPrompt writes after a truncated diff.
func TestCutPartialDiffLineOnACriticPrompt(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds lines"}, nil)
	var prompt string
	h.critic.answer = func(ctx context.Context, text string, criteria int) (string, error) {
		prompt = text
		return allPass(ctx, text, criteria)
	}
	line := "// " + strings.Repeat("x", 96) + " end"
	writeFile(t, h.repo, "pkg/a.go", "package pkg\n"+strings.Repeat(line+"\n", 600))
	h.settled("t", "req-1")
	before, _, found := strings.Cut(CutPartialDiffLine(strings.TrimSpace(prompt)), DiffTruncated)
	if !found {
		t.Fatal("the diff was not truncated")
	}
	before = strings.TrimRight(before, "\n")
	if last := before[strings.LastIndexByte(before, '\n')+1:]; last != "+"+line {
		t.Fatalf("the diff ends in part of a line: %q", last)
	}
}

// A fault from before the settings changed is not reported after them.
func TestAutomaticFaultIsDroppedWhenSettingsChange(t *testing.T) {
	client := automaticFixture(t)
	var calls atomic.Int32
	runner := enhancementTestRunner(t, client, automaticProvider(&calls))
	runner.egressFault, runner.faultRevision = ErrEgressRedaction, 1
	enhancementCall(t, client, "automation.put", `{"id":"profile","request_id":"off","expected_revision":1,"enabled":false}`)
	enhancementCall(t, client, "automation.put", `{"id":"profile","request_id":"on","expected_revision":2,"enabled":true}`)
	if response := automaticRequest(t, client, runner, "wake", "{}", "test-model"); !response.OK {
		t.Fatalf("wake failed: %+v", response)
	}
	automaticState(t, client, runner, "idle")
}

func TestEgressProgramTurnedOffOrNotTakenIsSaidSo(t *testing.T) {
	dcredacttest.Use(t)
	remote := &enhancementTestProvider{name: "anthropic", cap: llm.Capability{Model: "test-model"}}
	for want, program := range map[string]hostprogram.Component{
		"turned off by MANVI_REDACT_BINARY": hostprogram.Setting("MANVI_REDACT_BINARY", "dcredact", "off"),
		"was not taken":                     {Rejected: true},
	} {
		_, err := ModelEgress{Program: program}.Guard(context.Background(), "", remote)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "was not found") {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// cancelAtMarker cancels the runner's job when the text to be redacted holds
// marker, so the redaction that follows is one that was cancelled.
type cancelAtMarker struct {
	runner **EnhancementRunner
	marker string
	hit    *atomic.Bool
}

func (c cancelAtMarker) Clean(text string) string {
	if strings.Contains(text, c.marker) {
		runner := *c.runner
		runner.mu.Lock()
		if runner.active != nil {
			runner.active.cancel()
		}
		runner.mu.Unlock()
		c.hit.Store(true)
	}
	return text
}

// A job cancelled while its text is redacted does not pause the queue.
func TestAutomaticPauseIsNotCausedByACancelledRedaction(t *testing.T) {
	dcredacttest.Use(t)
	client := automaticFixture(t)
	var calls atomic.Int32
	provider := automaticProvider(&calls)
	provider.baseURL = "http://192.0.2.1:8080/v1"
	runner := enhancementTestRunner(t, client, provider)
	var hit atomic.Bool
	runner.SetEgress(ModelEgress{Credentials: cancelAtMarker{&runner, "E42", &hit}})
	if response := automaticRequest(t, client, runner, "wake", "{}", "test-model"); !response.OK {
		t.Fatalf("wake failed: %+v", response)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		// Read before asking: the worker acts on a fault once the job is gone.
		runner.mu.Lock()
		running := runner.active != nil
		runner.mu.Unlock()
		if hit.Load() && !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no cancelled job: hit=%v running=%v", hit.Load(), running)
		}
		automaticRequest(t, client, runner, "worker", "{}", "test-model")
		time.Sleep(20 * time.Millisecond)
	}
	response := automaticRequest(t, client, runner, "worker", "{}", "test-model")
	if strings.Contains(string(response.Result), ErrEgressRedaction.Error()) {
		t.Fatalf("a cancelled redaction paused the queue: %s", response.Result)
	}
}
