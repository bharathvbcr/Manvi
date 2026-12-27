package studio

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// maxQueued bounds the scripted beats waiting to play. A script is short; a
// queue this long means steps are adding turns faster than they are played.
const maxQueued = 20000

// beat is one scripted moment: an action, and how long after the previous one
// it arrives.
type beat struct {
	after time.Duration
	act   tui.Action
	// decide continues the script once an approval is answered. It is read only
	// on an ActionApprovalRequest beat.
	decide func(ui.Decision) *script
}

// queued is a beat with its moment on the virtual clock. seq keeps beats that
// share a moment in the order they were written.
type queued struct {
	at      time.Time
	seq     uint64
	session string
	beat    beat
}

// waiting is a script paused on an approval card.
type waiting struct {
	session string
	decide  func(ui.Decision) *script
}

// host is the project the demo shows. It implements everything the TUI can ask
// of a harness and does none of it: no model, network, process or file is
// reached from here, and every answer is scripted for an invented project.
type host struct {
	cat     Catalog
	clock   func() time.Time
	seq     uint64
	queue   []queued
	replies map[chan ui.Decision]waiting
	busy    map[string]bool
	opened  int
	turns   int
}

var (
	_ tui.Host           = (*host)(nil)
	_ tui.FileCompleter  = (*host)(nil)
	_ tui.FileReader     = (*host)(nil)
	_ tui.SessionResumer = (*host)(nil)
)

func newHost(cat Catalog, clock func() time.Time) *host {
	return &host{
		cat: cat, clock: clock,
		replies: map[chan ui.Decision]waiting{}, busy: map[string]bool{},
	}
}

// play queues a script to run from now.
func (h *host) play(session string, s *script) error {
	if s == nil {
		return nil
	}
	if s.err != nil {
		return s.err
	}
	if len(h.queue)+len(s.beats) > maxQueued {
		return fmt.Errorf("%d scripted events are already waiting; let them play first", len(h.queue))
	}
	at := h.clock()
	for _, b := range s.beats {
		at = at.Add(b.after)
		h.seq++
		h.queue = append(h.queue, queued{at: at, seq: h.seq, session: session, beat: b})
	}
	h.order()
	return nil
}

// order keeps the queue by moment, and by writing order within one.
func (h *host) order() {
	slices.SortFunc(h.queue, func(a, b queued) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.seq, b.seq))
	})
}

// next is the moment of the earliest queued beat.
func (h *host) next() (time.Time, bool) {
	if len(h.queue) == 0 {
		return time.Time{}, false
	}
	return h.queue[0].at, true
}

// due removes and returns the earliest beat whose moment has come.
func (h *host) due(now time.Time) (tui.Action, bool) {
	if len(h.queue) == 0 || h.queue[0].at.After(now) {
		return nil, false
	}
	q := h.queue[0]
	h.queue = h.queue[1:]
	return h.stamp(q.session, q.beat, now), true
}

// stamp turns a beat into the action to dispatch: an event gets its time, and
// an approval gets the channel its answer comes back on.
func (h *host) stamp(session string, b beat, now time.Time) tui.Action {
	switch t := b.act.(type) {
	case tui.ActionEvent:
		t.Event.At = now
		return t
	case tui.ActionApprovalRequest:
		t.Reply = make(chan ui.Decision, 1)
		h.replies[t.Reply] = waiting{session: session, decide: b.decide}
		return t
	case tui.ActionTurnStarted:
		h.busy[t.SessionID] = true
	case tui.ActionTurnEnded:
		delete(h.busy, t.SessionID)
	}
	return b.act
}

// decide delivers an answer and queues what the script does with it.
func (h *host) decide(e tui.EffectDecide) error {
	// The card may have filled the channel itself, so what is still waiting is
	// read from the host's own list.
	w, known := h.replies[e.Reply]
	if !known {
		return errors.New("no approval is waiting for that answer")
	}
	delete(h.replies, e.Reply)
	if w.decide == nil {
		return nil
	}
	return h.play(w.session, w.decide(e.Decision))
}

