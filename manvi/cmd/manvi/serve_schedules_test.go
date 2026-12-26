package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// seedOverdueSchedule puts a wake-up that is already due in the state directory
// a server started by this test reads. It records no workspace, so a server
// that runs it fails it at once, before any provider is built.
func seedOverdueSchedule(t *testing.T) (*session.Store, string, session.Schedule) {
	t.Helper()
	t.Setenv("MANVI_STATE_DIR", t.TempDir())
	store := session.NewStore(sessionsDir())
	t.Cleanup(func() { _ = store.Close() })
	id, err := session.NewID()
	if err != nil {
		t.Fatal(err)
	}
	log := newSessionLog()
	if _, err := log.Append(session.TurnStart, map[string]string{"prompt": "seed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(id, log); err != nil {
		t.Fatal(err)
	}
	sched, err := store.CreateSchedule(t.Context(), session.Schedule{
		SessionID: id,
		Prompt:    "overdue",
		RunAt:     time.Now().UTC().Add(-time.Hour),
		Status:    session.SchedulePending,
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, id, sched
}

// startListening runs `manvi serve` with args, which listen on path, and
// returns how it ends.
func startListening(t *testing.T, path string, args []string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	reg := newTestRegistry(t)
	go func() { done <- serveCommand(io.Discard, reg, args) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Lstat(path); err == nil {
			return done
		}
		select {
		case err := <-done:
			t.Fatalf("serve %v ended before it listened: %v", args, err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve %v never listened", args)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func dialServe(t *testing.T, path string) func(op string) serve.Response {
	t.Helper()
	var conn net.Conn
	deadline := time.Now().Add(10 * time.Second)
	for conn == nil {
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "unix", path)
		if err == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	return func(op string) serve.Response {
		t.Helper()
		if _, err := conn.Write([]byte(`{"id":"1","op":"` + op + `"}` + "\n")); err != nil {
			t.Fatal(err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return resp
	}
}

func shortSocketPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("socket-served mode needs peer credentials, which only darwin and linux provide")
	}
	dir, err := os.MkdirTemp("", "mvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func assertSchedulesRefused(t *testing.T, op string, resp serve.Response) {
	t.Helper()
	if resp.OK || resp.Error == nil || resp.Error.Code != serve.ErrUnavailable || !strings.Contains(resp.Error.Message, "--schedules") {
		t.Errorf("%s was not refused as not offered: ok=%v error=%+v", op, resp.OK, resp.Error)
	}
}

func TestServeWithoutSchedulesNeitherRunsNorWaitsForASavedSchedule(t *testing.T) {
	for name, extra := range map[string][]string{
		"default posture": nil,
		"--posture host":  {"--posture", "host"},
	} {
		t.Run(name, func(t *testing.T) {
			path := shortSocketPath(t)
			seedOverdueSchedule(t)
			done := startListening(t, path, append([]string{"--listen", path, "--idle-exit", "400ms"}, extra...))
			// Registered before the connections, so it runs after they close.
			t.Cleanup(func() {
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					t.Error("the server did not exit after its idle period")
				}
			})

			controller := dialServe(t, path)
			status := controller(serve.OpServeStatus)
			if !status.OK {
				t.Fatalf("serve.status: %+v", status.Error)
			}
			for _, field := range []string{"scheduled_sessions", "pending_approvals"} {
				if strings.Contains(string(status.Result), field) {
					t.Errorf("serve.status carries %s: %s", field, status.Result)
				}
			}
			for _, op := range []string{
				serve.OpSessionScheduleCreate, serve.OpSessionScheduleList, serve.OpSessionScheduleCancel,
				serve.OpSessionApprovalsList, serve.OpSessionApprovalsDecide,
			} {
				assertSchedulesRefused(t, op, controller(op))
			}
			waiting := dialServe(t, path)
			for _, op := range []string{serve.OpSessionScheduleList, serve.OpSessionApprovalsList} {
				assertSchedulesRefused(t, op+" from a waiting client", waiting(op))
			}
		})
	}
}

func TestServeWithoutSchedulesIdlesOutBesideAnOverdueSchedule(t *testing.T) {
	path := shortSocketPath(t)
	store, _, before := seedOverdueSchedule(t)
	done := startListening(t, path, []string{"--listen", path, "--idle-exit", "400ms"})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an idle exit is not an error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a saved schedule held up a server that does not run it")
	}
	after, err := store.GetSchedule(t.Context(), before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != session.SchedulePending || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("the schedule was touched: status %s, updated %s (was %s), error %q",
			after.Status, after.UpdatedAt, before.UpdatedAt, after.LastError)
	}
}

func TestTheTerminalInterfaceDaemonRunsSavedSchedules(t *testing.T) {
	path := shortSocketPath(t)
	args := daemonServeArgs(path)
	if args[0] != "serve" || !slices.Contains(args, "--schedules") || slices.Contains(args, "--posture") {
		t.Fatalf("daemon command: %v", args)
	}
	store, _, seeded := seedOverdueSchedule(t)
	done := startListening(t, path, append(args[1:], "--idle-exit", "400ms"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an idle exit is not an error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon did not exit after its schedule had run")
	}
	after, err := store.GetSchedule(t.Context(), seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != session.ScheduleFailed || !strings.Contains(after.LastError, "records no workspace") {
		t.Fatalf("the daemon did not take the schedule up: status %s, error %q", after.Status, after.LastError)
	}
}

func TestScheduleSaysWhatToDoWhenTheDaemonRunsNoSchedules(t *testing.T) {
	path := shortSocketPath(t)
	store, id, _ := seedOverdueSchedule(t)
	done := startListening(t, path, []string{"--listen", path, "--idle-exit", "400ms"})
	// /schedule refuses a session with nothing to resume, so this is the saved one.
	log, _, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	host := &harnessHost{
		store:         store,
		storeDir:      sessionsDir(),
		daemon:        &daemonClient{socketPath: path},
		noDaemonSpawn: true,
		sessions:      map[string]*tuiSession{"S1": {id: "S1", storeID: id, log: log}},
	}
	for _, args := range [][]string{{"10m", "summarize", "failures"}, {"list"}} {
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		_, err := handleScheduleSlashCommand(ctx, commandEnv{host: host, sessionID: "S1", out: &out}, args)
		cancel()
		if err != nil {
			t.Fatalf("/schedule %v: %v", args, err)
		}
		if args[0] != "list" && !strings.Contains(out.String(), "do not schedule it again") {
			t.Errorf("/schedule does not say the wake-up is already saved:\n%s", out.String())
		}
		if strings.Contains(out.String(), "will not fire until the manvi serve daemon runs") {
			t.Errorf("/schedule says a running daemon is not running:\n%s", out.String())
		}
		for _, want := range []string{"summarize failures", "--schedules", "end this manvi serve process"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("/schedule %v does not say %q:\n%s", args, want, out.String())
			}
		}
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the server did not exit after its idle period")
	}
}

// A daemon that answers but runs no schedules fires nothing, so the terminal
// shows no countdown to a saved wake-up.
func TestADaemonThatRefusesSchedulesGivesNoCountdown(t *testing.T) {
	path := shortSocketPath(t)
	store, id, overdue := seedOverdueSchedule(t)
	if _, _, err := store.CancelSchedule(t.Context(), overdue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSchedule(t.Context(), session.Schedule{
		SessionID: id,
		Prompt:    "later",
		RunAt:     time.Now().UTC().Add(time.Hour),
		Status:    session.SchedulePending,
	}); err != nil {
		t.Fatal(err)
	}
	done := startListening(t, path, []string{"--listen", path, "--idle-exit", "400ms"})
	var synced []tui.ActionDaemonSync
	host := &harnessHost{
		store:    store,
		storeDir: sessionsDir(),
		daemon:   &daemonClient{socketPath: path},
		sessions: map[string]*tuiSession{"S1": {id: "S1", storeID: id}},
		daemonPost: func(a tui.Action) {
			if s, ok := a.(tui.ActionDaemonSync); ok {
				synced = append(synced, s)
			}
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	host.syncDaemonOnce(ctx)
	if len(synced) != 1 {
		t.Fatalf("%d daemon reports, want 1", len(synced))
	}

	app := tui.NewApp(tui.Dark(), nil)
	app.Dispatch(tui.ActionSessionAdded{ID: "S1", Title: "session S1"})
	app.Dispatch(synced[0])
	view := app.Current()
	if view == nil {
		t.Fatal("no view")
	}
	if st := view.Status; !st.DaemonDown || st.NextScheduleIn != 0 || st.ScheduledState != "" {
		t.Errorf("status: daemon down %v, countdown %ds, state %q", st.DaemonDown, st.NextScheduleIn, st.ScheduledState)
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the server did not exit after its idle period")
	}
}
