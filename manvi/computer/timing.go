package computer

import (
	"errors"
	"strings"
	"time"
)

const (
	// RecordSchemaV1 is the original events.jsonl record schema without six-clock timings.
	RecordSchemaV1 = 1
	// RecordSchemaV2 adds optional secret-scrubbed six-clock timing payloads to computer.Record.
	RecordSchemaV2 = 2
)

// ActionTiming captures per-action six-clock latency metrics in milliseconds,
// modeled on monotonic per-stage instrumentation (observation, transport,
// inference, dispatch, app_response, feedback, line, total).
//
// These are the clocks of whoever decides the actions: only that host can time
// model inference, transport, and feedback, so the runner never fills them in
// and a host attaches them to its own Records. They are distinct from
// ObservationTimings and ReceiptTimings, which break one broker operation into
// the native phases the broker and client measured themselves.
//
// All fields are exported value types so ownedRecord and Jarvis's ownedCopy
// copy ActionTiming without hidden references.
type ActionTiming struct {
	ObservationMS int64  `json:"observation"`
	TransportMS   int64  `json:"transport"`
	InferenceMS   int64  `json:"inference"`
	DispatchMS    int64  `json:"dispatch"`
	AppResponseMS int64  `json:"app_response"`
	FeedbackMS    int64  `json:"feedback"`
	LineMS        int64  `json:"line"`
	TotalMS       int64  `json:"total"`
	Action        string `json:"action,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Label         string `json:"label,omitempty"`
}

// Validate checks that every duration is non-negative and string metadata is
// bounded and contains no NUL bytes.
func (t ActionTiming) Validate() error {
	if t.ObservationMS < 0 || t.TransportMS < 0 || t.InferenceMS < 0 ||
		t.DispatchMS < 0 || t.AppResponseMS < 0 || t.FeedbackMS < 0 ||
		t.LineMS < 0 || t.TotalMS < 0 {
		return errors.New("six-clock timing durations must be non-negative")
	}
	for _, s := range []string{t.Action, t.Mode, t.Label} {
		if len(s) > 8192 || strings.ContainsRune(s, '\x00') {
			return errors.New("six-clock timing metadata must be bounded and contain no NUL")
		}
	}
	return nil
}

// Scrub returns a copy of t with all free-text fields passed through clean.
func (t ActionTiming) Scrub(clean func(string) string) ActionTiming {
	if clean == nil {
		return t
	}
	if t.Action != "" {
		t.Action = clean(t.Action)
	}
	if t.Mode != "" {
		t.Mode = clean(t.Mode)
	}
	if t.Label != "" {
		t.Label = clean(t.Label)
	}
	return t
}

// ActionClock records up to eight monotonic timestamps across a single action
// lifecycle and computes the six-clock millisecond breakdown.
type ActionClock struct {
	action        string
	mode          string
	label         string
	captureStart  time.Time
	captureEnd    time.Time
	requestSent   time.Time
	inferenceEnd  time.Time
	dispatchStart time.Time
	dispatchEnd   time.Time
	appResponse   time.Time
	feedbackEnd   time.Time
}

// NewActionClock starts a monotonic six-clock timer for an action in mode.
func NewActionClock(action, mode string) *ActionClock {
	now := time.Now()
	return &ActionClock{
		action:       action,
		mode:         mode,
		captureStart: now,
	}
}

func (c *ActionClock) SetLabel(label string) { c.label = label }
func (c *ActionClock) MarkCaptureStart()     { c.captureStart = time.Now() }
func (c *ActionClock) MarkCaptureEnd()       { c.captureEnd = time.Now() }
func (c *ActionClock) MarkRequestSent()      { c.requestSent = time.Now() }
func (c *ActionClock) MarkInferenceEnd()     { c.inferenceEnd = time.Now() }
func (c *ActionClock) MarkDispatchStart()    { c.dispatchStart = time.Now() }
func (c *ActionClock) MarkDispatchEnd()      { c.dispatchEnd = time.Now() }
func (c *ActionClock) MarkAppResponse()      { c.appResponse = time.Now() }
func (c *ActionClock) MarkFeedbackEnd()      { c.feedbackEnd = time.Now() }

// SetStageTimes sets explicit timestamps (primarily for deterministic testing).
func (c *ActionClock) SetStageTimes(captureStart, captureEnd, requestSent, inferenceEnd, dispatchStart, dispatchEnd, appResponse, feedbackEnd time.Time) {
	c.captureStart = captureStart
	c.captureEnd = captureEnd
	c.requestSent = requestSent
	c.inferenceEnd = inferenceEnd
	c.dispatchStart = dispatchStart
	c.dispatchEnd = dispatchEnd
	c.appResponse = appResponse
	c.feedbackEnd = feedbackEnd
}

func nonNegativeMillis(start, end time.Time) int64 {
	if start.IsZero() || end.IsZero() {
		return 0
	}
	d := end.Sub(start).Milliseconds()
	if d < 0 {
		return 0
	}
	return d
}

// Build finalizes the monotonic marks into an ActionTiming snapshot.
func (c *ActionClock) Build() ActionTiming {
	end := c.feedbackEnd
	if end.IsZero() {
		end = time.Now()
	}
	obs := nonNegativeMillis(c.captureStart, c.captureEnd)
	xport := nonNegativeMillis(c.captureEnd, c.requestSent)
	infer := nonNegativeMillis(c.requestSent, c.inferenceEnd)
	disp := nonNegativeMillis(c.dispatchStart, c.dispatchEnd)
	appResp := nonNegativeMillis(c.dispatchEnd, c.appResponse)
	fdbk := nonNegativeMillis(c.appResponse, c.feedbackEnd)
	line := obs + xport + infer + disp + appResp + fdbk
	total := nonNegativeMillis(c.captureStart, end)
	if total < line {
		total = line
	}
	return ActionTiming{
		ObservationMS: obs,
		TransportMS:   xport,
		InferenceMS:   infer,
		DispatchMS:    disp,
		AppResponseMS: appResp,
		FeedbackMS:    fdbk,
		LineMS:        line,
		TotalMS:       total,
		Action:        c.action,
		Mode:          c.mode,
		Label:         c.label,
	}
}
