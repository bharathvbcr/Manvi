package serve

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// progressReply reports one finding both default reviewers make, so the count
// before and after repeats are merged differs.
const progressReply = `{"summary":"ok","findings":[{"id":"f1","severity":"major","category":"bug","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Check 10"}]}`

type progressLog struct {
	mu     sync.Mutex
	events []PRReviewProgress
}

func (l *progressLog) add(p PRReviewProgress) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, p)
}

func (l *progressLog) all() []PRReviewProgress {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func progressModule(respond func(persona string) (string, error), onProgress func(PRReviewProgress)) *PRReviewModule {
	prov := &scriptedLocalProvider{
		window: 128_000, maxOutput: 8192,
		responder: func(persona string, _ int, _ llm.Request) (string, llm.Usage, llm.StopReason, error) {
			text, err := respond(persona)
			return text, llm.Usage{InputTokens: 10, OutputTokens: 5}, llm.StopEndTurn, err
		},
	}
	return &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(context.Context) (llm.Provider, string, error) { return prov, "local-model", nil },
			OnProgress:  onProgress,
		},
		noGateRigor: true,
	}
}

func progressParams(repo, base, head string) PRReviewParams {
	return PRReviewParams{
		CheckoutPath: repo, BaseSHA: base, HeadSHA: head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 100_000_000},
	}
}

func alwaysReply(string) (string, error) { return progressReply, nil }

func TestPRReviewProgressReportsEveryPhaseAndReviewer(t *testing.T) {
	repo, base, head, _ := makeTestGitRepo(t)
	var log progressLog
	res, rpcErr := progressModule(alwaysReply, log.add).RunPRReview(t.Context(), progressParams(repo, base, head))
	if rpcErr != nil {
		t.Fatalf("RunPRReview: %+v", rpcErr)
	}
	if len(res.ReviewRecord.Findings) != 1 {
		t.Fatalf("findings = %d, want the two reports merged into 1", len(res.ReviewRecord.Findings))
	}
	want := []PRReviewProgress{
		{Phase: PRReviewPhaseScope},
		{Phase: PRReviewPhaseGate},
		{Phase: PRReviewPhaseTriage},
		{Phase: PRReviewPhaseContext, ReviewersTotal: 2},
		{Phase: PRReviewPhaseReviewing, ReviewersTotal: 2},
		{Phase: PRReviewPhaseReviewing, ReviewersDone: 1, ReviewersTotal: 2, Findings: 1},
		{Phase: PRReviewPhaseReviewing, ReviewersDone: 2, ReviewersTotal: 2, Findings: 2},
		{Phase: PRReviewPhasePlacing, ReviewersDone: 2, ReviewersTotal: 2, Findings: 2},
		{Phase: PRReviewPhaseSigning, ReviewersDone: 2, ReviewersTotal: 2, Findings: 1},
	}
	if got := log.all(); !slices.Equal(got, want) {
		t.Fatalf("progress =\n%+v\nwant\n%+v", got, want)
	}
}

func TestPRReviewProgressOmitsPhasesTheReviewDoesNotRun(t *testing.T) {
	repo, base, head, _ := makeTestGitRepo(t)
	phases := func(events []PRReviewProgress) []PRReviewPhase {
		var out []PRReviewPhase
		for _, e := range events {
			if len(out) == 0 || out[len(out)-1] != e.Phase {
				out = append(out, e.Phase)
			}
		}
		return out
	}

	t.Run("no gate and no triage", func(t *testing.T) {
		var log progressLog
		params := progressParams(repo, base, head)
		params.DisableDevCouncil, params.DisableLappi = true, true
		if _, rpcErr := progressModule(alwaysReply, log.add).RunPRReview(t.Context(), params); rpcErr != nil {
			t.Fatalf("RunPRReview: %+v", rpcErr)
		}
		want := []PRReviewPhase{PRReviewPhaseScope, PRReviewPhaseContext, PRReviewPhaseReviewing, PRReviewPhasePlacing, PRReviewPhaseSigning}
		if got := phases(log.all()); !slices.Equal(got, want) {
			t.Fatalf("phases = %v, want %v", got, want)
		}
	})

	t.Run("fast pass asks no reviewer", func(t *testing.T) {
		var log progressLog
		mod, _ := newFakeBedrockModule(t, progressReply, &mockLappiTriager{})
		mod.Deps.Devmap = func(context.Context, string) DevmapClient {
			return &recordingDevmapClient{baseSHA: base, headSHA: head, root: repo}
		}
		mod.Deps.OnProgress = log.add
		params := progressParams(repo, base, head)
		params.DisableDevCouncil = true
		if _, rpcErr := mod.RunPRReview(t.Context(), params); rpcErr != nil {
			t.Fatalf("RunPRReview: %+v", rpcErr)
		}
		want := []PRReviewProgress{{Phase: PRReviewPhaseScope}, {Phase: PRReviewPhaseTriage}, {Phase: PRReviewPhaseSigning}}
		if got := log.all(); !slices.Equal(got, want) {
			t.Fatalf("progress = %+v, want %+v", got, want)
		}
	})
}

