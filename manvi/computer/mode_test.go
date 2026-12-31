package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type modeDesktop struct {
	*testDesktop
	mu           sync.Mutex
	focusCalls   int
	approveCalls int
	actCalls     int
	overlays     []*Overlay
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

func (d *modeDesktop) Overlay(_ context.Context, _ Session, overlay *Overlay) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if overlay == nil {
		d.overlays = append(d.overlays, nil)
		return nil
	}
	cp := *overlay
	d.overlays = append(d.overlays, &cp)
	return nil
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
	if first == nil {
		t.Fatalf("first overlay was nil")
	}
	if first.Bounds != fieldBounds {
		t.Fatalf("first overlay bounds=%+v want=%+v", first.Bounds, fieldBounds)
	}
	if strings.Contains(first.Label, secretPIN) {
		t.Fatalf("guide overlay label leaked sensitive parameter: %q", first.Label)
	}
	if !strings.Contains(first.Label, redactedText) {
		t.Fatalf("guide overlay label should contain %q for sensitive input, got %q", redactedText, first.Label)
	}
	second := d.overlays[1]
	if second == nil || second.Bounds != btnBounds {
		t.Fatalf("second overlay=%+v want bounds=%+v", second, btnBounds)
	}
	if d.overlays[len(d.overlays)-1] != nil {
		t.Fatalf("expected final overlay call to clear (nil), got %+v", d.overlays[len(d.overlays)-1])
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

// The broker refuses unknown fields, so these are the exact payloads it reads
// (`Overlay` in desktop-core).
func TestOverlayWireForm(t *testing.T) {
	c, sent := recordingClient(t, `{"shown":true}`)
	ctx := context.Background()
	s := Session{ID: "s", RunID: "r", Epoch: 1, Mode: ModeGuide}
	if err := c.Overlay(ctx, s, &Overlay{Bounds: Bounds{1, 2, 30, 40}, Label: "Click"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Overlay(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{`{"bounds":{"x":1,"y":2,"width":30,"height":40},"label":"Click"}`, `{"clear":true}`}
	for i, w := range want {
		if got := string(<-sent); got != w {
			t.Fatalf("overlay %d payload = %s, want %s", i, got, w)
		}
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
