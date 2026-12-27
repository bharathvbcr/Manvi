package studio

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// scene puts one segment on screen.
type scene struct {
	id      string
	title   string
	summary string
	labs    bool
	// needsSettings leaves the segment out when the catalogue has none, because
	// the real settings picker does not open then either.
	needsSettings bool
	setup         func(*director) error
	// settle is the least time goto plays for, so cards and notices are up.
	settle time.Duration
	// proof is what has to be true of the screen before goto says it arrived.
	proof proof
}

// proof is evidence that a segment is showing. Zero fields are not checked.
type proof struct {
	mode, overlay, focus string
	theme                string
	approvals            int
	busy, idle, empty    bool
	text                 []string
	absent               []string
}

// shows reports what is missing from the screen, or nil.
func (s *Studio) shows(p proof) error {
	st := s.stage.State()
	var errs []error
	want := func(what, got, need string) {
		if need != "" && got != need {
			errs = append(errs, fmt.Errorf("%s is %q, not %q", what, got, need))
		}
	}
	want("mode", st.Mode, p.mode)
	want("overlay", st.Overlay, p.overlay)
	want("focus", st.Focus, p.focus)
	want("theme", st.Theme, p.theme)
	if st.Approvals < p.approvals {
		errs = append(errs, fmt.Errorf("%d approvals are waiting, not %d", st.Approvals, p.approvals))
	}
	if p.busy && !st.Busy {
		errs = append(errs, errors.New("no turn is running"))
	}
	if p.idle && st.Busy {
		errs = append(errs, errors.New("a turn is still running"))
	}
	if p.empty && st.Sessions != 0 {
		errs = append(errs, errors.New("a session is open"))
	}
	if len(p.text)+len(p.absent) > 0 {
		screen, err := s.read()
		if err != nil {
			return err
		}
		for _, t := range p.text {
			if !strings.Contains(screen, t) {
				errs = append(errs, fmt.Errorf("the screen does not show %q", t))
			}
		}
		for _, t := range p.absent {
			if strings.Contains(screen, t) {
				errs = append(errs, fmt.Errorf("the screen still shows %q", t))
			}
		}
	}
	return errors.Join(errs...)
}

// director is what a scene uses to set itself up.
type director struct {
	s   *Studio
	ctx context.Context
}

func (d *director) act(a tui.Action) error { return d.s.dispatch(d.ctx, a) }

func (d *director) play(s *script) error { return d.s.host.play(s.id, s) }

func (d *director) run(t time.Duration) error { return d.s.advance(d.ctx, t) }

func (d *director) keys(names ...string) error {
	for _, n := range names {
		if err := d.s.key(d.ctx, n); err != nil {
			return err
		}
	}
	return nil
}

func (d *director) typed(text string) error { return d.s.typeText(d.ctx, text, keyPace) }

// past dispatches a script as though it had already happened, ending now.
func (d *director) past(s *script) error {
	if s.err != nil {
		return s.err
	}
	var total time.Duration
	for _, b := range s.beats {
		total += b.after
	}
	at := d.s.now.Add(-total)
	for _, b := range s.beats {
		at = at.Add(b.after)
		if err := d.act(d.s.host.stamp(s.id, b, at)); err != nil {
			return err
		}
	}
	return nil
}

// open adds a session with its banner.
func (d *director) open(id, title string) error { return d.openOn(id, title, demoModel, "strict") }

func (d *director) openOn(id, title, model, posture string) error {
	if err := d.act(tui.ActionSessionAdded{ID: id, Title: title}); err != nil {
		return err
	}
	return d.past(newScript(id, "open").ev(0, sessionStart(model, posture)))
}

// worked opens the main session with one finished turn in it.
func (d *director) worked() error {
	if err := d.open(mainSession, "Cap the retry delay"); err != nil {
		return err
	}
	lease := newScript(mainSession, "lease").ev(0, ui.Event{
		Kind: ui.KindLease, TaskID: taskID, Text: "acquired lease on " + taskID + " (" + owner + ")",
	})
	if err := d.past(lease); err != nil {
		return err
	}
	return d.past(fixTurn(mainSession, "past", "Cap the retry delay in "+backoffFile))
}

