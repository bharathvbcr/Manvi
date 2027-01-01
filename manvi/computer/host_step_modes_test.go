package computer

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// hostPlane is a host that would run every kind of step that no broker serves,
// and counts what actually ran.
type hostPlane struct {
	root    string
	marker  string
	http    atomic.Int64
	scripts atomic.Int64
	checks  atomic.Int64
	opts    RunOptions
	mu      sync.Mutex
	records []Record
	url     string
}

func newHostPlane(t *testing.T) *hostPlane {
	t.Helper()
	needUnixTools(t, "touch")
	h := &hostPlane{root: t.TempDir()}
	h.marker = filepath.Join(h.root, "ran")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h.http.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	runner := NewScriptRunner(ScriptPolicyConfig{
		AllowedBinaries: []string{"touch", "osascript"}, AllowedRoots: []string{h.root}, AllowedEnvKeys: []string{"PATH"},
		AllowedBrowserOrigins: []string{"https://bank.example.com"}, ReadOnlyCommands: []string{"touch *"},
	}, stubCommandGate{fn: func(context.Context, CommandPolicyRequest) (CommandPolicyDecision, error) {
		h.checks.Add(1)
		return CommandPolicyDecision{Action: "allow"}, nil
	}})
	runner.AppleScriptExec = func(context.Context, string, string, string, []string, int) ([]byte, []byte, int, error) {
		h.scripts.Add(1)
		return []byte("done"), nil, 0, nil
	}
	runner.BrowserScriptExec = func(context.Context, string, string, string, int) ([]byte, []byte, int, error) {
		h.scripts.Add(1)
		return []byte("done"), nil, 0, nil
	}
	h.opts = RunOptions{
		Session:      Session{RunID: "modes"},
		OffDesktop:   &OffDesktopPolicy{AllowedHosts: []string{u.Host}, AllowedBinaries: []string{toolPath(t, "touch")}},
		ScriptRunner: runner,
		OnRecord: func(r Record) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.records = append(h.records, r)
			return nil
		},
	}
	return h
}

// step is one host step of each kind, with a harmless effect that leaves a trace.
func (h *hostPlane) step(kind, effect string) workflow.Step {
	s := workflow.Step{ID: "host", Kind: kind, Effect: effect}
	switch kind {
	case "http_request":
		method := "GET"
		if effect == "change" {
			method = "POST"
		}
		s.HTTP = &workflow.HTTPRequestSpec{Method: method, URL: h.url}
	case "exec_script":
		s.Script = &workflow.ExecScriptSpec{Binary: "touch", Args: []workflow.Ref{{Source: "literal", Literal: workflow.Value{Type: "string", Text: h.marker}}}}
	case "run_command":
		s.Root, s.Argv = h.root, []string{"touch", h.marker}
	case "run_applescript":
		s.Root, s.ScriptText = h.root, `return 1`
	case "run_browser_script":
		s.Root, s.Origin, s.ScriptText = h.root, "https://bank.example.com", "document.title"
	}
	return s
}

// program compiles one step and gives the run a desktop if the kind needs one.
func (h *hostPlane) program(t *testing.T, step workflow.Step) *workflow.Program {
	t.Helper()
	p := compileV2Program(t, oneStep(step))
	if p.HasUISteps() {
		h.opts.Desktop = &noopDesktop{}
		h.opts.Session = Session{ID: "s", RunID: "modes", Epoch: 1}
	}
	return p
}

func (h *hostPlane) ran(t *testing.T) bool {
	t.Helper()
	_, err := os.Stat(h.marker)
	return err == nil || h.http.Load() > 0 || h.scripts.Load() > 0
}

func (h *hostPlane) countRecords(kind string) (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Kind == kind {
			n++
		}
	}
	return n
}

// asksAPerson reports whether a step waits for approval. Only a request and a
// command the host vouches for are read-only on the artifact's word.
func asksAPerson(kind, effect string) bool {
	return effect == "change" || (kind != "http_request" && kind != "run_command")
}

var hostStepKinds = []string{"http_request", "exec_script", "run_command", "run_applescript", "run_browser_script"}

