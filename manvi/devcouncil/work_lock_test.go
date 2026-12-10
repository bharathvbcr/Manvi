package devcouncil

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// parkedBoard answers every liveness check and parks every Workbench call
// until released, standing for a store that is slow to answer.
type parkedBoard struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (b *parkedBoard) Workbench(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
		return nil, context.Canceled
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *parkedBoard) Valid(context.Context, string, string) (bool, error) {
	return true, nil
}

// Without a process-wide repository lock, a slow create does not block a
// second create from reaching the store, and cancelling a create's context
// returns promptly.
func TestWorkCreateHonoursCancellationWithoutRepoLock(t *testing.T) {
	board := &parkedBoard{release: make(chan struct{}), entered: make(chan struct{})}
	api, err := newWorkAPI(board, WorkBinding{RunID: "cancelrun"})
	if err != nil {
		t.Fatal(err)
	}
	api.repo = localRepositoryID

	create := func(ctx context.Context) tools.Result {
		sess := &Session{}
		sess.adopt("task-1", "token", "owner")
		raw, _ := json.Marshal(map[string]string{"title": "a proposal"})
		return api.create(ctx, sess, tools.Call{ID: "c", Arguments: raw})
	}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		create(context.Background())
	}()
	t.Cleanup(func() {
		close(board.release)
		select {
		case <-firstDone:
		case <-time.After(30 * time.Second):
			t.Error("the first create never finished after the board was released")
		}
	})
	select {
	case <-board.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first create never reached the board")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := make(chan tools.Result, 1)
	go func() { second <- create(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case res := <-second:
		if !res.IsError || !strings.Contains(strings.ToLower(res.Text), "cancel") {
			t.Fatalf("the cancelled create did not report cancellation: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled create did not return promptly")
	}
}

// Cross-process cap accuracy relies on SQLite transaction isolation in dc-store,
// not in-memory Go locks. Two separate store.Client instances (each spawning its
// own dcstore subprocess) racing on the same SQLite database cannot both exceed
// open_proposed_per_repository or created_per_repository_per_hour.
func TestWorkCreateSeparateStoreProcessesCannotExceedCaps(t *testing.T) {
	for _, tc := range []struct {
		name      string
		openCap   int
		hourlyCap int
		wantCap   string
	}{
		{"open_proposed_per_repository", 1, 50, "open_proposed_per_repository"},
		{"created_per_repository_per_hour", 50, 1, "created_per_repository_per_hour"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			envA := f.workEnvFor(t, "procA")
			// Separate store.Client pointing at the exact same SQLite DB spawns
			// an independent dcstore process with no shared Go state.
			clientB := store.New(envA.store.Binary, envA.store.DB)
			t.Cleanup(clientB.Close)

			depsB := f.reg.deps
			depsB.Store = clientB
			depsB.Work = &WorkBinding{RunID: "procB"}
			regB, err := New(depsB)
			if err != nil {
				t.Fatal(err)
			}
			pipeB := tools.NewRegistry(bus.New())
			if err := regB.Register(pipeB); err != nil {
				t.Fatal(err)
			}

			envA.seed("T2", "")
			envA.checkout("TASK-001")
			chkArgs, _ := json.Marshal(map[string]string{"task_id": "T2", "owner": "owner-b"})
			if res := pipeB.Run(context.Background(), tools.Call{ID: "chk", Name: "devcouncil_checkout_task", Arguments: chkArgs}); res.IsError {
				t.Fatalf("checkout T2 for process B failed: %s", res.Text)
			}

			envA.api.caps.openProposed, envA.api.caps.createsPerHour = tc.openCap, tc.hourlyCap
			envA.api.caps.createsPerTask, envA.api.caps.writesPerTask = 100, 100
			regB.work.caps.openProposed, regB.work.caps.createsPerHour = tc.openCap, tc.hourlyCap
			regB.work.caps.createsPerTask, regB.work.caps.writesPerTask = 100, 100

			start := make(chan struct{})
			results := make([]tools.Result, 4)
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					raw, _ := json.Marshal(map[string]string{"title": "cross-proc-" + strconv.Itoa(idx)})
					call := tools.Call{ID: "w1", Name: "work_create_item", Arguments: raw}
					if idx%2 == 0 {
						results[idx] = envA.pipe.Run(context.Background(), call)
					} else {
						results[idx] = pipeB.Run(context.Background(), call)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			created, capped := 0, 0
			for _, res := range results {
				if !res.IsError {
					created++
					continue
				}
				var p refusalPayload
				if err := json.Unmarshal([]byte(res.Text), &p); err != nil {
					t.Fatalf("unexpected non-JSON refusal: %q", res.Text)
				}
				if p.Error != "cap_exceeded" || p.Cap != tc.wantCap {
					t.Errorf("unexpected refusal: %+v, want cap_exceeded/%s", p, tc.wantCap)
				}
				capped++
			}
			if created != 1 || capped != 3 {
				t.Fatalf("got created=%d capped=%d across 4 concurrent cross-process creates at cap=1", created, capped)
			}
			if got := len(envA.agentProposed()); got != 1 {
				t.Fatalf("store holds %d agent-proposed items, want 1", got)
			}
		})
	}
}
