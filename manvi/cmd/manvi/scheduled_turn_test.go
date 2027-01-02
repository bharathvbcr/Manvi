package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// These drive a scheduled wake-up the way production does: a terminal session
// runs a turn, /schedule records the wake-up, and the daemon's executor runs it
// against a scripted OpenAI-compatible model.

type scheduledRig struct {
	root  string
	host  *harnessHost
	store *session.Store // the daemon's handle, separate from the terminal's
	model *e2eModel
}

func newScheduledRig(t *testing.T, mode string, reply func(turn int) (map[string]any, string)) *scheduledRig {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(setProjectRootForTest(root))
	model := &e2eModel{reply: reply}
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	t.Setenv("MANVI_LLM_PROVIDER_DEFAULT", "local")
	t.Setenv("MANVI_LLM_LOCAL_BASE_URL", model.start(t))
	t.Setenv("MANVI_LLM_LOCAL_MODEL", "mock-model")

	reg := scheduledTestRegistry(t)
	if err := applyPermissionMode(reg, mode); err != nil {
		t.Fatal(err)
	}
	id, err := session.NewID()
	if err != nil {
		t.Fatal(err)
	}
	s, err := newSessionState(context.Background(), reg, "S1", id, scheduledDeny{})
	if err != nil {
		t.Fatal(err)
	}
	host := &harnessHost{
		reg:           reg,
		sessions:      map[string]*tuiSession{"S1": s},
		sinks:         func(string) ui.Sink { return ui.SinkFunc(func(ui.Event) {}) },
		daemon:        &daemonClient{socketPath: filepath.Join(root, "absent.sock")},
		noDaemonSpawn: true,
		initialOpts:   tuiOptions{permissionMode: mode},
	}
	t.Cleanup(func() { _ = host.closeSessionStore() })
	store := session.NewStore(sessionsDir())
	t.Cleanup(func() { _ = store.Close() })
	return &scheduledRig{root: root, host: host, store: store, model: model}
}

