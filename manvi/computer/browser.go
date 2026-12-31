package computer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Bounded DOM traversal limits aligned with vani/extension/src/composeddom.ts
// and native/crates/desktop-core/src/browser.rs.
const (
	ComposedMaxDepth = 4
	ComposedMaxNodes = 15000
	ComposedMaxMs    = 200
)

// BrowserTransportKind identifies the transport backing a BrowserAdapter.
type BrowserTransportKind string

const (
	TransportExtension BrowserTransportKind = "extension"
	TransportCDP       BrowserTransportKind = "cdp"
	TransportBiDi      BrowserTransportKind = "bidi"
)

// FlowHaltReason enumerates the multi-step flow halt semantics aligned with
// vani/extension/src/multistep.ts:L18-L31.
type FlowHaltReason string

const (
	HaltFinalSubmit             FlowHaltReason = "final_submit"
	HaltMissedFields            FlowHaltReason = "missed_fields"
	HaltFileMissing             FlowHaltReason = "file_missing"
	HaltValidationError         FlowHaltReason = "validation_error"
	HaltMFAOrCaptcha            FlowHaltReason = "mfa_or_captcha"
	HaltNoAdvanceButton         FlowHaltReason = "no_advance_button"
	HaltAmbiguousAdvanceButtons FlowHaltReason = "ambiguous_advance_buttons"
	HaltStagnation              FlowHaltReason = "stagnation"
	HaltMaxSteps                FlowHaltReason = "max_steps"
	HaltOriginChanged           FlowHaltReason = "origin_changed"
	HaltUserStopped             FlowHaltReason = "user_stopped"
	HaltFillError               FlowHaltReason = "fill_error"
	HaltExpired                 FlowHaltReason = "expired"
)

// ValidFlowHaltReason reports whether r is one of the canonical halt reasons.
func ValidFlowHaltReason(r FlowHaltReason) bool {
	switch r {
	case HaltFinalSubmit,
		HaltMissedFields,
		HaltFileMissing,
		HaltValidationError,
		HaltMFAOrCaptcha,
		HaltNoAdvanceButton,
		HaltAmbiguousAdvanceButtons,
		HaltStagnation,
		HaltMaxSteps,
		HaltOriginChanged,
		HaltUserStopped,
		HaltFillError,
		HaltExpired:
		return true
	default:
		return false
	}
}

// DOMBudget bounds composed-DOM traversal across open and closed Shadow DOM.
type DOMBudget struct {
	MaxDepth int `json:"max_depth"`
	MaxNodes int `json:"max_nodes"`
	MaxMs    int `json:"max_ms"`
}

// DefaultDOMBudget returns the canonical composed-DOM budget.
func DefaultDOMBudget() DOMBudget {
	return DOMBudget{
		MaxDepth: ComposedMaxDepth,
		MaxNodes: ComposedMaxNodes,
		MaxMs:    ComposedMaxMs,
	}
}

// Clamped returns a copy of b clamped to [1, canonical max] on every dimension.
func (b DOMBudget) Clamped() DOMBudget {
	out := b
	if out.MaxDepth <= 0 || out.MaxDepth > ComposedMaxDepth {
		out.MaxDepth = ComposedMaxDepth
	}
	if out.MaxNodes <= 0 || out.MaxNodes > ComposedMaxNodes {
		out.MaxNodes = ComposedMaxNodes
	}
	if out.MaxMs <= 0 || out.MaxMs > ComposedMaxMs {
		out.MaxMs = ComposedMaxMs
	}
	return out
}

// DOMSelector addresses a browser DOM element across frames and Shadow DOM roots.
type DOMSelector struct {
	CSSSelector string   `json:"css_selector,omitempty"`
	ShadowPath  []string `json:"shadow_path,omitempty"`
	FrameID     *int64   `json:"frame_id,omitempty"`
	FrameOrigin string   `json:"frame_origin,omitempty"`
	Role        string   `json:"role,omitempty"`
	Name        string   `json:"name,omitempty"`
	Identifier  string   `json:"identifier,omitempty"`
}

// Validate checks that the DOMSelector is non-empty and within traversal bounds.
func (s DOMSelector) Validate() error {
	if s.CSSSelector == "" && s.Name == "" && s.Identifier == "" && s.Role == "" {
		return errors.New("dom selector requires css_selector, role, name, or identifier")
	}
	if len(s.CSSSelector) > 1024 {
		return errors.New("css_selector exceeds maximum length")
	}
	if len(s.ShadowPath) > ComposedMaxDepth {
		return fmt.Errorf("shadow_path exceeds maximum depth %d", ComposedMaxDepth)
	}
	for _, host := range s.ShadowPath {
		if host == "" || len(host) > 512 {
			return errors.New("shadow_path entries must be non-empty and bounded")
		}
	}
	return nil
}

// DOMNode describes a queried browser DOM element.
type DOMNode struct {
	ID             string  `json:"id"`
	Tag            string  `json:"tag"`
	Role           string  `json:"role,omitempty"`
	Name           string  `json:"name,omitempty"`
	Value          *string `json:"value,omitempty"`
	ShadowDepth    int     `json:"shadow_depth"`
	InClosedShadow bool    `json:"in_closed_shadow,omitempty"`
	FrameID        int64   `json:"frame_id"`
	FrameOrigin    string  `json:"frame_origin,omitempty"`
	Editable       bool    `json:"editable"`
	Disabled       bool    `json:"disabled"`
}

