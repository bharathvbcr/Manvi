package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// orderedDevmap answers every context part. hold, when set, is asked before
// each answer, so a test chooses which part finishes first.
type orderedDevmap struct {
	snap     *devmap.Status
	extended map[devmap.QueryKind]string
	trace    string
	dead     devmap.DeadResult
	hold     func(part string)

	inFlight, peak atomic.Int32
}

func (d *orderedDevmap) answer(part string) func() {
	n := d.inFlight.Add(1)
	for {
		p := d.peak.Load()
		if n <= p || d.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if d.hold != nil {
		d.hold(part)
	}
	return func() { d.inFlight.Add(-1) }
}

func (d *orderedDevmap) Status(context.Context) (*devmap.Status, error) { return d.snap, nil }

func (d *orderedDevmap) Advanced(context.Context, devmap.AdvancedQuery) (devmap.AdvancedResult, error) {
	defer d.answer("traces")()
	return devmap.AdvancedResult{Data: json.RawMessage(d.trace), Index: d.snap}, nil
}

func (d *orderedDevmap) Dead(context.Context) (devmap.DeadResult, error) {
	defer d.answer("dead")()
	return d.dead, nil
}

func (d *orderedDevmap) Extended(_ context.Context, q devmapext.Query) (devmap.AdvancedResult, error) {
	part := map[devmap.QueryKind]string{devmapext.QueryClones: "clones", devmapext.QuerySuspects: "suspects"}[q.Kind]
	if part == "" {
		part = "skeletons"
	}
	defer d.answer(part)()
	data, ok := d.extended[q.Kind]
	if !ok {
		return devmap.AdvancedResult{}, fmt.Errorf("no %s answer", q.Kind)
	}
	return devmap.AdvancedResult{Data: json.RawMessage(data), Index: d.snap}, nil
}

// contextFixture is a review whose five context parts all have something to
// say, so a part landing in another's place, or late, would show.
func contextFixture(t *testing.T) (*orderedDevmap, string, string, prDiffScope) {
	t.Helper()
	root, base, head, bSource := cloneRepo(t)
	snap := &devmap.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7}
	dm := &orderedDevmap{
		snap: snap,
		extended: map[devmap.QueryKind]string{
			devmapext.QueryClones:    clonesAnswer(t, bSource),
			devmapext.QuerySkeleton:  `{"file":"c.go","items":[{"kind":"Function","qualified_name":"c.go::Left","start_line":10,"end_line":80}]}`,
			devmapext.QueryNeighbors: `{"neighbors":[]}`,
			devmapext.QuerySuspects:  `{"complete":true,"suspects":[{"commit":"abc1234","author":"alice","evidence":"edit","score":100,"nearest_distance":1,"touched":[{"qualified_name":"a.go::Clamp"}]}]}`,
		},
		trace: `{"items":[{"source_file":"a.go","source_symbol":"a.go::Clamp","target_file":"a.go","target_symbol":"a.go::Helper","edge_kind":"Calls","confidence":0.95}]}`,
		dead: devmap.DeadResult{Index: snap, Result: devmap.Result[devmap.DeadSymbol]{Items: []devmap.DeadSymbol{
			{FilePath: "a.go", Name: "unusedHelper", Confidence: 0.9},
		}}},
	}
	scope := prDiffScope{
		DiffText:      "diff --git a/a.go b/a.go\n",
		FilesReviewed: []string{"a.go"},
		FilesOmitted:  []PRFileOmission{{Path: "c.go", Reason: PROmitBudget}},
		Impact: prImpactView{
			index:  snap,
			report: PRDevMapImpact{Status: PRDevMapImpactUsed, Since: base},
			blast: &devmap.Blast{Seeds: []devmap.BlastSeed{
				{FilePath: "a.go", QualifiedName: "a.go::Clamp"},
				{FilePath: "a.go", QualifiedName: "a.go::Helper"},
			}},
		},
	}
	return dm, root, head, scope
}