// A mode that promises no input promises that nothing happens at all: not a
// request, not a program, not a script, approved or not.
func TestPreviewModesRunNoHostStep(t *testing.T) {
	for _, mode := range []SessionMode{ModeDryRun, ModeGuide} {
		for _, kind := range hostStepKinds {
			for _, effect := range []string{"read", "change"} {
				t.Run(string(mode)+"/"+kind+"/"+effect, func(t *testing.T) {
					h := newHostPlane(t)
					p := h.program(t, h.step(kind, effect))
					h.opts.Program, h.opts.Mode, h.opts.Session.Mode = p, mode, mode
					run, err := StartRun(context.Background(), h.opts)
					if err != nil {
						t.Fatal(err)
					}
					if asksAPerson(kind, effect) {
						approve(t, run, p)
					}
					res := finish(t, run)
					if h.ran(t) {
						t.Fatalf("%s ran %s", mode, kind)
					}
					if res.State.Phase != workflow.Completed || res.LastReceipt == nil || res.LastReceipt.Delivery != "dry_run" {
						t.Fatalf("state=%+v receipt=%+v", res.State, res.LastReceipt)
					}
					if h.countRecords("planned_action") != 1 || h.countRecords("script_result") != 0 {
						t.Fatalf("records do not say the step was only planned: %+v", h.records)
					}
					if kind == "run_command" && h.checks.Load() == 0 {
						t.Fatal("the preview skipped the command policy")
					}
					if s, err := workflow.Replay(p, res.Initial, res.Events, nil); err != nil || s.Phase != workflow.Completed {
						t.Fatalf("replay: %s %v", s.Phase, err)
					}
				})
			}
		}
	}
}

func TestPreviewStopsWhereAnOutputIsNeeded(t *testing.T) {
	for _, kind := range []string{"http_request", "run_command"} {
		h := newHostPlane(t)
		s := h.step(kind, "read")
		s.Output, s.OutputType = "got", "string"
		h.opts.Program, h.opts.Mode = h.program(t, s), ModeDryRun
		run, err := StartRun(context.Background(), h.opts)
		if err != nil {
			t.Fatal(err)
		}
		res := finish(t, run)
		if h.ran(t) || res.State.Phase != workflow.Failed || !strings.Contains(res.State.Reason, "output got has no value") || len(res.State.Outputs) != 0 {
			t.Fatalf("%s: ran=%v state=%+v", kind, h.ran(t), res.State)
		}
	}
}

// A preview is worth reading only if it refuses what the real run would.
func TestPreviewReportsWhatThePolicyRefuses(t *testing.T) {
	for _, kind := range []string{"http_request", "exec_script", "run_command"} {
		h := newHostPlane(t)
		h.opts.OffDesktop.AllowedHosts, h.opts.OffDesktop.AllowedBinaries = nil, nil
		h.opts.ScriptRunner.Policy.AllowedBinaries = nil
		h.opts.Program, h.opts.Mode = h.program(t, h.step(kind, "read")), ModeDryRun
		run, err := StartRun(context.Background(), h.opts)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "exec_script" {
			approve(t, run, h.opts.Program)
		}
		if res := finish(t, run); res.State.Phase != workflow.Failed || h.ran(t) || h.countRecords("planned_action") != 0 {
			t.Fatalf("%s: %+v", kind, res.State)
		}
	}
}

// Without a desktop the session's mode still counts when the run names none.
func TestHeadlessRunAdoptsTheSessionMode(t *testing.T) {
	h := newHostPlane(t)
	h.opts.Program = h.program(t, h.step("http_request", "read"))
	h.opts.Session.Mode = ModeDryRun
	run, err := StartRun(context.Background(), h.opts)
	if err != nil {
		t.Fatal(err)
	}
	if finish(t, run); h.ran(t) {
		t.Fatal("a dry_run session sent a request")
	}
	h.opts.Mode = ModeBackground
	if _, err := StartRun(context.Background(), h.opts); err == nil {
		t.Fatal("a run accepted a mode its session does not have")
	}
}