// DOMQueryRequest queries matching elements within a bounded composed DOM walk.
type DOMQueryRequest struct {
	ExpectedOrigin string      `json:"expected_origin"`
	Selector       DOMSelector `json:"selector"`
	Budget         DOMBudget   `json:"budget"`
}

// DOMQueryResult is the response from a composed-DOM query.
type DOMQueryResult struct {
	Origin       string         `json:"origin"`
	URL          string         `json:"url"`
	Nodes        []DOMNode      `json:"nodes"`
	ScannedNodes int            `json:"scanned_nodes"`
	Truncated    bool           `json:"truncated"`
	HaltReason   FlowHaltReason `json:"halt_reason,omitempty"`
}

// DOMWriteRequest writes a value to a controlled or native DOM input.
type DOMWriteRequest struct {
	ExpectedOrigin string      `json:"expected_origin"`
	Selector       DOMSelector `json:"selector"`
	Value          string      `json:"value"`
	VerifyReadback bool        `json:"verify_readback"`
	Budget         DOMBudget   `json:"budget"`
}

// ReadbackCheck mirrors WriteCheck from vani/extension/src/readback.ts.
type ReadbackCheck struct {
	Label         string  `json:"label"`
	Held          bool    `json:"held"`
	ExpectedValue *string `json:"expected_value,omitempty"`
	ActualValue   *string `json:"actual_value,omitempty"`
	UserEdited    bool    `json:"user_edited,omitempty"`
}

// DOMWriteResult reports whether a write succeeded and held under readback.
type DOMWriteResult struct {
	Origin       string          `json:"origin"`
	URL          string          `json:"url"`
	Written      bool            `json:"written"`
	ReadbackHeld bool            `json:"readback_held"`
	Checks       []ReadbackCheck `json:"checks,omitempty"`
	HaltReason   FlowHaltReason  `json:"halt_reason,omitempty"`
}

// ReadbackResult reports aggregate controlled-input and file readback status.
type ReadbackResult struct {
	Origin     string          `json:"origin"`
	URL        string          `json:"url"`
	AllHeld    bool            `json:"all_held"`
	Checks     []ReadbackCheck `json:"checks"`
	HaltReason FlowHaltReason  `json:"halt_reason,omitempty"`
}

// FrameStepEvaluation mirrors FrameStepEvaluation from vani/extension/src/multistep.ts.
type FrameStepEvaluation struct {
	FrameID         int64  `json:"frame_id"`
	Origin          string `json:"origin,omitempty"`
	MissedCount     int    `json:"missed_count"`
	FileMissing     bool   `json:"file_missing"`
	ValidationError string `json:"validation_error,omitempty"`
	AuthGate        string `json:"auth_gate,omitempty"`
	HasFinalSubmit  bool   `json:"has_final_submit"`
	AdvanceCount    int    `json:"advance_count"`
	AdvanceLabel    string `json:"advance_label,omitempty"`
	StepSignature   string `json:"step_signature"`
	HasFields       bool   `json:"has_fields"`
}

// FlowStateSnapshot captures frame-aware multi-step flow state and halt status.
type FlowStateSnapshot struct {
	Transport  BrowserTransportKind  `json:"transport"`
	Origin     string                `json:"origin"`
	URL        string                `json:"url"`
	StepCount  int                   `json:"step_count"`
	MaxSteps   int                   `json:"max_steps"`
	Frames     []FrameStepEvaluation `json:"frames"`
	HaltReason FlowHaltReason        `json:"halt_reason,omitempty"`
	HaltDetail string                `json:"halt_detail,omitempty"`
}

// BrowserAdapter is the transport-agnostic browser DOM adapter contract
// implemented by both the Vani extension bridge and the CDP/WebDriver BiDi driver.
type BrowserAdapter interface {
	Transport() BrowserTransportKind
	CurrentOrigin(ctx context.Context) (string, error)
	CurrentURL(ctx context.Context) (string, error)
	QueryDOM(ctx context.Context, req DOMQueryRequest) (DOMQueryResult, error)
	WriteDOM(ctx context.Context, req DOMWriteRequest) (DOMWriteResult, error)
	VerifyReadback(ctx context.Context, expectedOrigin string) (ReadbackResult, error)
	EvaluateFlowState(ctx context.Context, expectedOrigin string) (FlowStateSnapshot, error)
	Close() error
}

// ValidateLoopbackEndpoint ensures a CDP or WebDriver BiDi debugging URL only
// targets the local loopback interface (localhost, 127.0.0.0/8, or ::1).
func ValidateLoopbackEndpoint(rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return errors.New("browser debug endpoint is empty")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid browser debug endpoint: %w", err)
	}
	switch u.Scheme {
	case "ws", "wss", "http", "https":
	default:
		return fmt.Errorf("unsupported browser debug endpoint scheme %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("browser debug endpoint must not contain userinfo")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("browser debug endpoint missing host")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("browser debug endpoint host %q is not a loopback address", host)
	}
	return nil
}