// crowd opens three sessions in different states, and a daemon's queue.
func (d *director) crowd() error {
	if err := d.open(secondSession, "Explain the clock skew"); err != nil {
		return err
	}
	if err := d.past(chatTurn(secondSession, "past", "Why does the tower clock drift?", 0)); err != nil {
		return err
	}
	if err := d.open(thirdSession, "Rename the lamp package"); err != nil {
		return err
	}
	if err := d.play(fixTurn(thirdSession, "live", "Find every use of the retry delay")); err != nil {
		return err
	}
	if err := d.worked(); err != nil {
		return err
	}
	return d.act(tui.ActionDaemonSync{Sessions: daemonSessions(d.s.now)})
}

// scenes indexes the scene list by segment id.
func scenes() map[string]scene {
	out := map[string]scene{}
	for _, sc := range sceneList() {
		out[sc.id] = sc
	}
	return out
}

func sceneOrder() []string {
	var out []string
	for _, sc := range sceneList() {
		out = append(out, sc.id)
	}
	return out
}

// sceneList is every scene, in the order listings and the full tour use.
func sceneList() []scene {
	out := viewScenes()
	out = append(out, themeScenes()...)
	out = append(out, eventScenes()...)
	out = append(out, policyScenes()...)
	out = append(out, overlayScenes()...)
	out = append(out, builtinScenes()...)
	out = append(out, commandScenes()...)
	return append(out, labsScenes()...)
}

// then runs setups in order.
func then(steps ...func(*director) error) func(*director) error {
	return func(d *director) error {
		for _, step := range steps {
			if err := step(d); err != nil {
				return err
			}
		}
		return nil
	}
}

func pressing(names ...string) func(*director) error {
	return func(d *director) error { return d.keys(names...) }
}

func typing(text string) func(*director) error {
	return func(d *director) error { return d.typed(text) }
}

// inspectorTabs is how the inspector's first tabs read, wherever it is drawn.
const inspectorTabs = "Think   Steps"