// Background never takes the foreground. A program or a request cannot; an
// AppleScript or a browser script can.
func TestBackgroundModeHostSteps(t *testing.T) {
	for _, kind := range hostStepKinds {
		t.Run(kind, func(t *testing.T) {
			h := newHostPlane(t)
			h.opts.Program, h.opts.Mode = h.program(t, h.step(kind, "read")), ModeBackground
			h.opts.Session.Mode = ModeBackground
			run, err := StartRun(context.Background(), h.opts)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "exec_script" {
				approve(t, run, h.opts.Program)
			}
			res := finish(t, run)
			allowed := kind != "run_applescript" && kind != "run_browser_script"
			if h.ran(t) != allowed || (res.State.Phase == workflow.Completed) != allowed {
				t.Fatalf("ran=%v state=%+v", h.ran(t), res.State)
			}
			if !allowed && (res.State.Cause != workflow.FailurePolicyDenied || !strings.Contains(res.State.Reason, "background")) {
				t.Fatalf("refusal does not say why: %+v", res.State)
			}
		})
	}
}

// performRunScript holds the mode on its own, not only because check_script
// came first.
func TestRunScriptHoldsTheModeWithoutACheck(t *testing.T) {
	h := newHostPlane(t)
	for _, mode := range []SessionMode{ModeDryRun, ModeGuide, "", ModeBackground} {
		h.opts.Mode = mode
		r := performRunScript(context.Background(), h.opts, Session{Epoch: 1}, workflow.Command{Kind: "run_script", ActionID: "a", Step: h.step("run_applescript", "read")})
		if h.ran(t) || r.event.Kind == "script_completed" {
			t.Fatalf("mode %q ran a script: %+v", mode, r.event)
		}
	}
}

func TestHostStepsReportTheirDuration(t *testing.T) {
	for _, kind := range []string{"http_request", "exec_script", "run_command"} {
		h := newHostPlane(t)
		h.opts.Program = h.program(t, h.step(kind, "read"))
		run, err := StartRun(context.Background(), h.opts)
		if err != nil {
			t.Fatal(err)
		}
		if asksAPerson(kind, "read") {
			approve(t, run, h.opts.Program)
		}
		res := finish(t, run)
		if !h.ran(t) || res.State.Phase != workflow.Completed {
			t.Fatalf("%s: %+v", kind, res.State)
		}
		last := res.Events[len(res.Events)-1]
		if last.Timings == nil || last.Timings.DispatchMillis == nil {
			t.Fatalf("%s: %s event has no dispatch time", kind, last.Kind)
		}
	}
}

// guideNoop is a desktop that must be neither focused nor acted on.
type guideNoop struct {
	noopDesktop
	focused, shown, cleared atomic.Int64
}

func (d *guideNoop) Focus(_ context.Context, s Session) (Session, error) {
	d.focused.Add(1)
	return s, nil
}

func (d *guideNoop) ShowOverlay(_ context.Context, _ Session, c OverlayCommand) (OverlayReceipt, error) {
	if c.Verb == OverlayHighlight {
		d.shown.Add(1)
	} else {
		d.cleared.Add(1)
	}
	return OverlayReceipt{ActionID: c.ActionID, Verb: c.Verb, Rendered: true, ClickThrough: true, FocusPreserved: true}, nil
}

