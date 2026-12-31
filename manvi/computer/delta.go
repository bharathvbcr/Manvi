package computer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"math"
	"strings"
)

// CapabilityScreenDelta is the additive capability name negotiated at attach
// time to enable changed-region delta payloads and verified_t freshness metadata.
const CapabilityScreenDelta = "screen.delta"

const observationRingCapacity = 4

type sessionDeltaState struct {
	// base is the observation whose frame baseline holds.
	base     string
	baseline *image.RGBA
	fullPNG  string
	width    uint32
	height   uint32
	ring     []Observation
}

func isUnknownCapabilitiesField(err error) bool { return isUnknownField(err, "capabilities") }

// isUnknownField reports whether a broker refused a request, before acting on it,
// because it predates field.
func isUnknownField(err error, field string) bool {
	var be *BrokerError
	if !errors.As(err, &be) || be.Code != "invalid_request" || (be.Delivery != "" && be.Delivery != "not_sent") {
		return false
	}
	// serde names the offending field first and then lists the accepted ones, so
	// only the quoted field right after "unknown field" identifies the refusal.
	return strings.Contains(be.Message, "unknown field `"+field+"`")
}

func (c *Client) deltaStateLocked(sessionID string) *sessionDeltaState {
	if c.deltaSessions == nil {
		c.deltaSessions = make(map[string]*sessionDeltaState)
	}
	st, ok := c.deltaSessions[sessionID]
	if !ok {
		st = &sessionDeltaState{}
		c.deltaSessions[sessionID] = st
	}
	return st
}

func (c *Client) clearDeltaSession(sessionID string) {
	if sessionID == "" {
		return
	}
	c.deltaMu.Lock()
	delete(c.deltaSessions, sessionID)
	c.deltaMu.Unlock()
}

func (c *Client) resetDeltaBaseline(sessionID string) {
	if sessionID == "" {
		return
	}
	c.deltaMu.Lock()
	if st, ok := c.deltaSessions[sessionID]; ok {
		st.base = ""
		st.baseline = nil
		st.fullPNG = ""
		st.width = 0
		st.height = 0
	}
	c.deltaMu.Unlock()
}

// observePayload names the frame this client can patch, so a broker whose last
// reply never arrived sends a full frame instead of a change to an unseen one.
func (c *Client) observePayload(s Session) (json.RawMessage, error) {
	if !s.ScreenDelta {
		return nil, nil
	}
	c.deltaMu.Lock()
	base := ""
	if st, ok := c.deltaSessions[s.ID]; ok {
		base = st.base
	}
	c.deltaMu.Unlock()
	return json.Marshal(struct {
		DeltaBase string `json:"delta_base,omitempty"`
	}{base})
}

// LatestObservation returns the newest reconstructed observation stored in the
// client's broker-backed observation ring for sessionID, if any.
func (c *Client) LatestObservation(sessionID string) (Observation, bool) {
	c.deltaMu.Lock()
	defer c.deltaMu.Unlock()
	st, ok := c.deltaSessions[sessionID]
	if !ok || len(st.ring) == 0 {
		return Observation{}, false
	}
	return ownedObservation(st.ring[len(st.ring)-1]), true
}

// ObservationRing returns a snapshot copy of the bounded observation ring for
// sessionID, ordered oldest to newest.
func (c *Client) ObservationRing(sessionID string) []Observation {
	c.deltaMu.Lock()
	defer c.deltaMu.Unlock()
	st, ok := c.deltaSessions[sessionID]
	if !ok || len(st.ring) == 0 {
		return nil
	}
	out := make([]Observation, len(st.ring))
	for i := range st.ring {
		out[i] = ownedObservation(st.ring[i])
	}
	return out
}

func pushRing(st *sessionDeltaState, o Observation) {
	o = ownedObservation(o)
	if len(st.ring) >= observationRingCapacity {
		copy(st.ring, st.ring[1:])
		st.ring[len(st.ring)-1] = o
		return
	}
	st.ring = append(st.ring, o)
}