// sequentialPRContext asks the parts one after another, as buildPRContext did
// before it asked for them together.
func sequentialPRContext(m *PRReviewModule, dm *orderedDevmap, root, head string, scope prDiffScope) prContextView {
	ctx := context.Background()
	var v prContextView
	v.report.Clones, v.clones = m.prClones(ctx, dm, root, head, scope)
	v.report.Skeletons, v.skeletons = prSkeletons(ctx, dm, scope.Impact.index, scope.FilesOmitted)
	traces, tracePaths := prTraces(ctx, dm, scope)
	v.report.Traces, v.traces = &traces, tracePaths
	deps, depItems := prDependents(ctx, dm, newPRHeadFiles(root, head, keepText), scope, prCallerView{}, prDependentCodeOn())
	v.report.Dependents, v.dependents = &deps, depItems
	dead, deadItems := prDead(ctx, dm, scope)
	v.report.Dead, v.dead = &dead, deadItems
	suspects, suspectItems := prSuspects(ctx, dm, root, scope)
	v.report.Suspects, v.suspects = &suspects, suspectItems
	return v
}

func contextPrompt(scope prDiffScope, v prContextView) string {
	return buildIsolatedPersonaPrompt(PRReviewPersona{ID: "p", Persona: "p"}, prResolvedRubric{}, PRReviewParams{}, scope, prgate.Report{}, v, "")
}

// Whichever part answers first, the context and the prompt built from it are
// the ones asking in turn produced.
func TestPRContextPartsRunTogetherAndReadTheSame(t *testing.T) {
	dm, root, head, scope := contextFixture(t)
	mod := &PRReviewModule{Deps: PRReviewDeps{Devmap: func(context.Context, string) DevmapClient { return dm }}}
	want := sequentialPRContext(mod, dm, root, head, scope)
	if dm.peak.Load() != 1 {
		t.Fatalf("the reference asked %d at once, want one", dm.peak.Load())
	}
	for name, n := range map[string]int{"clones": len(want.clones), "skeletons": len(want.skeletons), "traces": len(want.traces), "dead": len(want.dead), "suspects": len(want.suspects)} {
		if n == 0 {
			t.Fatalf("the reference has no %s, so this test would prove nothing about them: %+v", name, want.report)
		}
	}
	wantPrompt := contextPrompt(scope, want)

	parts := []string{"clones", "skeletons", "suspects", "traces", "dead"}
	for i, last := range parts {
		t.Run(last+" last", func(t *testing.T) {
			dm.peak.Store(0)
			// The part under test answers only once another has, and each of
			// the rest is delayed differently.
			var once sync.Once
			answered := make(chan struct{})
			dm.hold = func(part string) {
				if part == last {
					<-answered
					return
				}
				time.Sleep(time.Duration((slices.Index(parts, part)+i)%len(parts)) * time.Millisecond)
				once.Do(func() { close(answered) })
			}
			got := mod.buildPRContext(context.Background(), root, head, scope, newPRHeadFiles(root, head, keepText), prCallerView{})
			if !reflect.DeepEqual(got, want) {
				t.Errorf("context = %+v\nwant %+v", got, want)
			}
			if p := contextPrompt(scope, got); p != wantPrompt {
				t.Errorf("prompt differs from the sequential one:\n%s\nwant:\n%s", p, wantPrompt)
			}
			if p := dm.peak.Load(); p < 2 || p > maxPRContextQueries {
				t.Errorf("%d queries in flight at most, want 2 to %d", p, maxPRContextQueries)
			}
		})
	}
}

func TestRunPRContextPartsKeepsToItsLimit(t *testing.T) {
	const limit, total = 3, 9
	var running, peak, done atomic.Int32
	full := make(chan struct{})
	parts := make([]func(), total)
	for i := range parts {
		parts[i] = func() {
			n := running.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			if n == limit && done.Load() == 0 {
				close(full)
			}
			<-full // held until the limit is reached, so the limit is really used
			done.Add(1)
			running.Add(-1)
		}
	}
	runPRContextParts(limit, parts...)
	if peak.Load() != limit || done.Load() != total {
		t.Fatalf("peak %d, finished %d; want %d and %d", peak.Load(), done.Load(), limit, total)
	}
}

// A panic reaches the caller's goroutine, where the op recovers it. Left on
// the part's own goroutine it would end the whole host.
func TestRunPRContextPartsRaisesAPanicOnTheCaller(t *testing.T) {
	var finished atomic.Bool
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(fmt.Sprint(r), "boom") {
			t.Fatalf("recovered %v, want the part's panic", r)
		}
		if !finished.Load() {
			t.Error("the panic was raised before the other part finished")
		}
	}()
	runPRContextParts(2, func() { panic("boom") }, func() {
		time.Sleep(5 * time.Millisecond)
		finished.Store(true)
	})
}