// One program with a desktop step, a key chord, a script and a request: a guide
// points at the desktop steps, a background run refuses the chord, and only a
// drive run does all of it.
func TestMixedProgramInEveryMode(t *testing.T) {
	var frame bytes.Buffer
	_ = png.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 20, 20)))
	window := Window{PID: 42, ID: 7, Title: "Bank", ProcessIdentity: "bank", Foreground: true, Scale: 1, Bounds: Bounds{Width: 20, Height: 20}}
	for _, mode := range []SessionMode{ModeDrive, ModeBackground, ModeDryRun, ModeGuide} {
		t.Run(string(mode), func(t *testing.T) {
			h := newHostPlane(t)
			d := &guideNoop{noopDesktop: noopDesktop{observed: Observation{
				ID: "o1", Epoch: 1, Complete: true, Surface: OSWindowSurface(window),
				Nodes:      []Node{{ID: "n1", Role: "button", Name: "Go", Enabled: true, Bounds: &Bounds{X: 2, Y: 2, Width: 8, Height: 8}}},
				Screenshot: &Screenshot{MIMEType: "image/png", Base64: base64.StdEncoding.EncodeToString(frame.Bytes()), Width: 20, Height: 20},
			}}}
			script, request := h.step("run_command", "read"), h.step("http_request", "read")
			script.ID, request.ID = "script", "request"
			c := oneStep(script)
			c.Targets = map[string]workflow.Selector{"go": {Role: "button", Name: "Go"}}
			c.Steps = []workflow.Step{
				{ID: "press", Kind: "press", Target: "go", Effect: "read"},
				script,
				{ID: "chord", Kind: "key_chord", Target: "go", Effect: "read", Modifiers: []string{"ctrl"}, Key: "tab"},
				request,
			}
			h.opts.Program, h.opts.Mode, h.opts.Desktop = compileV2Program(t, c), mode, d
			h.opts.Session = Session{ID: "s", RunID: "modes", Epoch: 1, Mode: mode, Window: window}
			run, err := StartRun(context.Background(), h.opts)
			if err != nil {
				t.Fatal(err)
			}
			res := finish(t, run)
			if mode != ModeDrive && d.focused.Load() != 0 {
				t.Fatalf("%s focused the window", mode)
			}
			_, statErr := os.Stat(h.marker)
			scriptRan, requested, acted := statErr == nil, h.http.Load() == 1, len(d.acted)
			switch mode {
			case ModeDrive:
				if res.State.Phase != workflow.Completed || !scriptRan || !requested || acted != 2 || d.acted[1].Key != "tab" {
					t.Fatalf("state=%+v script=%v http=%v acted=%+v", res.State, scriptRan, requested, d.acted)
				}
			case ModeBackground:
				if res.State.Phase != workflow.Failed || !scriptRan || requested || acted != 1 {
					t.Fatalf("state=%+v script=%v http=%v acted=%+v", res.State, scriptRan, requested, d.acted)
				}
			case ModeDryRun:
				// The broker is asked, on a session it attached as dry_run, and
				// answers without input; the host steps ask nobody.
				if res.State.Phase != workflow.Completed || scriptRan || requested {
					t.Fatalf("state=%+v script=%v http=%v", res.State, scriptRan, requested)
				}
			case ModeGuide:
				if res.State.Phase != workflow.Completed || scriptRan || requested || acted != 0 || d.shown.Load() != 2 || d.cleared.Load() != 1 {
					t.Fatalf("state=%+v script=%v http=%v acted=%d shown=%d", res.State, scriptRan, requested, acted, d.shown.Load())
				}
			}
		})
	}
}

// A guide run that pointed at nothing leaves a host's own overlay alone.
func TestGuideRunClearsOnlyItsOwnOverlay(t *testing.T) {
	h := newHostPlane(t)
	d := &guideNoop{}
	h.opts.Program = compileV2Program(t, oneStep(h.step("run_command", "read")))
	h.opts.Mode, h.opts.Desktop = ModeGuide, d
	h.opts.Session = Session{ID: "s", RunID: "modes", Epoch: 1, Mode: ModeGuide}
	run, err := StartRun(context.Background(), h.opts)
	if err != nil {
		t.Fatal(err)
	}
	if finish(t, run); d.cleared.Load() != 0 {
		t.Fatal("a run that drew nothing cleared the overlay")
	}
}

// A run whose session is not a desktop window keeps that surface on the
// observation an off-desktop step leaves, and claims no process or window.
func TestOffDesktopObservationKeepsTheSessionSurface(t *testing.T) {
	step := workflow.Step{ID: "fetch", Kind: "http_request"}
	dom := DOMFrameSurface("https://bank.example.com", "main", "Bank")
	got := synthesizeOffDesktopObservation("o", Session{Epoch: 3, Surface: dom}, step, workflow.Value{}, "", PrivacyPolicy{})
	if got.Surface.Kind != SurfaceDOMFrame || got.Surface.Origin != dom.Origin || got.Surface.Title != "off-desktop:http_request" {
		t.Fatalf("surface %+v", got.Surface)
	}
	if dom.Title != "Bank" {
		t.Fatal("the session's own surface was written to")
	}
	w, ok := synthesizeOffDesktopObservation("o", Session{Window: Window{ID: 7, PID: 42}}, step, workflow.Value{}, "", PrivacyPolicy{}).Surface.OSWindow()
	if !ok || w.ID != 7 || w.PID != 42 {
		t.Fatalf("window %+v %v", w, ok)
	}
}