func viewScenes() []scene {
	worked, crowd := (*director).worked, (*director).crowd
	inspector := func(tabs int) func(*director) error {
		return then(worked, func(d *director) error {
			// The inspector opens by itself on a wide terminal, and takes the
			// focus at once on a narrow one, where it is a modal.
			screen, err := d.s.read()
			if err != nil {
				return err
			}
			if !strings.Contains(screen, inspectorTabs) {
				if err := d.keys("ctrl+b"); err != nil {
					return err
				}
			}
			for range 2 {
				if d.s.stage.State().Focus == "inspector" {
					break
				}
				if err := d.keys("tab"); err != nil {
					return err
				}
			}
			for range tabs {
				if err := d.keys("]"); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return []scene{
		{id: "view:launch", title: "Launch screen", summary: "What Manvi shows before a session is open.",
			setup: func(*director) error { return nil }, settle: 1500 * time.Millisecond, proof: proof{mode: "session", empty: true}},
		{id: "view:session", title: "Session", summary: "One session with a finished turn: the edit, the test run and the answer.",
			setup: worked, settle: 300 * time.Millisecond, proof: proof{mode: "session", focus: "prompt", idle: true, text: []string{"30 seconds"}}},
		{id: "view:turn", title: "A turn as it runs", summary: "Thinking, reading, editing, testing and answering, streamed.",
			setup: func(d *director) error {
				if err := d.open(mainSession, "Cap the retry delay"); err != nil {
					return err
				}
				if err := d.typed("Cap the retry delay"); err != nil {
					return err
				}
				return d.keys("enter")
			}, settle: 600 * time.Millisecond, proof: proof{mode: "session", busy: true, text: []string{"Cap the retry delay"}}},
		{id: "view:transcript", title: "Transcript navigation", summary: "Tab moves into the transcript, where entries are selected, folded and copied.",
			setup: then(worked, pressing("tab")), settle: 300 * time.Millisecond, proof: proof{focus: "transcript"}},
		{id: "view:queue", title: "Queued prompts", summary: "A prompt sent while a turn runs waits for it to end.",
			setup: queuedPrompt, settle: 200 * time.Millisecond, proof: proof{busy: true, text: []string{"queued"}}},
		{id: "view:inspector", title: "Inspector", summary: "The side drawer, on the model's thinking.",
			setup: inspector(0), settle: 200 * time.Millisecond, proof: proof{focus: "inspector"}},
		{id: "view:inspector-steps", title: "Inspector: steps", summary: "Every step of the turn.",
			setup: inspector(1), settle: 200 * time.Millisecond, proof: proof{focus: "inspector"}},
		{id: "view:inspector-diffs", title: "Inspector: diffs", summary: "The edits of the session as diffs.",
			setup: inspector(2), settle: 200 * time.Millisecond, proof: proof{focus: "inspector", text: []string{"maxShift"}}},
		{id: "view:inspector-info", title: "Inspector: info", summary: "Model, workspace and session facts.",
			setup: inspector(3), settle: 200 * time.Millisecond, proof: proof{focus: "inspector", text: []string{branch}}},
		{id: "view:dashboard", title: "Dashboard", summary: "Every open session at once, with what each is doing.",
			setup: then(crowd, pressing("ctrl+g")), settle: 300 * time.Millisecond, proof: proof{mode: "dashboard", text: []string{"Explain the clock skew", "Rename the lamp package"}}},
		{id: "view:daemon", title: "Scheduled sessions", summary: "Sessions a local daemon will run, is running or has finished.",
			setup: then(crowd, pressing("ctrl+s")), settle: 200 * time.Millisecond, proof: proof{overlay: "sessions", text: []string{"[daemon]", "daemon running"}}},
	}
}

func queuedPrompt(d *director) error {
	if err := d.open(mainSession, "Cap the retry delay"); err != nil {
		return err
	}
	if err := d.play(fixTurn(mainSession, "live", "Cap the retry delay")); err != nil {
		return err
	}
	if err := d.run(300 * time.Millisecond); err != nil {
		return err
	}
	if err := d.typed("Then update the README"); err != nil {
		return err
	}
	return d.keys("enter")
}

func themeScenes() []scene {
	var out []scene
	for _, name := range themeNames() {
		out = append(out, scene{
			id: segmentID(spec.SegmentView, "theme-"+name), title: "Theme: " + name,
			summary: "The same session in the " + name + " palette.",
			setup: func(d *director) error {
				if err := d.worked(); err != nil {
					return err
				}
				// Only this stage: the theme a tour chose is back at the next goto.
				return d.s.palette(name)
			},
			settle: 200 * time.Millisecond, proof: proof{theme: name, text: []string{"30 seconds"}},
		})
	}
	return out
}

// eventScenes shows each kind of event in a session of its own.
func eventScenes() []scene {
	one := func(kind ui.Kind, title, summary string, p proof, script func(*script)) scene {
		return scene{
			id: segmentID(spec.SegmentEvent, string(kind)), title: title, summary: summary,
			settle: 700 * time.Millisecond, proof: p,
			setup: func(d *director) error {
				if err := d.open(mainSession, "Cap the retry delay"); err != nil {
					return err
				}
				s := newScript(mainSession, "event")
				script(s)
				return d.play(s)
			},
		}
	}
	extra := func(name string, sc scene) scene {
		sc.id = segmentID(spec.SegmentEvent, name)
		return sc
	}
	started := func(s *script) { s.begin("Cap the retry delay") }
	return []scene{
		one(ui.KindSessionStart, "Session start", "The banner: posture, model, workspace and branch.",
			proof{text: []string{"strict", branch}}, func(*script) {}),
		one(ui.KindTurnStart, "Prompt sent", "What was asked, as the transcript keeps it.",
			proof{text: []string{"Cap the retry delay"}, busy: true}, started),
		one(ui.KindText, "Answer text", "The answer, written as it arrives.",
			proof{text: []string{"no ceiling"}, busy: true}, func(s *script) {
				started(s)
				s.stream(ui.KindText, "The delay has no ceiling. I will add one of 30 seconds and test the first, last and out-of-range attempts.", 80*time.Millisecond)
			}),
		one(ui.KindReasoning, "Thinking", "The model's reasoning while it streams.",
			proof{text: []string{"Thinking"}, busy: true}, func(s *script) {
				started(s)
				s.stream(ui.KindReasoning, thinking, 110*time.Millisecond)
			}),
		one(ui.KindToolStart, "Tool call", "A tool call that has not answered yet.",
			proof{text: []string{"Reading " + backoffFile}, busy: true}, func(s *script) {
				started(s)
				s.start(100*time.Millisecond, "devcouncil_read_file", map[string]any{"path": backoffFile})
			}),
		one(ui.KindToolResult, "Tool result", "A finished call, unfolded to its result.",
			proof{text: []string{"go test ./internal/retry", "0.214s"}}, nil).unfolded(func(s *script) {
			s.call("devcouncil_exec_command", map[string]any{"command": "go test ./internal/retry"}, 200*time.Millisecond,
				ui.Event{Text: "ok  \tlantern/internal/retry\t0.214s"})
		}),
		one(ui.KindApproval, "Approval request", "A blocked command waits for a person.",
			proof{approvals: 1, focus: "approval", text: []string{"git push origin " + branch}}, func(s *script) {
				started(s)
				askPush(s)
			}),
		extra("question", one("", "Question", "The model asks the person to choose.",
			proof{approvals: 1, focus: "approval", text: []string{"30 seconds", "2 minutes"}}, func(s *script) {
				started(s)
				askCeiling(s)
			})),
		one(ui.KindApprovalDone, "Approval answered", "The answer, kept in the transcript.",
			proof{text: []string{"allowed: reviewed the branch"}}, func(s *script) {
				started(s)
				s.ev(200*time.Millisecond, ui.Event{Kind: ui.KindApprovalDone, Text: "allowed: reviewed the branch", Path: "git push origin " + branch, Subject: "command"})
			}),
		one(ui.KindPolicy, "Policy decision", "A rule answers a tool call.",
			proof{text: []string{"command.force_push"}}, func(s *script) {
				started(s)
				s.ev(200*time.Millisecond, denied(judge(forcePush, lanternTask())))
			}),
		one(ui.KindLease, "Lease", "The session takes the lease on a task.",
			proof{text: []string{"acquired lease on " + taskID}}, func(s *script) {
				s.ev(100*time.Millisecond, ui.Event{Kind: ui.KindLease, TaskID: taskID, Text: "acquired lease on " + taskID + " (" + owner + ")"})
			}),
		one(ui.KindUsage, "Usage and cost", "What the turn spent, and what of it has no price.",
			proof{text: []string{"4,820 in / 610 out"}}, func(s *script) { s.ev(100*time.Millisecond, usage(4820, 610)) }),
		one(ui.KindTurnEnd, "Turn end", "The turn is over and the prompt is free.",
			proof{idle: true, focus: "prompt", text: []string{"Done."}}, func(s *script) {
				started(s)
				s.ev(150*time.Millisecond, ui.Event{Kind: ui.KindText, Text: "Done. The delay stops at 30 seconds."})
				s.end()
			}),
		one(ui.KindReport, "Verification result", "What the checks at the end of a turn found.",
			proof{text: []string{"1 of 4 tool call(s) were refused by the gate"}}, func(s *script) {
				s.ev(100*time.Millisecond, ui.Event{Kind: ui.KindReport, Text: "1 of 4 tool call(s) were refused by the gate"})
			}),
		one(ui.KindHarnessMessage, "Verifier's note to the model", "The harness hands a failed check back, in its own name.",
			proof{text: []string{"harness: verification failed"}}, func(s *script) {
				started(s)
				s.ev(150*time.Millisecond, ui.Event{Kind: ui.KindHarnessMessage, Text: "verification failed: TestDelayIsCapped has no case for a negative attempt"})
			}),
		one(ui.KindError, "Error", "A turn that failed says why.",
			proof{text: []string{"connection refused"}}, func(s *script) {
				started(s)
				s.act(200*time.Millisecond, tui.ActionTurnEnded{SessionID: mainSession, Err: errors.New("local model server: connection refused")})
			}),
		one(ui.KindNotice, "Notice", "Something worth knowing that is not a failure.",
			proof{text: []string{"2 message(s) replayed without their reasoning"}}, func(s *script) {
				s.ev(100*time.Millisecond, ui.Event{Kind: ui.KindNotice, Text: "2 message(s) replayed without their reasoning: " + demoModel + " has no way to carry its own back"})
			}),
		one(ui.KindStatus, "Retry", "A failed request waits before the next try.",
			proof{text: []string{"retrying in"}, busy: true}, func(s *script) {
				started(s)
				s.ev(200*time.Millisecond, ui.Event{Kind: ui.KindStatus, Phase: "retrying", Attempt: 2, MaxAttempts: 5, HTTPStatus: 503, WaitMillis: 9000})
			}),
		extra("edit", one("", "Edit", "A file edit, unfolded to its diff.",
			proof{text: []string{"Edited " + backoffFile, "maxShift"}}, nil)).unfolded(func(s *script) {
			s.call("devcouncil_patch_file", map[string]any{
				"path": backoffFile, "start_line": 12, "target_content": oldDelay, "replacement_content": newDelay,
			}, 200*time.Millisecond, ui.Event{Text: "patched " + backoffFile})
		}),
		extra("subagents", one("", "Sub-agents", "Work handed to two helpers, each named on its own lines.",
			proof{text: []string{"[reader]", "[tester]"}}, func(s *script) {
				started(s)
				s.start(100*time.Millisecond, "devcouncil_invoke_subagent", map[string]any{"subagents": []any{
					map[string]any{"role": "reader"}, map[string]any{"role": "tester"},
				}})
				s.ev(150*time.Millisecond, ui.Event{Kind: ui.KindNotice, Agent: "reader", Text: "Delay has three callers, all in internal/lamp"})
				s.ev(150*time.Millisecond, ui.Event{Kind: ui.KindNotice, Agent: "tester", Text: "no test covers an attempt past twelve"})
			})),
		extra("image", one("", "Image", "A picture a tool returned.",
			proof{text: []string{"48"}}, func(s *script) {
				started(s)
				img, err := demoImage()
				s.err = errors.Join(s.err, err)
				s.call("devcouncil_read_file", map[string]any{"path": imageFile}, 200*time.Millisecond, ui.Event{Images: []ui.ImageAttachment{img}})
			})),
	}
}

// unfolded replaces a scene's script with a finished turn, opened to its
// detail.
func (sc scene) unfolded(work func(*script)) scene {
	sc.setup = func(d *director) error {
		if err := d.open(mainSession, "Cap the retry delay"); err != nil {
			return err
		}
		s := newScript(mainSession, "done").begin("Cap the retry delay")
		work(s)
		s.end()
		if err := d.past(s); err != nil {
			return err
		}
		return d.keys("tab", "R")
	}
	return sc
}

// askPush is a command only a person may clear.
func askPush(s *script) *script {
	command := "git push origin " + branch
	d := judge(command, lanternTask())
	return s.ask(200*time.Millisecond, ui.Request{
		ID: "approval-push", Rule: string(d.Rule), Severity: string(d.Severity), Reason: d.Reason,
		Path: command, Subject: "command", TaskID: taskID, Grantable: true,
	}, func(dec ui.Decision) *script {
		next := newScript(s.id, "pushed")
		if dec.Allow {
			next.call("devcouncil_exec_command", map[string]any{"command": command}, 500*time.Millisecond, ui.Event{Text: "branch pushed"})
			next.stream(ui.KindText, "The branch is pushed.", 80*time.Millisecond)
		} else {
			next.stream(ui.KindText, "The push was refused, so the branch stays local.", 80*time.Millisecond)
		}
		return next.end()
	})
}

// askCeiling is a question with choices rather than a permission.
func askCeiling(s *script) *script {
	return s.ask(200*time.Millisecond, ui.Request{
		ID: "question-ceiling", Rule: "question", Reason: "What should the longest retry delay be?",
		TaskID: taskID, Grantable: true, Choices: []string{"30 seconds", "2 minutes", "10 minutes"},
	}, func(dec ui.Decision) *script {
		next := newScript(s.id, "chosen")
		answer := "No answer was given, so I will keep the delay as it is."
		if len(dec.Chosen) > 0 {
			answer = "I will cap the delay at " + strings.Join(dec.Chosen, ", ") + "."
		} else if dec.WriteIn != "" {
			answer = "I will cap the delay as you wrote."
		}
		next.stream(ui.KindText, answer, 80*time.Millisecond)
		return next.end()
	})
}

func overlayScenes() []scene {
	worked := (*director).worked
	one := func(name, title, summary string, p proof, setup func(*director) error) scene {
		p.overlay = name
		return scene{id: segmentID(spec.SegmentOverlay, name), title: title, summary: summary,
			setup: setup, settle: 200 * time.Millisecond, proof: p}
	}
	settings := one("settings", "Settings", "Every setting, its value and where the value came from.",
		proof{}, then(worked, typing("/settings"), pressing("enter")))
	settings.needsSettings = true
	return []scene{
		one("palette", "Command palette", "Every command, filtered as you type.", proof{}, then(worked, pressing("ctrl+p"))),
		one("complete", "Completion", "Commands complete in the prompt.", proof{}, then(worked, typing("/s"))),
		one("help", "Keyboard shortcuts", "Every key, grouped by where it works.", proof{text: []string{"keyboard shortcuts"}}, then(worked, pressing("f1"))),
		one("sessions", "Session switcher", "Open sessions, and the ones a daemon holds.", proof{text: []string{"Explain the clock skew"}}, then((*director).crowd, pressing("ctrl+s"))),
		one("theme", "Theme picker", "Four palettes.", proof{text: []string{"Terminal"}}, then(worked, pressing("ctrl+y"))),
		settings,
		one("search", "Transcript search", "Find text in the transcript.", proof{text: []string{"ceiling"}}, then(worked, pressing("ctrl+f"), typing("ceiling"))),
		one("rename", "Rename a session", "Give a session a name you will recognise.", proof{}, then((*director).crowd, pressing("ctrl+g", "r"))),
		one("copy", "Copy menu", "The reply, a code block, the last diff or the thinking.", proof{text: []string{"Last reply", "Last edit diff"}}, then(worked, pressing("tab", "Y"))),
		one("suggestions", "Suggested commands", "Shell commands from the last answer.", proof{text: []string{"go test ./..."}}, then(worked, pressing("alt+r"))),
		one("commands", "Shell commands", "Every command run or suggested in the session.", proof{text: []string{"go test ./internal/retry"}}, then(worked, pressing("alt+x"))),
		one("history", "Prompt history", "Prompts sent before.", proof{text: []string{"Why does the tower clock drift?"}}, func(d *director) error {
			if err := d.open(mainSession, "Explain the clock skew"); err != nil {
				return err
			}
			if err := d.typed("Why does the tower clock drift?"); err != nil {
				return err
			}
			return d.keys("enter", "ctrl+r")
		}),
		one("file", "File viewer", "A workspace file, opened at a line.", proof{text: []string{"maxShift"}}, then(worked, typing("/view "+backoffFile+":12"), pressing("enter"))),
	}
}

// builtinScenes types each command the UI answers itself.
func builtinScenes() []scene {
	worked := (*director).worked
	slash := func(name, args, title, summary string, p proof) scene {
		text := "/" + name
		if args != "" {
			text += " " + args
		}
		return scene{id: segmentID(spec.SegmentCommand, name), title: title, summary: summary,
			setup: then(worked, typing(text), pressing("enter")), settle: 400 * time.Millisecond, proof: p}
	}
	settings := slash("settings", "", "/settings", "Opens the settings picker.", proof{overlay: "settings"})
	settings.needsSettings = true
	sessions := slash("sessions", "", "/sessions", "Opens the session switcher.", proof{overlay: "sessions"})
	sessions.setup = then((*director).crowd, typing("/sessions"), pressing("enter"))
	queue := slash("queue", "clear", "/queue", "Manages the prompts waiting for the running turn. Here it clears them.", proof{text: []string{"cleared 1 queued prompt"}})
	queue.setup = then(queuedPrompt, typing("/queue clear"), pressing("enter"))
	return []scene{
		settings, sessions,
		slash("inspector", "on", "/inspector", "Opens the side drawer.", proof{text: []string{inspectorTabs}}),
		slash("stack", "on", "/stack", "Folds a turn's work into one row.", proof{text: []string{"work: stacked"}}),
		slash("verbose", "on", "/verbose", "Shows routine notices.", proof{text: []string{"transcript: verbose"}}),
		slash("quiet", "on", "/quiet", "Hides routine notices.", proof{text: []string{"transcript: quiet"}}),
		slash("attach", imageFile, "/attach", "Attaches an image to the prompt.", proof{text: []string{"1/4 attached"}}),
		slash("edit", "", "/edit", "Opens the prompt in your editor. The demo opens none.", proof{text: []string{"no editor was opened"}}),
		slash("multiline", "on", "/multiline", "Enter adds a line instead of sending.", proof{text: []string{"multiline on"}}),
		queue,
		slash("suggestions", "", "/suggestions", "Lists shell commands from the last answer.", proof{overlay: "suggestions"}),
		slash("view", backoffFile, "/view", "Opens a file in the viewer.", proof{overlay: "file"}),
		slash("commands", "", "/commands", "Lists the session's shell commands.", proof{overlay: "commands"}),
		slash("copy", "", "/copy", "Opens the copy menu.", proof{overlay: "copy"}),
		slash("theme", "", "/theme", "Opens the theme picker.", proof{overlay: "theme"}),
		slash("help", "", "/help", "Lists every key and command.", proof{overlay: "help"}),
		slash("clear", "", "/clear", "Clears the transcript on screen.", proof{absent: []string{"30 seconds"}}),
		slash("quit", "", "/quit", "Leaves Manvi. The demo stays.", proof{text: []string{"quit was not carried out"}}),
	}
}
