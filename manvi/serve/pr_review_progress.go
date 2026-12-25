package serve

import (
	"sync"
	"sync/atomic"
	"time"
)

// PRReviewProgressSchema names the wire form of one PRReviewProgress, for a
// host that writes progress somewhere another program reads it.
const PRReviewProgressSchema = "manvi.review_progress/v1"

// PRReviewPhase is a step of RunPRReview. The set is closed: a reader refuses
// a name it does not know, so a new phase needs a new schema version.
type PRReviewPhase string

// The phases, in the order a review enters them. A review enters only the ones
// it runs: a review with no DevCouncil gate skips gate, one with Lappi-PR off
// skips triage, and one that triage settles without a model goes from triage
// to signing.
const (
	// PRReviewPhaseScope finds the merge base, the diff and its blast radius.
	PRReviewPhaseScope PRReviewPhase = "scope"
	// PRReviewPhaseGate runs the deterministic gate and verification checks.
	PRReviewPhaseGate PRReviewPhase = "gate"
	// PRReviewPhaseTriage decides whether the change needs the reviewers.
	PRReviewPhaseTriage PRReviewPhase = "triage"
	// PRReviewPhaseContext gathers what the reviewers are shown and fits it to
	// the budget.
	PRReviewPhaseContext PRReviewPhase = "context"
	// PRReviewPhaseReviewing runs the reviewers. It is reported once when they
	// start and once more as each of them finishes.
	PRReviewPhaseReviewing PRReviewPhase = "reviewing"
	// PRReviewPhasePlacing places the findings on the diff, merges repeats and
	// runs the opt-in second check of them.
	PRReviewPhasePlacing PRReviewPhase = "placing"
	// PRReviewPhaseSigning scrubs, builds and signs the review record, and runs
	// the opt-in auto-fix after it.
	PRReviewPhaseSigning PRReviewPhase = "signing"
)

// PRReviewProgress is where a review has got to. It is a phase and counts and
// must stay that way: it leaves the review without passing the egress scrub, so
// it may never carry a path, a title, a persona name or model text.
type PRReviewProgress struct {
	Phase PRReviewPhase `json:"phase"`
	// ReviewersDone counts reviewers that have finished, whether they answered,
	// failed or were cancelled. It is not a count of passes.
	ReviewersDone int `json:"reviewers_done"`
	// ReviewersTotal is zero until the review knows how many reviewers it will
	// ask, and stays zero when triage asks none.
	ReviewersTotal int `json:"reviewers_total"`
	// Findings is how many findings the finished reviewers reported. It can
	// fall on entering signing, once repeats of one finding have been merged.
	Findings int `json:"findings"`
}

const (
	// prProgressQueueSize holds every event one review can emit (one per phase
	// and one per reviewer), so a slow callback loses none of them.
	prProgressQueueSize = 7 + maxPRReviewPersonas
	// prProgressDrain is how long a finished review waits for its last events
	// to be delivered. It is all a hung callback can cost.
	prProgressDrain = 250 * time.Millisecond
)

// prProgressEmitter hands progress to PRReviewDeps.OnProgress from a goroutine
// of its own, so nothing the callback does (block, panic, exit) reaches the
// review. A nil emitter is valid and does nothing.
type prProgressEmitter struct {
	mu     sync.Mutex
	state  PRReviewProgress
	closed bool
	events chan PRReviewProgress

	// abandoned stops deliveries still queued when close gave up waiting.
	abandoned atomic.Bool
	delivered chan struct{}
}

func newPRProgressEmitter(callback func(PRReviewProgress)) *prProgressEmitter {
	if callback == nil {
		return nil
	}
	e := &prProgressEmitter{
		events:    make(chan PRReviewProgress, prProgressQueueSize),
		delivered: make(chan struct{}),
	}
	go func() {
		// Deferred, so a callback that ends the goroutine still releases close.
		defer close(e.delivered)
		for event := range e.events {
			if e.abandoned.Load() {
				return
			}
			callPRProgress(callback, event)
		}
	}()
	return e
}

// callPRProgress makes one call and drops its panic: the review it reports on
// is unaffected, and the next event is still worth delivering.
func callPRProgress(callback func(PRReviewProgress), event PRReviewProgress) {
	defer func() { _ = recover() }()
	callback(event)
}

// update changes the state and reports it. Both happen under one lock, so
// reviewers finishing together are reported in the order they are counted.
func (e *prProgressEmitter) update(change func(*PRReviewProgress)) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	change(&e.state)
	select {
	case e.events <- e.state:
	default: // never wait on the callback
	}
}

func (e *prProgressEmitter) enter(phase PRReviewPhase) {
	e.update(func(p *PRReviewProgress) { p.Phase = phase })
}

// enterContext also reports how many reviewers will be asked, known from here.
func (e *prProgressEmitter) enterContext(reviewers int) {
	e.update(func(p *PRReviewProgress) {
		p.Phase, p.ReviewersTotal = PRReviewPhaseContext, reviewers
	})
}

func (e *prProgressEmitter) reviewerFinished(findings int) {
	e.update(func(p *PRReviewProgress) {
		p.ReviewersDone++
		p.Findings += findings
	})
}

// enterSigning also reports the findings left once repeats were merged.
func (e *prProgressEmitter) enterSigning(findings int) {
	e.update(func(p *PRReviewProgress) {
		p.Phase, p.Findings = PRReviewPhaseSigning, findings
	})
}

// close ends the reports, giving the ones already made a short, fixed time to
// be delivered.
func (e *prProgressEmitter) close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	close(e.events)
	e.mu.Unlock()
	select {
	case <-e.delivered:
	case <-time.After(prProgressDrain):
		e.abandoned.Store(true)
	}
}
