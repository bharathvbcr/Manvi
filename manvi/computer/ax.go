package computer

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
)

const (
	// BrokerEventAX is the unsolicited broker event name for accessibility push updates.
	BrokerEventAX = "ax_event"

	AXEventFocusedElementChanged = "focused_element_changed"
	AXEventFocusedWindowChanged  = "focused_window_changed"
	AXEventWindowCreated         = "window_created"
	AXEventSheetCreated          = "sheet_created"
	AXEventValueChanged          = "value_changed"

	axSubscriberBuffer = 32

	// eventAXObservation is the unsolicited broker event name for debounced
	// accessibility-only snapshots.
	eventAXObservation = "ax_observation"
	axSubQueueDepth    = 2
)

// AXEvent is a compact, metadata-only accessibility notification pushed by the
// native broker. It never carries raw accessibility text, element values, or
// screenshots.
type AXEvent struct {
	SessionID   string `json:"session_id"`
	Epoch       uint64 `json:"epoch"`
	PID         uint32 `json:"pid"`
	Kind        string `json:"kind"`
	Seq         uint64 `json:"seq"`
	TimestampMS uint64 `json:"timestamp_ms"`
}

type axSubscriber struct {
	sessionID string
	mu        sync.Mutex
	closed    bool
	ch        chan AXEvent
}

func newAXSubscriber(sessionID string) *axSubscriber {
	return &axSubscriber{
		sessionID: sessionID,
		ch:        make(chan AXEvent, axSubscriberBuffer),
	}
}

// push delivers ev without blocking, dropping the oldest unread event when the
// subscriber buffer is full so a chatty target app can never stall Client.read.
func (s *axSubscriber) push(ev AXEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.ch <- ev:
		return
	default:
	}
	select {
	case <-s.ch:
	default:
	}
	select {
	case s.ch <- ev:
	default:
	}
}

func (s *axSubscriber) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
}

// axSubscription receives one session's debounced snapshots.
type axSubscription struct {
	sessionID string
	ch        chan Observation
	closed    bool
}

func (c *Client) deliverAXEvent(payload json.RawMessage) {
	var ev AXEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return
	}
	c.mu.Lock()
	var targets []*axSubscriber
	for _, sub := range c.axEventSubs {
		if sub.sessionID == ev.SessionID {
			targets = append(targets, sub)
		}
	}
	c.mu.Unlock()
	for _, sub := range targets {
		sub.push(ev)
	}
}

func (c *Client) closeAllAXSubsLocked() {
	for id, sub := range c.axSubs {
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		delete(c.axSubs, id)
	}
	for id, sub := range c.axEventSubs {
		sub.close()
		delete(c.axEventSubs, id)
	}
}

func (c *Client) closeAXSubLocked(sessionID string) {
	if sub, ok := c.axSubs[sessionID]; ok {
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		delete(c.axSubs, sessionID)
	}
}

func (c *Client) trackSession(s Session) {
	if s.ID == "" {
		return
	}
	c.mu.Lock()
	if c.sessions == nil {
		c.sessions = map[string]Session{}
	}
	s.Surface = s.Surface.Clone()
	c.sessions[s.ID] = s
	c.activeSessionID = s.ID
	c.mu.Unlock()
}

func (c *Client) forgetSession(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	delete(c.sessions, sessionID)
	if c.activeSessionID == sessionID {
		c.activeSessionID = ""
	}
	c.closeAXSubLocked(sessionID)
	for id, sub := range c.axEventSubs {
		if sub.sessionID == sessionID {
			sub.close()
			delete(c.axEventSubs, id)
		}
	}
	c.mu.Unlock()
}

func (c *Client) deliverAXObservation(sessionID string, epoch uint64, raw json.RawMessage) {
	if sessionID == "" || len(raw) == 0 {
		return
	}
	var o Observation
	if err := json.Unmarshal(raw, &o); err != nil {
		return
	}
	if err := adoptLegacyWindow(raw, &o); err != nil {
		return
	}
	// Pushed accessibility snapshots never carry screenshots.
	o.Screenshot = nil

	c.mu.Lock()
	defer c.mu.Unlock()
	sub := c.axSubs[sessionID]
	sess, hasSess := c.sessions[sessionID]
	if sub == nil || sub.closed || !hasSess {
		return
	}
	expected := sess.EffectiveSurface()
	if o.ID == "" || epoch != sess.Epoch || o.Epoch != sess.Epoch || !o.Surface.ValidIdentity() || !expected.SameIdentity(o.Surface) {
		return
	}
	if expected.Kind == SurfaceOSWindow {
		if o.Surface.WindowID != expected.WindowID || o.Surface.ProcessIdentity != expected.ProcessIdentity {
			return
		}
	}
	// Strict drop-oldest bounded queue delivery: never block Client.read.
	select {
	case sub.ch <- o:
	default:
		select {
		case <-sub.ch:
		default:
		}
		select {
		case sub.ch <- o:
		default:
		}
	}
}

func (c *Client) currentSession() (Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.sessions[c.activeSessionID]
	if !ok {
		return Session{}, false
	}
	s.Surface = s.Surface.Clone()
	return s, true
}