// The second reviewer answers only once the first has been reported, so this
// passes only if a finished reviewer is reported while another still runs. The
// first one fails, which still counts as finished.
func TestPRReviewProgressReportsAReviewerWhileAnotherRuns(t *testing.T) {
	repo, base, head, _ := makeTestGitRepo(t)
	firstReported := make(chan struct{})
	mod := progressModule(func(persona string) (string, error) {
		if persona == "security-auditor" {
			return "", errors.New("the model is down")
		}
		select {
		case <-firstReported:
			return progressReply, nil
		case <-time.After(10 * time.Second):
			return "", errors.New("the finished reviewer was never reported")
		}
	}, func(p PRReviewProgress) {
		if p.Phase == PRReviewPhaseReviewing && p.ReviewersDone == 1 {
			close(firstReported)
		}
	})
	res, rpcErr := mod.RunPRReview(t.Context(), progressParams(repo, base, head))
	if rpcErr != nil {
		t.Fatalf("RunPRReview: %+v", rpcErr)
	}
	if len(res.ReviewRecord.Findings) != 1 {
		t.Fatalf("findings = %d, want 1 from the second reviewer (reviewers %+v)", len(res.ReviewRecord.Findings), res.ReviewRecord.Reviewers)
	}
}

// Whatever the callback does, the review returns the result it returns with no
// callback at all.
func TestPRReviewProgressCallbackCannotAffectTheReview(t *testing.T) {
	repo, base, head, _ := makeTestGitRepo(t)
	release := make(chan struct{})
	defer close(release)
	outcome := func(t *testing.T, onProgress func(PRReviewProgress)) string {
		t.Helper()
		res, rpcErr := progressModule(alwaysReply, onProgress).RunPRReview(t.Context(), progressParams(repo, base, head))
		if rpcErr != nil {
			t.Fatalf("RunPRReview: %+v", rpcErr)
		}
		raw, err := json.Marshal([]any{res.OK, res.Verdict, res.Comments, res.Summary, res.ReviewRecord.Findings, res.ReviewRecord.Reviewers})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	want := outcome(t, nil)
	for name, callback := range map[string]func(PRReviewProgress){
		"panics":              func(PRReviewProgress) { panic("callback bug") },
		"blocks":              func(PRReviewProgress) { <-release },
		"ends its goroutine":  func(PRReviewProgress) { runtime.Goexit() },
		"changes what it got": func(p PRReviewProgress) { p.Phase, p.ReviewersTotal = "x", -1; _ = p },
	} {
		t.Run(name, func(t *testing.T) {
			if got := outcome(t, callback); got != want {
				t.Fatalf("result changed:\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestPRProgressEmitter(t *testing.T) {
	t.Run("nil does nothing", func(t *testing.T) {
		e := newPRProgressEmitter(nil)
		if e != nil {
			t.Fatal("an emitter was built with no callback")
		}
		e.enter(PRReviewPhaseScope)
		e.reviewerFinished(1)
		e.close()
	})

	t.Run("reviewers finishing together are counted in order", func(t *testing.T) {
		var log progressLog
		e := newPRProgressEmitter(log.add)
		var wg sync.WaitGroup
		for range maxPRReviewPersonas {
			wg.Go(func() { e.reviewerFinished(2) })
		}
		wg.Wait()
		e.close()
		e.close()
		e.enter(PRReviewPhaseSigning) // after close: dropped, not a panic
		got := log.all()
		if len(got) != maxPRReviewPersonas {
			t.Fatalf("events = %d, want %d", len(got), maxPRReviewPersonas)
		}
		for i, p := range got {
			if p.ReviewersDone != i+1 || p.Findings != 2*(i+1) {
				t.Fatalf("event %d = %+v", i, p)
			}
		}
	})

	t.Run("a panic does not lose later events", func(t *testing.T) {
		var log progressLog
		e := newPRProgressEmitter(func(p PRReviewProgress) {
			if p.Phase == PRReviewPhaseScope {
				panic("once")
			}
			log.add(p)
		})
		e.enter(PRReviewPhaseScope)
		e.enter(PRReviewPhaseGate)
		e.close()
		if got := log.all(); len(got) != 1 || got[0].Phase != PRReviewPhaseGate {
			t.Fatalf("events = %+v, want gate", got)
		}
	})

	t.Run("a hung callback costs the drain and gets nothing after it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			calls := 0
			e := newPRProgressEmitter(func(PRReviewProgress) { calls++; <-release })
			started := time.Now()
			for range 10 * prProgressQueueSize { // more than the queue holds
				e.enter(PRReviewPhaseReviewing)
			}
			if waited := time.Since(started); waited != 0 {
				t.Fatalf("reporting waited %v for the callback", waited)
			}
			e.close()
			if waited := time.Since(started); waited != prProgressDrain {
				t.Fatalf("close took %v, want %v", waited, prProgressDrain)
			}
			close(release)
			synctest.Wait()
			if calls != 1 {
				t.Fatalf("calls = %d, want only the one that hung", calls)
			}
		})
	})
}
