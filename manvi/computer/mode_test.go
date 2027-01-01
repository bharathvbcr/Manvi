package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type modeDesktop struct {
	*testDesktop
	mu           sync.Mutex
	focusCalls   int
	approveCalls int
	actCalls     int
	overlays     []OverlayCommand
	delivery     string
}

func (d *modeDesktop) Focus(ctx context.Context, s Session) (Session, error) {
	d.mu.Lock()
	d.focusCalls++
	d.mu.Unlock()
	return d.testDesktop.Focus(ctx, s)
}

func (d *modeDesktop) Approve(ctx context.Context, s Session, a Action) (string, error) {
	d.mu.Lock()
	d.approveCalls++
	d.mu.Unlock()
	return d.testDesktop.Approve(ctx, s, a)
}

func (d *modeDesktop) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	d.mu.Lock()
	d.actCalls++
	delivery := d.delivery
	d.mu.Unlock()
	if delivery != "" {
		return Receipt{ActionID: a.ActionID, Delivery: delivery}, nil
	}
	return d.testDesktop.Act(ctx, s, a)
}

func (d *modeDesktop) ShowOverlay(_ context.Context, _ Session, overlay OverlayCommand) (OverlayReceipt, error) {
	if err := overlay.Validate(); err != nil {
		return OverlayReceipt{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.overlays = append(d.overlays, overlay)
	return OverlayReceipt{ActionID: overlay.ActionID, Verb: overlay.Verb, Rendered: true, ClickThrough: true, FocusPreserved: true}, nil
}

func TestNormalizeSessionMode(t *testing.T) {
	cases := []struct {
		in      SessionMode
		want    SessionMode
		wantErr bool
	}{
		{"", ModeDrive, false},
		{ModeDrive, ModeDrive, false},
		{ModeDryRun, ModeDryRun, false},
		{"dry-run", ModeDryRun, false},
		{"Dry-Run", ModeDryRun, false},
		{ModeBackground, ModeBackground, false},
		{ModeGuide, ModeGuide, false},
		{SessionMode("bogus"), "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeSessionMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("NormalizeSessionMode(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("NormalizeSessionMode(%q)=%q want=%q", tc.in, got, tc.want)
		}
	}
}

func TestRunDryRunAndBackgroundBypassFocus(t *testing.T) {
	for _, tc := range []struct {
		mode     SessionMode
		delivery string
	}{
		{ModeDryRun, "dry_run"},
		{ModeBackground, "sent"},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			opts, base := runFixture(t, false)
			d := &modeDesktop{testDesktop: base, delivery: tc.delivery}
			opts.Desktop = d
			opts.Mode = tc.mode
			opts.Session.Mode = tc.mode
			planned := 0
			opts.OnRecord = func(r Record) error {
				if r.Kind == "planned_action" && r.Stage == string(tc.mode) {
					planned++
				}
				return nil
			}

			ctx := safetyContext(t)
			run, err := StartRun(ctx, opts)
			if err != nil {
				t.Fatalf("StartRun(%s): %v", tc.mode, err)
			}
			res, err := run.Wait(ctx)
			if err != nil {
				t.Fatalf("Wait(%s): %v", tc.mode, err)
			}
			if res.State.Phase != workflow.Completed {
				t.Fatalf("phase=%s want=%s (reason=%s)", res.State.Phase, workflow.Completed, res.State.Reason)
			}
			if want := map[SessionMode]int{ModeDryRun: 1}[tc.mode]; planned != want {
				t.Fatalf("%s mode recorded %d planned actions; want %d", tc.mode, planned, want)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.focusCalls != 0 {
				t.Fatalf("%s mode called Focus %d times; want 0", tc.mode, d.focusCalls)
			}
			if d.actCalls != 1 {
				t.Fatalf("%s mode called Act %d times; want 1", tc.mode, d.actCalls)
			}
		})
	}
}

func TestPerformRefocusBypassesFocusInNonDriveModes(t *testing.T) {
	for _, mode := range []SessionMode{ModeDryRun, ModeBackground, ModeGuide} {
		opts, base := runFixture(t, false)
		d := &modeDesktop{testDesktop: base}
		opts.Desktop = d
		opts.Mode = mode
		opts.Privacy = PrivacyPolicy{PID: 1, WindowID: 2}
		opts.OnRecord = func(Record) error { return nil }

		cmd := workflow.Command{
			Kind:     "observe",
			ActionID: "run:search",
			Refocus:  true,
			Step:     workflow.Step{ID: "search", Kind: "press", Target: "search", Effect: "read"},
			Selector: workflow.Selector{Name: "Search"},
		}
		res := perform(context.Background(), opts, opts.Session, nil, cmd, [32]byte{}, nil)
		if res.err != nil {
			t.Fatalf("perform(%s) err=%v", mode, res.err)
		}
		if d.focusCalls != 0 {
			t.Fatalf("perform(%s) with Refocus=true called Focus %d times; want 0", mode, d.focusCalls)
		}
	}
}

func TestRunGuideRendersPrivacyMaskedOverlayAndClearsOnExit(t *testing.T) {
	o := observationFixture(t)
	btnBounds := Bounds{X: 40, Y: 60, Width: 120, Height: 36}
	fieldBounds := Bounds{X: 40, Y: 120, Width: 200, Height: 32}
	balance := "$1,250.00"
	o.Nodes = []Node{
		{ID: "pin", Role: "text_field", Name: "Account PIN", Enabled: true, Editable: true, Bounds: &fieldBounds},
		{ID: "search", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}, Bounds: &btnBounds},
		{ID: "balance", Role: "text_field", Name: "Balance", Value: &balance, Enabled: true},
	}
	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "bank-guide",
		Revision:      "1",
		Application:   "bank",
		Parameters: []workflow.Parameter{
			{Name: "pin", Type: "string", Sensitive: true},
		},
		Targets: map[string]workflow.Selector{
			"pin":     {Name: "Account PIN"},
			"search":  {Name: "Search"},
			"balance": {Name: "Balance"},
		},
		Limits: workflow.DefaultLimits(),
		Steps: []workflow.Step{
			{ID: "enter_pin", Kind: "type_text", Target: "pin", Effect: "read", Input: workflow.Ref{Source: "input", Key: "pin"}},
			{ID: "search", Kind: "press", Target: "search", Effect: "read"},
			{ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	prog, err := workflow.Compile(rawSpec)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	base := &testDesktop{observation: o}
	d := &modeDesktop{testDesktop: base}
	secretPIN := "987654"
	opts := RunOptions{
		Mode:    ModeGuide,
		Program: prog,
		Inputs:  map[string]workflow.Value{"pin": {Type: "string", Text: secretPIN}},
		Desktop: d,
		Session: Session{ID: "session-guide", RunID: "run-guide", Epoch: 1, Surface: o.Surface, Mode: ModeGuide},
		Privacy: PrivacyPolicy{PID: o.Surface.PID, WindowID: o.Surface.WindowID, Watched: []string{"TOPSECRET"}},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("phase=%s want=%s (reason=%s)", res.State.Phase, workflow.Completed, res.State.Reason)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.focusCalls != 0 {
		t.Fatalf("guide mode called Focus %d times; want 0", d.focusCalls)
	}
	if d.approveCalls != 0 {
		t.Fatalf("guide mode called Approve %d times; want 0", d.approveCalls)
	}
	if d.actCalls != 0 {
		t.Fatalf("guide mode called Act %d times; want 0", d.actCalls)
	}
	if len(d.overlays) < 3 {
		t.Fatalf("expected at least 3 overlay calls (2 steps + clear), got %d", len(d.overlays))
	}
	first := d.overlays[0]
	if first.Verb != OverlayHighlight || first.Bounds == nil || *first.Bounds != fieldBounds {
		t.Fatalf("first overlay bounds=%+v want=%+v", first.Bounds, fieldBounds)
	}
	if strings.Contains(first.Label, secretPIN) {
		t.Fatalf("guide overlay label leaked sensitive parameter: %q", first.Label)
	}
	if !strings.Contains(first.Label, redactedText) {
		t.Fatalf("guide overlay label should contain %q for sensitive input, got %q", redactedText, first.Label)
	}
	second := d.overlays[1]
	if second.Verb != OverlayHighlight || second.Bounds == nil || *second.Bounds != btnBounds {
		t.Fatalf("second overlay=%+v want bounds=%+v", second, btnBounds)
	}
	if d.overlays[len(d.overlays)-1].Verb != OverlayClear {
		t.Fatalf("expected final overlay call to clear, got %+v", d.overlays[len(d.overlays)-1])
	}
}

func TestStartRunRejectsMismatchedSessionMode(t *testing.T) {
	opts, _ := runFixture(t, false)
	opts.Mode = ModeDryRun
	opts.Session.Mode = ModeGuide
	if _, err := StartRun(context.Background(), opts); err == nil {
		t.Fatal("expected error for mismatched RunOptions.Mode and Session.Mode")
	}
}

type focusCountingDesktop struct {
	*testDesktop
	focusCalls atomic.Int32
}

func (d *focusCountingDesktop) Focus(ctx context.Context, s Session) (Session, error) {
	d.focusCalls.Add(1)
	return d.testDesktop.Focus(ctx, s)
}

func TestParseExecutionMode(t *testing.T) {
	cases := map[string]ExecutionMode{
		"":           ModeDryRun,
		"dry-run":    ModeDryRun,
		"DRY-RUN":    ModeDryRun,
		"dry_run":    ModeDryRun,
		"background": ModeBackground,
		"drive":      ModeDrive,
		"guide":      ModeGuide,
	}
	for raw, want := range cases {
		got, err := ParseExecutionMode(raw)
		if err != nil {
			t.Fatalf("ParseExecutionMode(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Fatalf("ParseExecutionMode(%q) = %q, want %q", raw, got, want)
		}
	}
	if _, err := ParseExecutionMode("invalid"); err == nil {
		t.Fatal("expected error for unsupported mode")
	}
}

func TestAttachBackgroundReadySendsFocusFalse(t *testing.T) {
	c, p := attachmentClient(
		nativeAttachmentFailure("window_missing", "not_sent"),
		pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"bg-1","epoch":1,"mode":"background","window":{"pid":77}}`)}},
	)
	s, admission, err := c.AttachBackgroundReady(context.Background(), "run-bg", 77, []Selector{{Role: "button", Name: "Search"}})
	if err != nil || s.ID != "bg-1" || admission.Attempts != 2 || admission.LastTransientCode != "window_missing" {
		t.Fatalf("AttachBackgroundReady failed: %+v %+v %v", s, admission, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) != 2 {
		t.Fatalf("got %d attach requests, want 2", len(p.requests))
	}
	for _, r := range p.requests {
		var payload struct {
			PID   uint32      `json:"pid"`
			Focus bool        `json:"focus"`
			Mode  SessionMode `json:"mode"`
		}
		if err := json.Unmarshal(r.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.PID != 77 || payload.Focus || payload.Mode != ModeBackground {
			t.Fatalf("AttachBackgroundReady sent focus=%v pid=%d, want focus=false pid=77", payload.Focus, payload.PID)
		}
	}
}

func TestRunnerDryRunAndGuideDispatchZeroOSInput(t *testing.T) {
	for _, mode := range []ExecutionMode{ModeDryRun, ModeGuide} {
		t.Run(string(mode), func(t *testing.T) {
			opts, base := runFixture(t, false)
			d := &focusCountingDesktop{testDesktop: base}
			opts.Desktop = d
			opts.Mode = mode
			var planned int
			opts.OnRecord = func(r Record) error {
				if r.Kind == "planned_action" && r.Stage == string(mode) {
					planned++
				}
				return nil
			}
			// The session names no mode, so its broker would post the input.
			if _, err := StartRun(safetyContext(t), opts); err == nil {
				t.Fatalf("a %s run started on a session that names no mode", mode)
			}
			step := opts.Program.Capability().Steps[0]
			res := perform(safetyContext(t), opts, opts.Session, nil, workflow.Command{
				Kind: "act", ActionID: "a1", ObservationID: base.observation.ID, TargetID: base.observation.Nodes[0].ID,
				Step: step, Selector: opts.Program.Capability().Targets[step.Target],
			}, [32]byte{}, nil)
			var refused *BrokerError
			if !errors.As(res.err, &refused) || refused.Delivery != "not_sent" {
				t.Fatalf("mode %s: err = %v, want a refusal before dispatch", mode, res.err)
			}
			if base.acts != 0 {
				t.Fatalf("mode %s dispatched %d OS actions, want 0", mode, base.acts)
			}
			if d.focusCalls.Load() != 0 {
				t.Fatalf("mode %s called Focus %d times, want 0", mode, d.focusCalls.Load())
			}
			if planned == 0 {
				t.Fatalf("mode %s emitted 0 planned_action records, want >= 1", mode)
			}
			if res.event.Delivery != "not_sent" {
				t.Fatalf("mode %s reported delivery %q without dispatching", mode, res.event.Delivery)
			}
		})
	}
}

func TestRunnerBackgroundModeSkipsFocusForChangeActionsAndBlocksPhysicalInput(t *testing.T) {
	t.Run("change_press_skips_focus", func(t *testing.T) {
		opts, base := runFixture(t, true)
		d := &modeDesktop{testDesktop: base}
		opts.Desktop = d
		opts.Mode, opts.Session.Mode = ModeBackground, ModeBackground
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			st := run.Snapshot()
			if st.Phase == workflow.AwaitingApproval {
				if err := run.Send(ctx, Control{
					Kind:          "approve",
					ActionID:      st.ActionID(opts.Program),
					ObservationID: st.Observation.ID,
					Epoch:         st.Epoch,
				}); err != nil {
					t.Fatalf("approve failed: %v", err)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		res, err := run.Wait(ctx)
		if err != nil {
			t.Fatalf("wait failed: %v", err)
		}
		if res.State.Phase != workflow.Completed {
			t.Fatalf("got phase %s (%s), want completed", res.State.Phase, res.State.Reason)
		}
		if base.acts != 1 {
			t.Fatalf("got %d acts, want 1", base.acts)
		}
		if d.focusCalls != 0 {
			t.Fatalf("background mode called Focus %d times, want 0", d.focusCalls)
		}
	})

	t.Run("physical_click_refused", func(t *testing.T) {
		o := observationFixture(t)
		balance := "$1,250.00"
		o.Nodes = []Node{
			{ID: "search", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}},
			{ID: "balance", Role: "text_field", Name: "Balance", Value: &balance, Enabled: true},
		}
		spec := workflow.Capability{
			SchemaVersion: 1,
			ID:            "bank-click",
			Revision:      "1",
			Application:   "bank",
			Targets:       map[string]workflow.Selector{"search": {Name: "Search"}, "balance": {Name: "Balance"}},
			Limits:        workflow.DefaultLimits(),
			Steps: []workflow.Step{
				{ID: "search", Kind: "click", Target: "search", Effect: "read"},
				{ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
			},
		}
		raw, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		p, err := workflow.Compile(raw)
		if err != nil {
			t.Fatal(err)
		}
		base := &testDesktop{observation: o}
		d := &modeDesktop{testDesktop: base}
		run, err := StartRun(safetyContext(t), RunOptions{
			Mode:    ModeBackground,
			Program: p,
			Desktop: d,
			Session: Session{ID: "session", RunID: "run", Epoch: 1, Surface: o.Surface, Mode: ModeBackground},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(safetyContext(t))
		if err != nil {
			t.Fatalf("wait error: %v", err)
		}
		if base.acts != 0 {
			t.Fatalf("background mode dispatched physical click (%d acts), want 0", base.acts)
		}
		if d.focusCalls != 0 {
			t.Fatalf("background mode called Focus %d times, want 0", d.focusCalls)
		}
		if res.State.Phase != workflow.Failed {
			t.Fatalf("got phase %s, want failed for unsupported physical click in background mode", res.State.Phase)
		}
	})
}

// A paused run still takes requests from people and from an assistant. In a mode
// that promises no input or no focus they must not become a way around it.
func TestPausedControlsRespectTheMode(t *testing.T) {
	for _, mode := range []SessionMode{ModeDryRun, ModeGuide, ModeBackground} {
		t.Run(string(mode), func(t *testing.T) {
			opts, base := runFixture(t, true)
			d := &humanAdmissionDesktop{testDesktop: base}
			opts.Desktop, opts.Mode, opts.Session.Mode = d, mode, mode
			records := make(chan Record, 64)
			opts.OnRecord = func(r Record) error { records <- r; return nil }
			ctx := safetyContext(t)
			run, err := StartRun(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
			if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
				t.Fatal(err)
			}
			s = waitPhase(t, ctx, run, workflow.Paused)
			act := Action{ActionID: "manual", ObservationID: "o", TargetID: "search", Kind: "click", Effect: "change"}
			for _, control := range []Control{
				{Kind: "focus", Epoch: s.Epoch},
				{Kind: "human_act", Epoch: s.Epoch, Action: act},
				{Kind: "assisted_action", Epoch: s.Epoch, Action: act},
			} {
				if err := run.Send(ctx, control); err != nil {
					t.Fatal(err)
				}
				for refused := false; !refused; {
					select {
					case r := <-records:
						refused = r.Kind == "control_refused" && strings.Contains(r.Reason, "mode "+string(mode))
						if r.Kind == "control_refused" && !refused {
							t.Fatalf("%s refused for another reason: %s", control.Kind, r.Reason)
						}
					case <-ctx.Done():
						t.Fatalf("%s was not refused", control.Kind)
					}
				}
			}
			_ = run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch})
			_, _ = run.Wait(ctx)
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.focuses != 0 || d.humanAttempts != 0 || d.grants != 0 {
				t.Fatalf("focus=%d human=%d approvals=%d, want none", d.focuses, d.humanAttempts, d.grants)
			}
		})
	}
}

func TestRunnerRejectsInvalidMode(t *testing.T) {
	opts, _ := runFixture(t, false)
	opts.Mode = ExecutionMode("telepathy")
	if _, err := StartRun(safetyContext(t), opts); err == nil {
		t.Fatal("expected StartRun to reject invalid mode")
	}
}

// A broker that does not know modes would perform what the run only rehearses.
func TestAttachRefusesABrokerThatIgnoresTheMode(t *testing.T) {
	const reply = `{"session_id":"s","epoch":1,"window":{"pid":7,"window_id":9}}`
	ctx := context.Background()
	c, sent := recordingClient(t, reply)
	if s, err := c.AttachWithMode(ctx, "r", 7, nil, ModeDryRun, false); err == nil {
		t.Fatalf("attached without the mode: %+v", s)
	}
	if got := string(<-sent); !strings.Contains(got, `"mode":"dry_run"`) {
		t.Fatalf("attach payload = %s", got)
	}
	s, err := c.Attach(ctx, "r", 7, nil)
	if err != nil || s.Mode != ModeDrive {
		t.Fatalf("drive attach: %+v, %v", s, err)
	}
	if got := string(<-sent); strings.Contains(got, "mode") {
		t.Fatalf("a drive attach must stay readable for older brokers: %s", got)
	}

	opts, _ := runFixture(t, false)
	opts.Mode, opts.Session.Mode = ModeDryRun, ""
	if _, err := StartRun(ctx, opts); err == nil {
		t.Fatal("dry run started on a session that names no mode")
	}
}

func TestHumanActionInBackgroundModeDoesNotFocus(t *testing.T) {
	opts, base := runFixture(t, false)
	d := &modeDesktop{testDesktop: base}
	opts.Desktop, opts.Mode = d, ModeBackground
	_, err := revalidateHumanAction(context.Background(), opts, opts.Session, humanActionReview{epoch: opts.Session.Epoch})
	if err == nil {
		t.Fatal("an empty review was accepted")
	}
	if d.focusCalls != 0 {
		t.Fatalf("background mode focused %d times", d.focusCalls)
	}
}

// recordingClient answers every request with reply and hands out the payloads.
func recordingClient(t *testing.T, reply string) (*Client, <-chan json.RawMessage) {
	t.Helper()
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{cmd: &exec.Cmd{}, in: reqW, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: make(chan struct{})}
	go c.read(respR)
	sent := make(chan json.RawMessage, 8)
	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			sent <- req.Payload
			out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(reply)})
			if _, err := respW.Write(append(out, '\n')); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close() })
	return c, sent
}