// drop forgets every queued beat of a session.
func (h *host) drop(session string) {
	h.queue = slices.DeleteFunc(h.queue, func(q queued) bool { return q.session == session })
	for reply, w := range h.replies {
		if w.session == session {
			delete(h.replies, reply)
		}
	}
	delete(h.busy, session)
}

// Submit plays the scripted turn that best fits what was asked.
func (h *host) Submit(ctx context.Context, sessionID, text string, images ...llm.ImageBlock) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.busy[sessionID] {
		return errors.New("a turn is already running in this session")
	}
	h.busy[sessionID] = true
	h.turns++
	return h.play(sessionID, turnFor(sessionID, fmt.Sprintf("t%d", h.turns), text, len(images)))
}

// Cancel stops the session's script where it is and ends the turn.
func (h *host) Cancel(sessionID string) {
	if !h.busy[sessionID] {
		return
	}
	h.drop(sessionID)
	s := newScript(sessionID, "cancel")
	s.act(200*time.Millisecond, tui.ActionTurnEnded{SessionID: sessionID, Canceled: true})
	h.seq++
	h.queue = append(h.queue, queued{at: h.clock().Add(s.beats[0].after), seq: h.seq, session: sessionID, beat: s.beats[0]})
	h.order()
}

// Command plays a slash command's scripted answer.
func (h *host) Command(ctx context.Context, sessionID, name, args string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.turns++
	s := newScript(sessionID, fmt.Sprintf("q%d", h.turns))
	s.act(0, tui.ActionTurnStarted{SessionID: sessionID})
	out, scripted := commandOutput(name)
	if !scripted {
		out = "the demo project has no scripted answer for /" + name
	}
	s.ev(0, ui.Event{Kind: ui.KindToolStart, Tool: "/" + name, Detail: args})
	result := ui.Event{Kind: ui.KindToolResult, Tool: "/" + name, Text: out, IsError: !scripted}
	if name == "flags" && strings.HasPrefix(strings.TrimSpace(args), "set ") {
		result.Text = "the demo changes no setting; /flags set was not run"
	}
	s.ev(350*time.Millisecond, result)
	s.act(50*time.Millisecond, tui.ActionTurnEnded{SessionID: sessionID})
	h.busy[sessionID] = true
	return h.play(sessionID, s)
}

// Commands lists the real program's commands.
func (h *host) Commands() []tui.CommandSpec { return slices.Clone(h.cat.HostCommands) }

// Settings lists the settings the caller supplied.
func (h *host) Settings() []tui.SettingSpec { return slices.Clone(h.cat.Settings) }

// NewSession names the next invented session.
func (h *host) NewSession(ctx context.Context) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	h.opened++
	return fmt.Sprintf("lantern-new-%d", h.opened), fmt.Sprintf("New session %d", h.opened), nil
}

// CloseSession forgets the session's script. There is no lease to give back.
func (h *host) CloseSession(ctx context.Context, sessionID string) error {
	h.drop(sessionID)
	return ctx.Err()
}

// ResumeSession opens one of the invented daemon sessions.
func (h *host) ResumeSession(ctx context.Context, storeID string) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	for _, d := range daemonSessions(h.clock()) {
		if d.SessionID == storeID {
			h.opened++
			return fmt.Sprintf("lantern-resumed-%d", h.opened), d.Prompt, nil
		}
	}
	return "", "", fmt.Errorf("the demo project has no saved session %q", storeID)
}

// openImage answers a path given to /attach, or picked after an @. There is one
// image in the invented project; any other path is refused without being looked
// at, because a tour may have been written by a stranger.
func (h *host) openImage(path string) (ui.ImageAttachment, error) {
	if p := filepath.ToSlash(path); p == imageFile || p == projectRoot+"/"+imageFile {
		return demoImage()
	}
	return ui.ImageAttachment{}, errors.New("the demo project has no such image, and a demo opens no other file")
}