// reconstructObservation turns a delta or unchanged observation from a
// screen.delta-enabled broker into a full-frame Observation suitable for
// computer.Sanitize, and updates the per-session baseline and observation ring.
func (c *Client) reconstructObservation(s Session, o *Observation) error {
	if o == nil {
		return nil
	}
	if o.Screenshot == nil {
		if o.ChangedRect != nil {
			return errors.New("screen delta observation carries no screenshot")
		}
		// Nothing was captured; the frame held stays the baseline.
		return nil
	}
	c.deltaMu.Lock()
	defer c.deltaMu.Unlock()

	if o.Screenshot.DeltaRect != nil {
		rect := *o.Screenshot.DeltaRect
		x, y, w, h := rect[0], rect[1], rect[2], rect[3]
		if w == 0 || h == 0 {
			return errors.New("screen delta rectangle has zero area")
		}
		if uint64(x)+uint64(w) > uint64(o.Screenshot.Width) || uint64(y)+uint64(h) > uint64(o.Screenshot.Height) {
			return fmt.Errorf("screen delta rectangle [%d,%d,%d,%d] exceeds frame %dx%d", x, y, w, h, o.Screenshot.Width, o.Screenshot.Height)
		}
		st, ok := c.deltaSessions[s.ID]
		if !ok || st.baseline == nil {
			return errors.New("missing baseline keyframe for screen delta")
		}
		if st.width != o.Screenshot.Width || st.height != o.Screenshot.Height {
			return fmt.Errorf("screen delta frame %dx%d does not match baseline %dx%d", o.Screenshot.Width, o.Screenshot.Height, st.width, st.height)
		}
		patchBytes, err := base64.StdEncoding.DecodeString(o.Screenshot.Base64)
		if err != nil {
			return fmt.Errorf("invalid screen delta encoding: %w", err)
		}
		patchImg, err := png.Decode(bytes.NewReader(patchBytes))
		if err != nil {
			return fmt.Errorf("invalid screen delta PNG: %w", err)
		}
		pb := patchImg.Bounds()
		pw, ph := pb.Dx(), pb.Dy()
		if pw < 0 || ph < 0 || int64(pw) != int64(w) || int64(ph) != int64(h) {
			return fmt.Errorf("screen delta image %dx%d does not match delta_rect %dx%d", pw, ph, w, h)
		}
		reconstructed := image.NewRGBA(st.baseline.Bounds())
		draw.Draw(reconstructed, reconstructed.Bounds(), st.baseline, st.baseline.Bounds().Min, draw.Src)
		dstRect := image.Rect(int(x), int(y), int(x+w), int(y+h))
		draw.Draw(reconstructed, dstRect, patchImg, pb.Min, draw.Src)

		var encoded bytes.Buffer
		if err := png.Encode(&encoded, reconstructed); err != nil {
			return fmt.Errorf("encode reconstructed screenshot: %w", err)
		}
		fullB64 := base64.StdEncoding.EncodeToString(encoded.Bytes())
		o.Screenshot.Base64 = fullB64
		o.Screenshot.DeltaRect = nil
		st.baseline = reconstructed
		st.fullPNG = fullB64
		st.base = o.ID
		pushRing(st, *o)
		return nil
	}

	// Unchanged observation: empty base64 with empty changed_rect [].
	if o.Screenshot.Base64 == "" && o.ChangedRect != nil && len(*o.ChangedRect) == 0 {
		st, ok := c.deltaSessions[s.ID]
		if !ok || st.baseline == nil || st.fullPNG == "" {
			return errors.New("missing baseline keyframe for unchanged observation")
		}
		if o.Screenshot.Width != 0 && o.Screenshot.Height != 0 && (st.width != o.Screenshot.Width || st.height != o.Screenshot.Height) {
			return fmt.Errorf("unchanged observation %dx%d does not match baseline %dx%d", o.Screenshot.Width, o.Screenshot.Height, st.width, st.height)
		}
		o.Screenshot.Width = st.width
		o.Screenshot.Height = st.height
		o.Screenshot.Base64 = st.fullPNG
		st.base = o.ID
		if len(st.ring) > 0 && o.VerifiedAtMillis > 0 {
			st.ring[len(st.ring)-1].VerifiedAtMillis = o.VerifiedAtMillis
		}
		pushRing(st, *o)
		return nil
	}

	// Full frame (keyframe, heartbeat, or legacy broker).
	if s.HasCapability(CapabilityScreenDelta) || o.ChangedRect != nil {
		rawPNG, err := base64.StdEncoding.DecodeString(o.Screenshot.Base64)
		if err != nil {
			return fmt.Errorf("invalid keyframe screenshot encoding: %w", err)
		}
		img, err := png.Decode(bytes.NewReader(rawPNG))
		if err != nil {
			return fmt.Errorf("invalid keyframe PNG: %w", err)
		}
		bw, bh := img.Bounds().Dx(), img.Bounds().Dy()
		if bw < 0 || bh < 0 || int64(bw) > math.MaxUint32 || int64(bh) > math.MaxUint32 {
			return fmt.Errorf("invalid keyframe dimensions %dx%d", bw, bh)
		}
		rgba := image.NewRGBA(image.Rect(0, 0, bw, bh))
		draw.Draw(rgba, rgba.Bounds(), img, img.Bounds().Min, draw.Src)
		st := c.deltaStateLocked(s.ID)
		st.baseline = rgba
		st.fullPNG = o.Screenshot.Base64
		st.base = o.ID
		st.width = uint32(bw)
		st.height = uint32(bh)
		pushRing(st, *o)
	}
	return nil
}