// subscribeAX tracks s, registers a subscriber under c.mu and asks the broker
// for its watcher. The broker reuses a live watcher, so every subscriber may ask.
// Registration comes first because a push can precede the reply.
func (c *Client) subscribeAX(ctx context.Context, s Session, register, drop func()) error {
	if s.ID == "" {
		return errors.New("session ID required for AX subscription")
	}
	c.axOps.Lock()
	defer c.axOps.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.closed {
		err := c.terminal
		c.mu.Unlock()
		return err
	}
	// A caller may hold an older copy of the session; never go back an epoch.
	known, tracked := c.sessions[s.ID]
	c.mu.Unlock()
	if !tracked || s.Epoch >= known.Epoch {
		c.trackSession(s)
	}
	c.mu.Lock()
	if c.closed {
		err := c.terminal
		c.mu.Unlock()
		return err
	}
	register()
	c.mu.Unlock()

	if _, err := c.Call(ctx, "subscribe_ax", &s, nil); err != nil {
		c.mu.Lock()
		drop()
		c.mu.Unlock()
		if ctx.Err() != nil {
			// The broker may have started the watcher for an abandoned request.
			c.releaseAXWatcher(ctx, s)
		}
		return err
	}
	return nil
}

// releaseAXWatcher sends a best-effort bounded unsubscribe_ax once session s has
// no subscriber of either kind. The caller holds axOps.
func (c *Client) releaseAXWatcher(ctx context.Context, s Session) {
	c.mu.Lock()
	inUse := c.closed || c.axSubs[s.ID] != nil
	for _, sub := range c.axEventSubs {
		inUse = inUse || sub.sessionID == s.ID
	}
	if latest, ok := c.sessions[s.ID]; ok {
		s = latest
	}
	c.mu.Unlock()
	if inUse {
		return
	}
	unsubCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
	defer stop()
	_, _ = c.Call(unsubCtx, "unsubscribe_ax", &s, nil)
}

// endAXSubscription waits for ctx or the broker to end, then drops the
// subscriber. drop runs under c.mu and reports whether it was still registered:
// one that detach or a replacement already closed owes the broker nothing.
func (c *Client) endAXSubscription(ctx context.Context, s Session, drop func() bool) {
	select {
	case <-ctx.Done():
	case <-c.done:
		return
	}
	c.mu.Lock()
	existed := drop()
	c.mu.Unlock()
	if existed {
		c.axOps.Lock()
		defer c.axOps.Unlock()
		c.releaseAXWatcher(ctx, s)
	}
}

// SubscribeAXEvents subscribes to lightweight native accessibility push events
// for session s. A session may have any number of these subscribers. Cancelling
// ctx closes the returned channel, and the broker's watcher stops when no
// subscriber of either kind remains for s.
func (c *Client) SubscribeAXEvents(ctx context.Context, s Session) (<-chan AXEvent, error) {
	sub := newAXSubscriber(s.ID)
	var subID uint64
	drop := func() bool {
		_, existed := c.axEventSubs[subID]
		delete(c.axEventSubs, subID)
		sub.close()
		return existed
	}
	if err := c.subscribeAX(ctx, s, func() {
		if c.axEventSubs == nil {
			c.axEventSubs = map[uint64]*axSubscriber{}
		}
		c.axNextID++
		subID = c.axNextID
		c.axEventSubs[subID] = sub
	}, func() { drop() }); err != nil {
		return nil, err
	}
	go c.endAXSubscription(ctx, s, drop)
	return sub.ch, nil
}

// SubscribeAX subscribes to debounced accessibility-only observation snapshots
// pushed by the broker for the client's active attached session. It directly
// satisfies Jarvis's AXUpdateSource interface. On non-macOS platforms the
// broker returns a structured unsupported_platform BrokerError.
func (c *Client) SubscribeAX(ctx context.Context) (<-chan Observation, error) {
	s, ok := c.currentSession()
	if !ok {
		return nil, errors.New("no active attached session for AX subscription")
	}
	return c.SubscribeAXSession(ctx, s)
}

// SubscribeAXSession subscribes to debounced accessibility-only observation
// snapshots pushed by the broker for session s, replacing an earlier snapshot
// subscription of s. Snapshots arrive on a bounded drop-oldest channel (depth 2)
// and are validated against s's epoch, window ID, and process identity.
func (c *Client) SubscribeAXSession(ctx context.Context, s Session) (<-chan Observation, error) {
	sub := &axSubscription{
		sessionID: s.ID,
		ch:        make(chan Observation, axSubQueueDepth),
	}
	drop := func() bool {
		if c.axSubs[s.ID] != sub {
			return false
		}
		c.closeAXSubLocked(s.ID)
		return true
	}
	if err := c.subscribeAX(ctx, s, func() {
		if c.axSubs == nil {
			c.axSubs = map[string]*axSubscription{}
		}
		c.closeAXSubLocked(s.ID)
		c.axSubs[s.ID] = sub
	}, func() { drop() }); err != nil {
		return nil, err
	}
	go c.endAXSubscription(ctx, s, drop)
	return sub.ch, nil
}