// Files completes an @-mention from the invented tree.
func (h *host) Files(query string) []string {
	query = strings.ToLower(query)
	var out []string
	for _, f := range projectFiles() {
		if strings.Contains(strings.ToLower(f.path), query) {
			out = append(out, f.path)
		}
	}
	if strings.Contains(imageFile, query) {
		out = append(out, imageFile)
	}
	return out
}

// ReadWorkspaceFile answers from the invented tree and never from disk.
func (h *host) ReadWorkspaceFile(path string, maxBytes int64) (tui.FileReadResult, error) {
	for _, f := range projectFiles() {
		if f.path == path {
			return bounded(f.path, f.text, maxBytes, false)
		}
	}
	return tui.FileReadResult{}, errors.New("the demo project has no such file")
}

// ReadArtifact answers from the invented artifacts.
func (h *host) ReadArtifact(name string, maxBytes int64) (tui.FileReadResult, error) {
	if name == planArtifact {
		return bounded(name, planText, maxBytes, true)
	}
	return tui.FileReadResult{}, errors.New("the demo project has no such artifact")
}

func bounded(path, text string, maxBytes int64, artifact bool) (tui.FileReadResult, error) {
	if maxBytes <= 0 {
		return tui.FileReadResult{}, fmt.Errorf("a read limit of %d bytes reads nothing", maxBytes)
	}
	res := tui.FileReadResult{Path: path, Content: text, Size: int64(len(text)), IsArtifact: artifact}
	if res.Size > maxBytes {
		res.Content, res.Truncated = strings.ToValidUTF8(text[:maxBytes], ""), true
	}
	return res, nil
}

// script builds the beats of one session's turn.
type script struct {
	id    string
	turn  string
	calls int
	beats []beat
	err   error
}

func newScript(session, turn string) *script { return &script{id: session, turn: turn} }

// act adds any action.
func (s *script) act(after time.Duration, a tui.Action) *script {
	s.beats = append(s.beats, beat{after: after, act: a})
	return s
}

// ev adds an event for this session.
func (s *script) ev(after time.Duration, e ui.Event) *script {
	return s.act(after, tui.ActionEvent{SessionID: s.id, Event: e})
}

// ask adds an approval request, and the script that follows its answer.
func (s *script) ask(after time.Duration, req ui.Request, decide func(ui.Decision) *script) *script {
	s.beats = append(s.beats, beat{
		after: after, act: tui.ActionApprovalRequest{SessionID: s.id, Request: req}, decide: decide,
	})
	return s
}

// stream adds text the way a model sends it, a few words at a time.
func (s *script) stream(kind ui.Kind, text string, pace time.Duration) *script {
	words := strings.SplitAfter(text, " ")
	for chunk := range slices.Chunk(words, 3) {
		s.ev(pace, ui.Event{Kind: kind, Text: strings.Join(chunk, "")})
	}
	return s
}

// call adds a tool call and its result.
func (s *script) call(tool string, args map[string]any, took time.Duration, result ui.Event) *script {
	id := s.start(150*time.Millisecond, tool, args)
	result.Kind, result.CallID, result.Tool = ui.KindToolResult, id, tool
	return s.ev(took, result)
}

// start adds a tool call with no result yet and returns its call id.
func (s *script) start(after time.Duration, tool string, args map[string]any) string {
	raw, err := json.Marshal(args, json.Deterministic(true))
	if err != nil {
		s.err = errors.Join(s.err, fmt.Errorf("arguments of %s: %w", tool, err))
	}
	s.calls++
	id := fmt.Sprintf("%s-%s-%d", s.id, s.turn, s.calls)
	s.ev(after, ui.Event{Kind: ui.KindToolStart, CallID: id, Tool: tool, Arguments: raw})
	return id
}

// begin and end frame a turn.
func (s *script) begin(prompt string) *script {
	s.act(0, tui.ActionTurnStarted{SessionID: s.id})
	return s.ev(0, ui.Event{Kind: ui.KindTurnStart, Text: prompt})
}

func (s *script) end() *script {
	s.ev(100*time.Millisecond, ui.Event{Kind: ui.KindTurnEnd})
	return s.act(0, tui.ActionTurnEnded{SessionID: s.id})
}
