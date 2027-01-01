package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func (c *Client) dispatchEvent(eventName string, payload json.RawMessage) {
	if eventName != BrokerEventAX {
		return
	}
	var ev AXEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return
	}
	c.mu.Lock()
	var targets []*axSubscriber
	for _, sub := range c.axSubs {
		if sub.sessionID == "" || sub.sessionID == ev.SessionID {
			targets = append(targets, sub)
		}
	}
	c.mu.Unlock()
	for _, sub := range targets {
		sub.push(ev)
	}
}

func (c *Client) setActiveSession(s Session) {
	if s.ID == "" {
		return
	}
	cp := s
	cp.Surface = s.Surface.Clone()
	c.mu.Lock()
	c.activeSession = &cp
	c.mu.Unlock()
}

func (c *Client) clearActiveSession(sessionID string) {
	c.mu.Lock()
	if c.activeSession != nil && c.activeSession.ID == sessionID {
		c.activeSession = nil
	}
	var closing []*axSubscriber
	for id, sub := range c.axSubs {
		if sub.sessionID == sessionID {
			closing = append(closing, sub)
			delete(c.axSubs, id)
		}
	}
	c.mu.Unlock()
	for _, sub := range closing {
		sub.close()
	}
}

func (c *Client) currentSession() (Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeSession == nil {
		return Session{}, false
	}
	cp := *c.activeSession
	cp.Surface = cp.Surface.Clone()
	return cp, true
}

// SubscribeAXEvents subscribes to lightweight native accessibility push events
// for session s. Cancelling ctx unregisters the subscriber, closes the returned
// channel, and sends a best-effort bounded unsubscribe_ax to the broker when no
// other subscribers remain for s.
func (c *Client) SubscribeAXEvents(ctx context.Context, s Session) (<-chan AXEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ID == "" {
		return nil, errors.New("session identity required for AX subscription")
	}
	sub := newAXSubscriber(s.ID)
	c.mu.Lock()
	if c.closed {
		err := c.terminal
		c.mu.Unlock()
		return nil, err
	}
	if c.axSubs == nil {
		c.axSubs = map[uint64]*axSubscriber{}
	}
	c.axNextID++
	subID := c.axNextID
	c.axSubs[subID] = sub
	c.mu.Unlock()

	if _, err := c.Call(ctx, "subscribe_ax", &s, nil); err != nil {
		c.mu.Lock()
		delete(c.axSubs, subID)
		c.mu.Unlock()
		sub.close()
		return nil, err
	}

	c.setActiveSession(s)
	go func() {
		select {
		case <-ctx.Done():
		case <-c.done:
		}
		c.mu.Lock()
		_, existed := c.axSubs[subID]
		delete(c.axSubs, subID)
		closed := c.closed
		remaining := 0
		for _, other := range c.axSubs {
			if other.sessionID == s.ID {
				remaining++
			}
		}
		c.mu.Unlock()
		sub.close()
		if existed && remaining == 0 && !closed {
			unsubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
			_, _ = c.Call(unsubCtx, "unsubscribe_ax", &s, nil)
			cancel()
		}
	}()
	return sub.ch, nil
}

// SubscribeAX subscribes to lightweight accessibility updates on the client's
// currently attached session, adapting each pushed AXEvent into a metadata-only
// Observation wakeup signal without raw element values or screenshots.
func (c *Client) SubscribeAX(ctx context.Context) (<-chan Observation, error) {
	s, ok := c.currentSession()
	if !ok {
		return nil, errors.New("no active session for AX subscription")
	}
	events, err := c.SubscribeAXEvents(ctx, s)
	if err != nil {
		return nil, err
	}
	surface := s.EffectiveSurface().Clone()
	out := make(chan Observation, axSubscriberBuffer)
	go func() {
		defer close(out)
		for ev := range events {
			obs := Observation{
				ID:               fmt.Sprintf("ax-event-%d", ev.Seq),
				Epoch:            ev.Epoch,
				CapturedAtMillis: ev.TimestampMS,
				TreeAtMillis:     ev.TimestampMS,
				Surface:          surface.Clone(),
			}
			select {
			case out <- obs:
			default:
				select {
				case <-out:
				default:
				}
				select {
				case out <- obs:
				default:
				}
			}
		}
	}()
	return out, nil
}