func scheduledTestRegistry(t *testing.T) *flags.Registry {
	t.Helper()
	reg, err := newRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

type scheduledDeny struct{}

func (scheduledDeny) Approve(context.Context, ui.Request) (ui.Decision, error) {
	return ui.Decision{Allow: false, Reason: "test"}, nil
}

// schedule runs one turn in the terminal, then /schedule, and returns the
// stored wake-up.
func (r *scheduledRig) schedule(t *testing.T, prompt string) session.Schedule {
	t.Helper()
	ctx := t.Context()
	if len(r.model.seen()) == 0 {
		if err := r.host.Submit(ctx, "S1", "seed prompt"); err != nil {
			t.Fatalf("seed turn: %v", err)
		}
		r.host.Flush()
	}
	var out bytes.Buffer
	if _, err := handleScheduleSlashCommand(ctx, commandEnv{host: r.host, sessionID: "S1", out: &out}, []string{"10m", prompt}); err != nil {
		t.Fatalf("/schedule: %v", err)
	}
	all, err := r.store.ListSchedules(ctx, session.ScheduleFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range all {
		if sc.Prompt == prompt {
			return sc
		}
	}
	t.Fatalf("no stored schedule for %q (%s)", prompt, out.String())
	return session.Schedule{}
}

// wake runs the schedule with a daemon registry that has its own defaults.
func (r *scheduledRig) wake(t *testing.T, sc session.Schedule) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	return executeScheduledSessionTurn(ctx, scheduledTestRegistry(t), nil, r.store, sc, scheduledDeny{})
}

func sayDone(int) (map[string]any, string) { return map[string]any{"content": "done"}, "stop" }

func TestScheduledPlanModeSessionCannotWriteWhenResumed(t *testing.T) {
	rig := newScheduledRig(t, permissionModePlan, func(turn int) (map[string]any, string) {
		if turn == 2 {
			return toolCall("devcouncil_write_file", map[string]any{"path": "planned.txt", "content": "written\n"})
		}
		return sayDone(turn)
	})
	sc := rig.schedule(t, "carry on")
	if err := rig.wake(t, sc); err != nil {
		t.Logf("wake: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rig.root, "planned.txt")); !os.IsNotExist(err) {
		t.Fatalf("a session scheduled in plan mode wrote a file when resumed (stat: %v)", err)
	}
	seen := rig.model.seen()
	if len(seen) < 2 {
		t.Fatalf("the scheduled turn never reached the model: %d request(s)", len(seen))
	}
	if offered := marshal(t, seen[1].Tools); strings.Contains(offered, "devcouncil_write_file") || strings.Contains(offered, "devcouncil_run_command") {
		t.Errorf("a plan-mode wake-up offered write or exec tools: %s", offered)
	}
}

func TestScheduledTurnRefusesAMissingOrUnknownPermissionMode(t *testing.T) {
	rig := newScheduledRig(t, permissionModePlan, sayDone)
	good := rig.schedule(t, "carry on")
	bare, err := rig.store.CreateSchedule(t.Context(), session.Schedule{
		SessionID: good.SessionID, Prompt: "no posture recorded", RunAt: time.Now().Add(time.Hour), WorkDir: good.WorkDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	unknown := good
	unknown.PermissionMode = "root"
	before := len(rig.model.seen())
	for name, sc := range map[string]session.Schedule{"missing": bare, "unknown": unknown} {
		if err := rig.wake(t, sc); err == nil || !strings.Contains(err.Error(), "permission mode") {
			t.Errorf("%s permission mode: err = %v, want a refusal naming the permission mode", name, err)
		}
	}
	if got := len(rig.model.seen()); got != before {
		t.Errorf("a refused wake-up still called the model %d time(s)", got-before)
	}
}

func TestScheduledTurnNeverWidensAccess(t *testing.T) {
	rig := newScheduledRig(t, permissionModeFullAccess, sayDone)
	sc := rig.schedule(t, "carry on")
	daemon := scheduledTestRegistry(t)
	if err := applyPermissionMode(daemon, permissionModeAsk); err != nil {
		t.Fatal(err)
	}
	run, _, err := scheduledRegistry(daemon, sc)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := run.String(flags.HarnessPosture); got != flags.PostureStrict {
		t.Errorf("posture = %q, want the daemon's stricter %q", got, flags.PostureStrict)
	}
	if got, _, _ := daemon.String(flags.HarnessPosture); got != flags.PostureStrict {
		t.Errorf("restoring a schedule changed the daemon's own registry to %q", got)
	}
	if err := daemon.Set(flags.Human, flags.PolicyHardRules, "false"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scheduledRegistry(daemon, sc); err == nil || !strings.Contains(err.Error(), flags.PolicyHardRules) {
		t.Errorf("a daemon with hard rules off ran a session scheduled with them on: %v", err)
	}
}

func TestScheduledTurnFailsWhenTheSessionIsGone(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	sc := rig.schedule(t, "carry on")
	gone, err := session.NewID()
	if err != nil {
		t.Fatal(err)
	}
	sc.SessionID = gone
	before := len(rig.model.seen())
	if err := rig.wake(t, sc); err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("err = %v, want a refusal for a missing session", err)
	}
	if got := len(rig.model.seen()); got != before {
		t.Errorf("the model was called for a session that does not exist")
	}
	if _, _, err := rig.store.Load(gone); err == nil {
		t.Errorf("an empty session was created under the missing id")
	}
}

func TestScheduledTurnRunsOnlyInItsOwnWorkspace(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	sc := rig.schedule(t, "carry on")
	before := len(rig.model.seen())
	for name, dir := range map[string]string{"missing": "", "gone": filepath.Join(rig.root, "nope"), "other": t.TempDir()} {
		moved := sc
		moved.WorkDir = dir
		if err := rig.wake(t, moved); err == nil || !strings.Contains(err.Error(), "workspace") {
			t.Errorf("%s workspace: err = %v, want a refusal", name, err)
		}
	}
	if got := len(rig.model.seen()); got != before {
		t.Errorf("a turn ran for another workspace: %d model call(s)", got-before)
	}
}

func storedTranscript(t *testing.T, id string) string {
	t.Helper()
	st := session.NewStore(sessionsDir())
	defer func() { _ = st.Close() }()
	log, _, err := st.Load(id)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	return marshal(t, log.Events())
}

func TestTwoWakeUpsOfOneSessionKeepBothTurns(t *testing.T) {
	var mu sync.Mutex
	arrived := 0
	both := make(chan struct{})
	rig := newScheduledRig(t, permissionModeAsk, func(turn int) (map[string]any, string) {
		if turn > 1 {
			mu.Lock()
			arrived++
			if arrived == 2 {
				close(both)
			}
			mu.Unlock()
			// Holds the first turn open long enough for an unserialised second
			// one to load the same history.
			select {
			case <-both:
			case <-time.After(2 * time.Second):
			}
		}
		return sayDone(turn)
	})
	alpha := rig.schedule(t, "alpha follow-up")
	beta := rig.schedule(t, "beta follow-up")
	errs := make(chan error, 2)
	for _, sc := range []session.Schedule{alpha, beta} {
		go func() { errs <- rig.wake(t, sc) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Errorf("wake: %v", err)
		}
	}
	got := storedTranscript(t, alpha.SessionID)
	for _, want := range []string{"seed prompt", "alpha follow-up", "beta follow-up"} {
		if !strings.Contains(got, want) {
			t.Errorf("the saved history lost %q", want)
		}
	}
}

func TestScheduledTurnFailsWhenItsHistoryCannotBeSaved(t *testing.T) {
	var sessionID string
	rig := newScheduledRig(t, permissionModeAsk, func(turn int) (map[string]any, string) {
		if turn == 2 {
			// Simulate an out-of-band writer advancing sessions.sqlite directly
			// so the scheduled turn's Store.Save fails with ConflictError.
			other := session.NewStore(sessionsDir())
			defer func() { _ = other.Close() }()
			log, _, err := other.Load(sessionID)
			if err != nil {
				t.Errorf("out-of-band Load: %v", err)
			} else {
				if _, err := log.Append(session.UserMessage, session.MessageData{
					Message: llm.Message{
						Role:    llm.RoleUser,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "written out of band"}},
					},
				}); err != nil {
					t.Errorf("out-of-band Append: %v", err)
				}
				if _, err := other.Save(sessionID, log); err != nil {
					t.Errorf("out-of-band Save: %v", err)
				}
			}
		}
		return sayDone(turn)
	})
	sc := rig.schedule(t, "carry on")
	sessionID = sc.SessionID
	if err := rig.wake(t, sc); err == nil || !strings.Contains(err.Error(), "not saved") {
		t.Fatalf("err = %v, want the unsaved turn reported", err)
	}
	if got := storedTranscript(t, sc.SessionID); !strings.Contains(got, "written out of band") {
		t.Errorf("the out-of-band write was overwritten")
	}
}
