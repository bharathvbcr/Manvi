// Package computer is the bounded client for the native desktop broker.
package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// brokerStderr is where a broker's stderr goes when a diagnostic sink has been
// registered. Nil means discarded, which is what it has always been.
var brokerStderr atomic.Pointer[io.Writer]

// SetStderrSink routes the stderr of every broker started after this call to w,
// and returns a function that undoes it. It is registered once by the process
// that owns the durable diagnostic log (manvi serve), so a broker started by any
// later caller is captured without that caller remembering to ask.
//
// The sink is a diagnostic file, not evidence. Broker stderr still never reaches
// a tool result, a transcript, the session log or a model: nothing here is read
// back into any of them, and the writer registered is the redacting, bounded,
// never-blocking durable log (durablelog.Logger.StderrWriter), whose records an
// agent only sees if the operator hands the file over. What this package keeps
// out of "evidence or model logs" stays out; it is not copied into them.
func SetStderrSink(w io.Writer) (restore func()) {
	if w == nil {
		brokerStderr.Store(nil)
		return func() {}
	}
	brokerStderr.Store(&w)
	return func() { brokerStderr.CompareAndSwap(&w, nil) }
}

const maxResponseBytes = 20 << 20
const maxRequestBytes = 256 << 10
const cancelTimeout = 2 * time.Second
const axSubQueueDepth = 2
const eventAXObservation = "ax_observation"

type Bounds struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

const (
	SurfaceOSWindow      = "os_window"
	SurfaceDOMFrame      = "dom_frame"
	SurfaceScriptContext = "script_context"
)

const (
	NodeHandleOSPath       = "os_path"
	NodeHandleDOMBackendID = "dom_backend_id"
	NodeHandleScriptKey    = "script_key"
)

type Window struct {
	PID             uint32  `json:"pid"`
	ID              uint64  `json:"window_id"`
	Title           string  `json:"title"`
	ProcessIdentity string  `json:"process_identity"`
	Bounds          Bounds  `json:"bounds"`
	Foreground      bool    `json:"foreground"`
	Scale           float64 `json:"scale"`
}

// Surface is a tagged execution surface supporting os_window, dom_frame, and
// script_context variants. All fields are exported so ownedCopy can deep-copy
// values without hidden references.
type Surface struct {
	Kind            string   `json:"kind"`
	PID             uint32   `json:"pid,omitempty"`
	WindowID        uint64   `json:"window_id,omitempty"`
	Title           string   `json:"title,omitempty"`
	ProcessIdentity string   `json:"process_identity,omitempty"`
	Bounds          *Bounds  `json:"bounds,omitempty"`
	Foreground      bool     `json:"foreground,omitempty"`
	Scale           *float64 `json:"scale,omitempty"`
	Origin          string   `json:"origin,omitempty"`
	FrameID         string   `json:"frame_id,omitempty"`
	URL             string   `json:"url,omitempty"`
	Runtime         string   `json:"runtime,omitempty"`
	ContextID       string   `json:"context_id,omitempty"`
}

func OSWindowSurface(w Window) Surface {
	b := w.Bounds
	scale := w.Scale
	return Surface{
		Kind:            SurfaceOSWindow,
		PID:             w.PID,
		WindowID:        w.ID,
		Title:           w.Title,
		ProcessIdentity: w.ProcessIdentity,
		Bounds:          &b,
		Foreground:      w.Foreground,
		Scale:           &scale,
	}
}

func DOMFrameSurface(origin, frameID, title string) Surface {
	return Surface{
		Kind:    SurfaceDOMFrame,
		Origin:  origin,
		FrameID: frameID,
		Title:   title,
	}
}

func ScriptContextSurface(runtime, contextID, title string) Surface {
	return Surface{
		Kind:      SurfaceScriptContext,
		Runtime:   runtime,
		ContextID: contextID,
		Title:     title,
	}
}

func (s Surface) Clone() Surface {
	out := s
	if s.Bounds != nil {
		b := *s.Bounds
		out.Bounds = &b
	}
	if s.Scale != nil {
		sc := *s.Scale
		out.Scale = &sc
	}
	return out
}

func (s Surface) OSWindow() (Window, bool) {
	if s.Kind != SurfaceOSWindow {
		return Window{}, false
	}
	var b Bounds
	if s.Bounds != nil {
		b = *s.Bounds
	}
	var scale float64
	if s.Scale != nil {
		scale = *s.Scale
	}
	return Window{
		PID:             s.PID,
		ID:              s.WindowID,
		Title:           s.Title,
		ProcessIdentity: s.ProcessIdentity,
		Bounds:          b,
		Foreground:      s.Foreground,
		Scale:           scale,
	}, true
}

func (s Surface) RequiresScreenshot() bool {
	return s.Kind == SurfaceOSWindow
}

func (s Surface) EffectiveBounds() (Bounds, bool) {
	if s.Bounds == nil {
		return Bounds{}, false
	}
	return *s.Bounds, true
}

func (s Surface) EffectiveScale() (float64, bool) {
	if s.Scale == nil {
		return 0, false
	}
	return *s.Scale, true
}

func (s Surface) ValidIdentity() bool {
	switch s.Kind {
	case SurfaceOSWindow:
		return s.PID != 0 && s.WindowID != 0
	case SurfaceDOMFrame:
		return s.Origin != "" && s.FrameID != ""
	case SurfaceScriptContext:
		return s.Runtime != "" && s.ContextID != ""
	default:
		return false
	}
}

func (s Surface) SameIdentity(other Surface) bool {
	if s.Kind != other.Kind {
		return false
	}
	switch s.Kind {
	case SurfaceOSWindow:
		if s.PID != other.PID || s.WindowID != other.WindowID {
			return false
		}
		if s.ProcessIdentity != "" && other.ProcessIdentity != "" && s.ProcessIdentity != other.ProcessIdentity {
			return false
		}
		return true
	case SurfaceDOMFrame:
		return s.Origin == other.Origin && s.FrameID == other.FrameID
	case SurfaceScriptContext:
		return s.Runtime == other.Runtime && s.ContextID == other.ContextID
	default:
		return false
	}
}

type surfaceIdentity struct {
	Kind            string `json:"kind"`
	PID             uint32 `json:"pid,omitempty"`
	WindowID        uint64 `json:"window_id,omitempty"`
	ProcessIdentity string `json:"process_identity,omitempty"`
	Origin          string `json:"origin,omitempty"`
	FrameID         string `json:"frame_id,omitempty"`
	Runtime         string `json:"runtime,omitempty"`
	ContextID       string `json:"context_id,omitempty"`
}

func (s Surface) identity() surfaceIdentity {
	switch s.Kind {
	case SurfaceOSWindow:
		return surfaceIdentity{
			Kind:            s.Kind,
			PID:             s.PID,
			WindowID:        s.WindowID,
			ProcessIdentity: s.ProcessIdentity,
		}
	case SurfaceDOMFrame:
		return surfaceIdentity{
			Kind:    s.Kind,
			Origin:  s.Origin,
			FrameID: s.FrameID,
		}
	case SurfaceScriptContext:
		return surfaceIdentity{
			Kind:      s.Kind,
			Runtime:   s.Runtime,
			ContextID: s.ContextID,
		}
	default:
		return surfaceIdentity{Kind: s.Kind}
	}
}

// NodeHandle is a tagged stable node identity supporting os_path,
// dom_backend_id, and script_key variants.
type NodeHandle struct {
	Kind      string   `json:"kind"`
	Path      []uint32 `json:"path,omitempty"`
	BackendID uint64   `json:"backend_id,omitempty"`
	Key       string   `json:"key,omitempty"`
}

func OSPathHandle(path ...uint32) NodeHandle {
	return NodeHandle{Kind: NodeHandleOSPath, Path: append([]uint32(nil), path...)}
}

func DOMBackendIDHandle(backendID uint64) NodeHandle {
	return NodeHandle{Kind: NodeHandleDOMBackendID, BackendID: backendID}
}

func ScriptKeyHandle(key string) NodeHandle {
	return NodeHandle{Kind: NodeHandleScriptKey, Key: key}
}

// osPath returns a copy of the accessibility tree path, or nil for a handle that
// is not one.
func (h NodeHandle) osPath() []uint32 {
	if h.Kind != NodeHandleOSPath {
		return nil
	}
	return append([]uint32(nil), h.Path...)
}

func (h NodeHandle) Clone() NodeHandle {
	out := h
	if h.Path != nil {
		out.Path = append([]uint32(nil), h.Path...)
	}
	return out
}

func (h NodeHandle) Equal(other NodeHandle) bool {
	if h.Kind != other.Kind {
		return false
	}
	switch h.Kind {
	case NodeHandleOSPath:
		return slices.Equal(h.Path, other.Path)
	case NodeHandleDOMBackendID:
		return h.BackendID == other.BackendID
	case NodeHandleScriptKey:
		return h.Key == other.Key
	case "":
		return slices.Equal(h.Path, other.Path) && h.BackendID == other.BackendID && h.Key == other.Key
	default:
		return false
	}
}

// ocrTextSource is Node.Source for text the broker recognized in pixels.
const ocrTextSource = "ocr_text"

type Node struct {
	ID         string     `json:"id"`
	Role       string     `json:"role"`
	Name       string     `json:"name"`
	Value      *string    `json:"value,omitempty"`
	Identifier *string    `json:"identifier,omitempty"`
	Parent     *string    `json:"parent,omitempty"`
	Bounds     *Bounds    `json:"bounds,omitempty"`
	Enabled    bool       `json:"enabled"`
	Editable   bool       `json:"editable"`
	Actions    []string   `json:"actions"`
	Handle     NodeHandle `json:"handle"`
	// ToggleState is "on", "off" or "mixed" for a control that has such a state.
	ToggleState *string `json:"toggle_state,omitempty"`
	Focused     bool    `json:"focused,omitempty"`
	// Secure marks what the platform calls a password field.
	Secure bool `json:"secure,omitempty"`
	// Source is ocrTextSource for text recognized in the pixels of a window whose
	// accessibility tree says little, and empty for an accessibility element.
	Source string `json:"source,omitempty"`
}

// UnmarshalJSON also reads what other brokers call the same things: "password"
// for secure, and "native_path" for the handle of an accessibility element.
func (n *Node) UnmarshalJSON(raw []byte) error {
	type plain Node
	in := struct {
		*plain
		Password   bool      `json:"password"`
		NativePath *[]uint32 `json:"native_path"`
	}{plain: (*plain)(n)}
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	n.Secure = n.Secure || in.Password
	if n.Handle.Kind == "" && in.NativePath != nil {
		n.Handle = OSPathHandle(*in.NativePath...)
	}
	return nil
}

// ObservationMode selects how the native broker captures the attached window.
// Bracketed captures a settled tree, screenshot pixels, and a second tree walk;
// Semantic performs one window identity check and one accessibility tree walk
// with no screenshot or settle pause.
type ObservationMode string

const (
	ObservationModeBracketed ObservationMode = "bracketed"
	ObservationModeSemantic  ObservationMode = "semantic"
)

type Screenshot struct {
	MIMEType  string     `json:"mime_type"`
	Base64    string     `json:"base64"`
	Width     uint32     `json:"width"`
	Height    uint32     `json:"height"`
	DeltaRect *[4]uint32 `json:"delta_rect,omitempty"`
}
type ObservationTimings struct {
	WorkerSpawnMillis       *uint64 `json:"worker_spawn_ms,omitempty"`
	TreeWalk1Millis         *uint64 `json:"tree_walk_1_ms,omitempty"`
	SettlePauseMillis       *uint64 `json:"settle_pause_ms,omitempty"`
	ScreenshotCaptureMillis *uint64 `json:"screenshot_capture_ms,omitempty"`
	TreeWalk2Millis         *uint64 `json:"tree_walk_2_ms,omitempty"`
	SanitizeFrameMillis     *uint64 `json:"sanitize_frame_ms,omitempty"`
	ResolveMillis           *uint64 `json:"resolve_ms,omitempty"`
}

func cloneUint64Ptr(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func (t *ObservationTimings) Clone() *ObservationTimings {
	if t == nil {
		return nil
	}
	return &ObservationTimings{
		WorkerSpawnMillis:       cloneUint64Ptr(t.WorkerSpawnMillis),
		TreeWalk1Millis:         cloneUint64Ptr(t.TreeWalk1Millis),
		SettlePauseMillis:       cloneUint64Ptr(t.SettlePauseMillis),
		ScreenshotCaptureMillis: cloneUint64Ptr(t.ScreenshotCaptureMillis),
		TreeWalk2Millis:         cloneUint64Ptr(t.TreeWalk2Millis),
		SanitizeFrameMillis:     cloneUint64Ptr(t.SanitizeFrameMillis),
		ResolveMillis:           cloneUint64Ptr(t.ResolveMillis),
	}
}

type Observation struct {
	ID               string  `json:"observation_id"`
	Epoch            uint64  `json:"epoch"`
	CapturedAtMillis uint64  `json:"captured_at_ms"`
	TreeAtMillis     uint64  `json:"tree_at_ms"`
	Surface          Surface `json:"surface"`
	Nodes            []Node  `json:"nodes"`
	// Screenshot is nil when nothing was captured: a semantic observation, or a
	// surface that has no pixels.
	Screenshot *Screenshot     `json:"screenshot,omitempty"`
	Mode       ObservationMode `json:"mode,omitempty"`
	Complete   bool            `json:"complete"`
	// PointerMotion records that a person moved the pointer between admission
	// and this observation. Hardware input that could change application state
	// is refused instead of recorded, so this never means an action was let
	// through unchecked. Always false on platforms without an admission guard.
	// On X11 a click or scroll that was already over looks the same as motion.
	PointerMotion    bool      `json:"pointer_motion,omitempty"`
	TruncatedReason  string    `json:"truncated_reason,omitempty"`
	ChangedRect      *[]uint32 `json:"changed_rect,omitempty"`
	VerifiedAtMillis uint64    `json:"verified_t,omitempty"`
	Heartbeat        bool      `json:"heartbeat,omitempty"`
	// Unchanged means the accessibility tree and window equal those of
	// DeltaFromObservationID, so the pixels and CapturedAtMillis are still its.
	Unchanged              bool   `json:"unchanged,omitempty"`
	DeltaFromObservationID string `json:"delta_from_observation_id,omitempty"`
	// OCRError is why recognizing text in a sparse window added nothing.
	OCRError string `json:"ocr_error,omitempty"`
	// Timings is how long the phases took. A phase that did not run is nil.
	Timings *ObservationTimings `json:"timings,omitempty"`
	// Transport is what a BrowserAdapter read the page through; the page itself is
	// the Surface.
	Transport BrowserTransportKind `json:"transport,omitempty"`
}
type Selector struct {
	Visual       *workflow.VisualAnchor    `json:"visual,omitempty"`
	Role         string                    `json:"role,omitempty"`
	Name         string                    `json:"name,omitempty"`
	Identifier   string                    `json:"identifier,omitempty"`
	AncestorName string                    `json:"ancestor_name,omitempty"`
	NativePath   []uint32                  `json:"native_path,omitempty"`
	Backend      *workflow.BackendSelector `json:"backend,omitempty"`
}

type NetworkEgressRule struct {
	Host   string `json:"host"`
	Port   uint16 `json:"port,omitempty"`
	Scheme string `json:"scheme,omitempty"`
}

// SandboxManifest is what script actions of a session may reach. The broker
// refuses one it cannot enforce, such as a network allowlist.
type SandboxManifest struct {
	ReadPaths       []string            `json:"read_paths,omitempty"`
	WritePaths      []string            `json:"write_paths,omitempty"`
	AllowedBinaries []string            `json:"allowed_binaries,omitempty"`
	NetworkMode     string              `json:"network_mode,omitempty"`
	NetworkEgress   []NetworkEgressRule `json:"network_egress,omitempty"`
	DeniedPaths     []string            `json:"denied_paths,omitempty"`
	MaxTimeoutMS    uint64              `json:"max_timeout_ms,omitempty"`
	MaxOutputBytes  int                 `json:"max_output_bytes,omitempty"`
}

type SandboxViolation struct {
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Message string `json:"message"`
}

// ScriptExecutionResult is what a script action left behind.
type ScriptExecutionResult struct {
	ExitCode        int                `json:"exit_code"`
	StdoutSHA256    string             `json:"stdout_sha256"`
	StdoutBytes     int                `json:"stdout_bytes"`
	StdoutTruncated bool               `json:"stdout_truncated"`
	StdoutPreview   string             `json:"stdout_preview,omitempty"`
	StderrSHA256    string             `json:"stderr_sha256"`
	StderrBytes     int                `json:"stderr_bytes"`
	StderrTruncated bool               `json:"stderr_truncated"`
	StderrPreview   string             `json:"stderr_preview,omitempty"`
	TimedOut        bool               `json:"timed_out"`
	DurationMS      uint64             `json:"duration_ms"`
	SandboxBackend  string             `json:"sandbox_backend"`
	Violations      []SandboxViolation `json:"violations,omitempty"`
}

type Session struct {
	ID      string  `json:"session_id"`
	RunID   string  `json:"run_id"`
	Epoch   uint64  `json:"epoch"`
	Surface Surface `json:"surface,omitzero"`
	Window  Window  `json:"window,omitzero"`
	// ScreenDelta records that this broker negotiated screen.delta at attach.
	ScreenDelta bool `json:"-"`
	// Mode is the execution mode the broker enforces for this session. Empty on
	// a hand-built session means the mode was never confirmed by a broker.
	Mode SessionMode `json:"mode,omitempty"`
}

// EffectiveSurface returns the session's tagged Surface, synthesizing an
// os_window surface from legacy Session.Window when Surface is unset.
func (s Session) EffectiveSurface() Surface {
	if s.Surface.Kind != "" {
		return s.Surface
	}
	if s.Window.PID != 0 || s.Window.ID != 0 || s.Window.Title != "" || s.Window.ProcessIdentity != "" {
		return OSWindowSurface(s.Window)
	}
	return Surface{}
}

// HasCapability reports whether the broker negotiated capability cap for s.
func (s Session) HasCapability(cap string) bool {
	return cap == CapabilityScreenDelta && s.ScreenDelta
}

type Action struct {
	ActionID      string   `json:"action_id"`
	ObservationID string   `json:"observation_id"`
	TargetID      string   `json:"target_id"`
	Kind          string   `json:"kind"`
	Text          *string  `json:"text,omitempty"`
	X             *float64 `json:"x,omitempty"`
	Y             *float64 `json:"y,omitempty"`
	ScrollY       *int32   `json:"scroll_y,omitempty"`
	Modifiers     []string `json:"modifiers,omitempty"`
	Key           string   `json:"key,omitempty"`
	Argv          []string `json:"argv,omitempty"`
	Script        *string  `json:"script,omitempty"`
	Interpreter   *string  `json:"interpreter,omitempty"`
	WorkingDir    *string  `json:"working_dir,omitempty"`
	TimeoutMS     *uint64  `json:"timeout_ms,omitempty"`
	Origin        *string  `json:"origin,omitempty"`
	Effect        string   `json:"effect"`
	ApprovalID    string   `json:"approval_id,omitempty"`
	RecoveryScope string   `json:"recovery_scope,omitempty"`
	// Sensitive hints to the native broker that this action targets a
	// PrivacyPolicy-protected control and readback must never return raw values.
	Sensitive bool `json:"sensitive,omitempty"`
}
type ReceiptTimings struct {
	WorkerSpawnMillis *uint64 `json:"worker_spawn_ms,omitempty"`
	DispatchMillis    *uint64 `json:"dispatch_ms,omitempty"`
}

func (t *ReceiptTimings) Clone() *ReceiptTimings {
	if t == nil {
		return nil
	}
	return &ReceiptTimings{
		WorkerSpawnMillis: cloneUint64Ptr(t.WorkerSpawnMillis),
		DispatchMillis:    cloneUint64Ptr(t.DispatchMillis),
	}
}

// ActionReadback is what the accessibility tree showed right after the action,
// read for at most 800 ms and without an image. The values of a password field
// or of a sensitive action are absent and TargetSecure is set. Changed is about
// the whole window; Receipt.Verified is about the target.
type ActionReadback struct {
	Observed            bool    `json:"observed"`
	Changed             bool    `json:"changed"`
	WaitedMillis        uint64  `json:"waited_ms,omitempty"`
	TargetPresent       bool    `json:"target_present,omitempty"`
	TargetRole          string  `json:"target_role,omitempty"`
	TargetName          string  `json:"target_name,omitempty"`
	TargetValue         *string `json:"target_value,omitempty"`
	PreviousValue       *string `json:"previous_value,omitempty"`
	ToggleState         *string `json:"toggle_state,omitempty"`
	PreviousToggleState *string `json:"previous_toggle_state,omitempty"`
	Focused             bool    `json:"focused,omitempty"`
	TargetSecure        bool    `json:"target_secure,omitempty"`
	ValueSkippedReason  string  `json:"value_skipped_reason,omitempty"`
	ActiveMenuLayer     bool    `json:"active_menu_layer,omitempty"`
	WindowTitle         string  `json:"window_title,omitempty"`
	StateDiff           string  `json:"state_diff,omitempty"`
}

type Receipt struct {
	ActionID           string `json:"action_id"`
	Delivery           string `json:"delivery"`
	DispatchedAtMillis uint64 `json:"dispatched_at_ms"`
	Verified           bool   `json:"verified"`
	// PointerMotion mirrors Observation.PointerMotion for the dispatch itself.
	// Coordinate-addressed input refuses all motion, so only element-addressed
	// AX actions can ever report it.
	PointerMotion bool                   `json:"pointer_motion,omitempty"`
	ScriptResult  *ScriptExecutionResult `json:"script_result,omitempty"`
	Timings       *ReceiptTimings        `json:"timings,omitempty"`
	Readback      *ActionReadback        `json:"readback,omitempty"`
}
type BrokerError struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Delivery string `json:"delivery"`
}

func (e *BrokerError) Error() string { return e.Code + ": " + e.Message }

// transientObservationCodes are capture failures that say the surface was still
// settling, not that the flow is wrong: nothing was dispatched and observing
// again is a legitimate response. They are listed once here because both the
// execution loop and one-shot diagnostics have to agree on what is worth
// retrying — a diagnostic that gives up where replay would retry reports a
// problem that does not exist.
var transientObservationCodes = map[string]struct{}{
	"observation_inconsistent": {},
	"window_changed":           {},
	"state_changed":            {},
	"window_ambiguous":         {},
	"window_occluded":          {},
}

// TransientObservation reports whether err is an undelivered capture failure
// that a bounded re-observation may resolve.
func TransientObservation(err error) (*BrokerError, bool) {
	var e *BrokerError
	if !errors.As(err, &e) || e.Delivery != "not_sent" {
		return nil, false
	}
	if _, ok := transientObservationCodes[e.Code]; !ok {
		return nil, false
	}
	return e, true
}

type request struct {
	ID        string          `json:"id"`
	Op        string          `json:"op"`
	SessionID string          `json:"session_id,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	Epoch     uint64          `json:"epoch,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}
type response struct {
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *BrokerError    `json:"error"`
}
type brokerFrame struct {
	ID          string          `json:"id"`
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Error       *BrokerError    `json:"error"`
	Event       string          `json:"event"`
	SessionID   string          `json:"session_id"`
	Epoch       uint64          `json:"epoch"`
	Observation json.RawMessage `json:"observation"`
}
type axSubscription struct {
	sessionID string
	ch        chan Observation
	closed    bool
}
type pendingResult struct {
	response response
	err      error
}
type Client struct {
	cmd              *exec.Cmd
	in               io.WriteCloser
	write            chan struct{}
	stopOnce         sync.Once
	stopErr          error
	mu               sync.Mutex
	pending          map[string]chan pendingResult
	sessions         map[string]Session
	activeSessionID  string
	axSubs           map[string]*axSubscription
	closed           bool
	terminal         error
	next             atomic.Uint64
	done             chan struct{}
	waitErr          error
	deltaMu          sync.Mutex
	deltaSessions    map[string]*sessionDeltaState
	legacyActionWire atomic.Bool
	supportsReadback atomic.Bool
}

func Start(ctx context.Context, binary string) (*Client, error) {
	if binary == "" {
		return nil, errors.New("native broker binary required")
	}
	cmd := exec.CommandContext(ctx, binary, "serve")
	// The broker starts helpers of its own, and they inherit this.
	cmd.Env = childenv.Inherit()
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	// Child stderr is deliberately not forwarded to evidence or model logs. It
	// goes to the diagnostic sink when one is registered (see SetStderrSink),
	// and is otherwise discarded.
	cmd.Stderr = io.Discard
	if w := brokerStderr.Load(); w != nil {
		cmd.Stderr = *w
	}
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		return nil, err
	}
	c := &Client{
		cmd:      cmd,
		in:       in,
		write:    make(chan struct{}, 1),
		pending:  map[string]chan pendingResult{},
		sessions: map[string]Session{},
		axSubs:   map[string]*axSubscription{},
		done:     make(chan struct{}),
	}
	go c.read(out)
	return c, nil
}
func (c *Client) read(r io.Reader) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), maxResponseBytes)
	var terminal error
	for s.Scan() {
		var frame brokerFrame
		if err := json.Unmarshal(s.Bytes(), &frame); err != nil {
			terminal = fmt.Errorf("invalid broker response: %w", err)
			break
		}
		if frame.Event != "" {
			if frame.Event == eventAXObservation {
				c.deliverAXObservation(frame.SessionID, frame.Epoch, frame.Observation)
			}
			continue
		}
		reply := response{
			ID:     frame.ID,
			OK:     frame.OK,
			Result: frame.Result,
			Error:  frame.Error,
		}
		c.mu.Lock()
		ch := c.pending[reply.ID]
		delete(c.pending, reply.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- pendingResult{response: reply}
		}
	}
	if terminal == nil {
		terminal = s.Err()
	}
	if terminal == nil {
		terminal = io.EOF
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.terminal = terminal
	}
	pending := c.pending
	c.pending = map[string]chan pendingResult{}
	c.closeAllAXSubsLocked()
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- pendingResult{err: terminal}
	}
	if c.cmd.Process != nil && !errors.Is(terminal, io.EOF) {
		proc.KillGroup(c.cmd.Process.Pid)
		_ = c.cmd.Process.Kill()
	}
	err := c.cmd.Wait()
	c.mu.Lock()
	c.waitErr = err
	c.mu.Unlock()
	close(c.done)
}

func (c *Client) closeAllAXSubsLocked() {
	for id, sub := range c.axSubs {
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		delete(c.axSubs, id)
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

// stop breaks a blocked pipe write without waiting for its serialization lock.
// Any partially sent request is uncertain; the process is retired, never reused.
func (c *Client) stop(cause error) error {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.terminal = cause
		pending := c.pending
		c.pending = map[string]chan pendingResult{}
		c.closeAllAXSubsLocked()
		c.mu.Unlock()
		for _, ch := range pending {
			ch <- pendingResult{err: cause}
		}
		var killErr error
		if c.cmd != nil && c.cmd.Process != nil {
			proc.KillGroup(c.cmd.Process.Pid)
			killErr = c.cmd.Process.Kill()
			if errors.Is(killErr, os.ErrProcessDone) {
				killErr = nil
			}
		}
		closeErr := c.in.Close()
		if errors.Is(closeErr, os.ErrClosed) {
			closeErr = nil
		}
		c.stopErr = errors.Join(killErr, closeErr)
	})
	return c.stopErr
}
func (c *Client) Close() error {
	err := c.stop(io.EOF)
	<-c.done
	return err
}

// Call sends one request and waits for its reply. A cancellation before the
// request is written leaves the client usable. Once any of it may have reached
// the broker, a cancel retires the broker, and every later call fails with that
// cause, unless the op is in readOnlyOps and the request was written whole: a
// slow observe then costs one call, not the run (after sending a bounded cancel
// for read-only worker ops, or retiring the broker if that cancel fails).
func (c *Client) Call(ctx context.Context, op string, session *Session, payload json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := fmt.Sprintf("request-%d", c.next.Add(1))
	return c.call(ctx, id, op, session, payload)
}

func (c *Client) call(ctx context.Context, id, op string, session *Session, payload json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req := request{ID: id, Op: op, Payload: payload}
	if len(payload) == 0 {
		req.Payload = json.RawMessage(`{}`)
	}
	if session != nil {
		req.SessionID = session.ID
		req.RunID = session.RunID
		req.Epoch = session.Epoch
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRequestBytes {
		return nil, errors.New("native request exceeds 256 KiB")
	}
	ch := make(chan pendingResult, 1)
	c.mu.Lock()
	if c.closed {
		err := c.terminal
		c.mu.Unlock()
		return nil, err
	}
	if len(c.pending) >= 64 {
		c.mu.Unlock()
		return nil, errors.New("native request queue full")
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.write <- struct{}{}:
	}
	written := make(chan error, 1)
	go func() {
		defer func() { <-c.write }()
		if err := ctx.Err(); err != nil {
			written <- err
			return
		}
		packet := append(raw, '\n')
		n, err := c.in.Write(packet)
		if err == nil && n != len(packet) {
			err = io.ErrShortWrite
		}
		written <- err
	}()
	var writeErr error
	select {
	case writeErr = <-written:
	case <-ctx.Done():
		// A write that finished as the context ended is a finished write: the
		// reply wait below decides what a cancel costs. One still in flight may
		// have sent part of the request, so the broker is retired.
		select {
		case writeErr = <-written:
		default:
			return nil, errors.Join(ctx.Err(), c.stop(ctx.Err()))
		}
	}
	if writeErr != nil {
		return nil, errors.Join(writeErr, c.stop(writeErr))
	}
	return c.awaitReply(ctx, id, op, session, ch)
}

// awaitReply waits for the reply to a request that has been written whole.
func (c *Client) awaitReply(ctx context.Context, id, op string, session *Session, ch <-chan pendingResult) (json.RawMessage, error) {
	select {
	case result := <-ch:
		return result.unwrap()
	case <-ctx.Done():
	}
	// select picks at random when both are ready, so a reply that has already
	// arrived is taken before the cancellation is acted on: the call did complete,
	// and the caller needs its receipt.
	select {
	case result := <-ch:
		return result.unwrap()
	default:
	}
	if readOnlyOps[op] {
		if cancellableReadOnlyOps[op] {
			// Drop the abandoned request's pending slot before issuing cancel so a
			// late or cancelled reply is discarded and the queue cannot deadlock at
			// capacity. If cancel itself fails or times out, fail closed and retire
			// the broker.
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			if err := c.cancelReadOnly(ctx, id, session); err != nil {
				return nil, errors.Join(ctx.Err(), c.stop(err))
			}
		}
		return nil, ctx.Err()
	}
	// The broker has the request and may act on it: a click, a keystroke or a
	// typed secret. Dropping the pending entry would only stop listening, so the
	// broker is retired exactly as in the write window. That also closes the
	// client, so a late reply can never be matched to a newer call.
	return nil, errors.Join(ctx.Err(), c.stop(ctx.Err()))
}

func (c *Client) cancelReadOnly(ctx context.Context, targetID string, session *Session) error {
	cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
	defer stop()
	payload, err := json.Marshal(struct {
		RequestID string `json:"request_id"`
	}{RequestID: targetID})
	if err != nil {
		return err
	}
	_, err = c.call(cancelCtx, "cancel-"+targetID, "cancel", session, payload)
	return err
}

// readOnlyOps are the operations whose cancellation after the request was
// written needs no retirement of the broker: they only read, or only make the
// broker safer. Anything not listed is treated as able to act, so a new
// operation fails closed.
//
//	probe, observe, resolve, resolve_target  read the desktop or the broker's state;
//	                                         cancelling them sends a bounded cancel
//	                                         request so orphaned helpers stop immediately.
//	overlay                                  draws or clears a click-through guide layer;
//	                                         a late one posts no input.
//	pause                                    fences actions; a late pause leaves later
//	                                         actions refused on a stale epoch, never performed.
//	detach                                   ends the session; a late detach performs no input.
//
// Retired on cancel: act and human_act (input), approve (grants authority to
// act), attach (it may focus the window, and an uncertain attachment must not be
// reused, see AttachFocusedReady), focus (it moves keyboard focus, which decides
// where a following keystroke lands) and resume (it lifts the fence a pause or a
// person put up).
var readOnlyOps = map[string]bool{
	"probe":          true,
	"observe":        true,
	"resolve":        true,
	"resolve_target": true,
	"overlay":        true,
	"pause":          true,
	"detach":         true,
	"subscribe_ax":   true,
	"unsubscribe_ax": true,
}

// cancellableReadOnlyOps are read-only operations that may have an in-flight
// broker helper process and therefore send a bounded cancel request on
// post-write cancellation.
var cancellableReadOnlyOps = map[string]bool{
	"probe":          true,
	"observe":        true,
	"resolve":        true,
	"resolve_target": true,
}

// unwrap turns a broker reply into Call's results, refusing replies that
// contradict themselves.
func (r pendingResult) unwrap() (json.RawMessage, error) {
	if r.err != nil {
		return nil, r.err
	}
	if !r.response.OK {
		if len(r.response.Result) != 0 && string(r.response.Result) != "null" {
			return nil, errors.New("inconsistent broker failure response")
		}
		if r.response.Error == nil {
			return nil, errors.New("broker rejected request without structured reason")
		}
		return nil, r.response.Error
	}
	if r.response.Error != nil || len(r.response.Result) == 0 {
		return nil, errors.New("inconsistent broker success response")
	}
	return r.response.Result, nil
}

func (c *Client) Probe(ctx context.Context) (json.RawMessage, error) {
	raw, err := c.Call(ctx, "probe", nil, nil)
	if err == nil {
		var caps struct {
			ActionReadback      bool `json:"action_readback"`
			SensitiveActionHint bool `json:"sensitive_action_hint"`
		}
		if json.Unmarshal(raw, &caps) == nil {
			c.supportsReadback.Store(caps.ActionReadback)
			c.legacyActionWire.Store(!caps.SensitiveActionHint)
		}
	}
	return raw, err
}

// SupportsReadback reports whether the probed broker advertised native
// post-action accessibility readback.
func (c *Client) SupportsReadback() bool {
	return c.supportsReadback.Load()
}

// HasPreEncodePasswordMasking reports whether a broker probe payload explicitly
// advertises pre-encode password-manager pixel masking.
func HasPreEncodePasswordMasking(probe json.RawMessage) bool {
	var parsed struct {
		ScreenCapture struct {
			PreEncodePasswordMasking bool `json:"pre_encode_password_masking"`
		} `json:"screen_capture"`
	}
	if err := json.Unmarshal(probe, &parsed); err != nil {
		return false
	}
	return parsed.ScreenCapture.PreEncodePasswordMasking
}
func (c *Client) Attach(ctx context.Context, runID string, pid uint32, readOnly []Selector) (Session, error) {
	return c.attach(ctx, runID, pid, readOnly, ModeDrive, false, nil)
}

// AttachWithSandbox attaches to a target process with an OS sandbox manifest,
// which is what lets the session run script actions.
func (c *Client) AttachWithSandbox(ctx context.Context, runID string, pid uint32, readOnly []Selector, sandbox *SandboxManifest) (Session, error) {
	return c.attach(ctx, runID, pid, readOnly, ModeDrive, false, sandbox)
}

// AttachFocused explicitly authorizes focusing the selected application's window
// before attachment. This avoids capturing an unfocused Stage Manager thumbnail.
func (c *Client) AttachFocused(ctx context.Context, runID string, pid uint32, readOnly []Selector) (Session, error) {
	return c.attach(ctx, runID, pid, readOnly, ModeDrive, true, nil)
}

// AttachFocusedWithSandbox focuses the selected window and attaches an OS
// sandbox manifest compiled from the reviewed policy.
func (c *Client) AttachFocusedWithSandbox(ctx context.Context, runID string, pid uint32, readOnly []Selector, sandbox *SandboxManifest) (Session, error) {
	return c.attach(ctx, runID, pid, readOnly, ModeDrive, true, sandbox)
}

// AttachWithMode attaches to the target PID with an explicit SessionMode.
// Non-drive modes never activate the target window and reject focus=true.
func (c *Client) AttachWithMode(ctx context.Context, runID string, pid uint32, readOnly []Selector, mode SessionMode, focus bool) (Session, error) {
	return c.attach(ctx, runID, pid, readOnly, mode, focus, nil)
}

// AttachGuide attaches in strict non-mutating guide mode without stealing focus.
// The broker refuses all mutating operations (act, human_act, approve, focus)
// on a guide session and permits only observation and visual overlays.
func (c *Client) AttachGuide(ctx context.Context, runID string, pid uint32, readOnly []Selector) (Session, error) {
	return c.attach(ctx, runID, pid, readOnly, ModeGuide, false, nil)
}

func (c *Client) attach(ctx context.Context, runID string, pid uint32, readOnly []Selector, mode SessionMode, focus bool, sandbox *SandboxManifest) (Session, error) {
	if runID == "" || pid == 0 {
		return Session{}, errors.New("run identity and target PID required")
	}
	normalized, err := NormalizeSessionMode(mode)
	if err != nil {
		return Session{}, err
	}
	if normalized != ModeDrive && focus {
		return Session{}, fmt.Errorf("focus on attach is not permitted in %s mode", normalized)
	}
	if readOnly == nil {
		readOnly = []Selector{}
	}
	// Drive is every broker's default, so it is left off the wire. Any other mode
	// is always sent: a broker that predates modes rejects the unknown field, and
	// that refusal is returned rather than retried as a drive session.
	var wireMode SessionMode
	if normalized != ModeDrive {
		wireMode = normalized
	}
	payload, err := json.Marshal(struct {
		PID          uint32           `json:"pid"`
		ReadOnly     []Selector       `json:"read_only_targets"`
		Focus        bool             `json:"focus"`
		Mode         SessionMode      `json:"mode,omitempty"`
		Capabilities []string         `json:"capabilities,omitempty"`
		Sandbox      *SandboxManifest `json:"sandbox,omitempty"`
	}{pid, readOnly, focus, wireMode, []string{CapabilityScreenDelta}, sandbox})
	if err != nil {
		return Session{}, err
	}
	s := Session{RunID: runID}
	raw, err := c.Call(ctx, "attach", &s, payload)
	if err != nil && sandbox == nil && isUnknownCapabilitiesField(err) {
		legacyPayload, merr := json.Marshal(struct {
			PID      uint32      `json:"pid"`
			ReadOnly []Selector  `json:"read_only_targets"`
			Focus    bool        `json:"focus"`
			Mode     SessionMode `json:"mode,omitempty"`
		}{pid, readOnly, focus, wireMode})
		if merr != nil {
			return Session{}, merr
		}
		raw, err = c.Call(ctx, "attach", &s, legacyPayload)
	}
	if err != nil {
		return s, err
	}
	var reply struct {
		ID           string      `json:"session_id"`
		Epoch        uint64      `json:"epoch"`
		Surface      Surface     `json:"surface"`
		Window       Window      `json:"window"`
		Mode         SessionMode `json:"mode"`
		Capabilities []string    `json:"capabilities,omitempty"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return s, err
	}
	s.ID = reply.ID
	s.Epoch = reply.Epoch
	s.Surface = reply.Surface
	s.Window = reply.Window
	s.RunID = runID
	if s.Surface.Kind == "" && (s.Window.PID != 0 || s.Window.ID != 0) {
		s.Surface = OSWindowSurface(s.Window)
	}
	if w, ok := s.Surface.OSWindow(); ok && s.Window.PID == 0 {
		s.Window = w
	}
	for _, capName := range reply.Capabilities {
		if capName == CapabilityScreenDelta {
			s.ScreenDelta = true
			break
		}
	}
	// A reply that names no mode comes from a drive session, which would perform
	// what this one asked only to rehearse or point at.
	if s.Mode, err = NormalizeSessionMode(reply.Mode); err != nil || s.Mode != normalized {
		return s, fmt.Errorf("broker attached in %q mode, want %q", reply.Mode, normalized)
	}
	if s.ID == "" || s.Epoch == 0 || s.Window.PID != pid {
		return s, errors.New("invalid native attachment identity")
	}
	c.trackSession(s)
	return s, nil
}

func (c *Client) Focus(ctx context.Context, s Session) (Session, error) {
	raw, err := c.Call(ctx, "focus", &s, nil)
	if err != nil {
		return s, err
	}
	var reply struct {
		Surface Surface `json:"surface"`
		Window  Window  `json:"window"`
		Epoch   uint64  `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return s, err
	}
	replySurface := reply.Surface
	if replySurface.Kind == "" && (reply.Window.PID != 0 || reply.Window.ID != 0) {
		replySurface = OSWindowSurface(reply.Window)
	}
	expected := s.EffectiveSurface()
	if reply.Epoch != s.Epoch || !replySurface.ValidIdentity() || !expected.SameIdentity(replySurface) {
		return s, errors.New("focus changed attached session identity")
	}
	c.resetDeltaBaseline(s.ID)
	if expected.Kind == SurfaceOSWindow && replySurface.ProcessIdentity != expected.ProcessIdentity {
		return s, errors.New("focus changed attached session identity")
	}
	s.Surface = replySurface
	if w, ok := replySurface.OSWindow(); ok {
		s.Window = w
	}
	c.trackSession(s)
	return s, nil
}
func (c *Client) Observe(ctx context.Context, s Session) (Observation, error) {
	return c.ObserveMode(ctx, s, ObservationModeBracketed)
}

// ObserveMode requests an observation in the explicit capture mode ("bracketed"
// or "semantic"). Empty mode defaults to bracketed. A bracketed request never
// accepts a semantic response.
func (c *Client) ObserveMode(ctx context.Context, s Session, mode ObservationMode) (Observation, error) {
	var o Observation
	if mode == "" {
		mode = ObservationModeBracketed
	}
	var payload json.RawMessage
	var err error
	switch mode {
	case ObservationModeBracketed:
		// The mode is not named, so that brokers from before modes existed still
		// accept the request.
		payload, err = c.observePayload(s)
	case ObservationModeSemantic:
		payload, err = json.Marshal(struct {
			Mode ObservationMode `json:"mode"`
		}{Mode: ObservationModeSemantic})
	default:
		return o, fmt.Errorf("invalid observation mode %q", mode)
	}
	if err != nil {
		return o, err
	}
	raw, err := c.Call(ctx, "observe", &s, payload)
	if err != nil {
		return o, err
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return o, err
	}
	if err := adoptLegacyWindow(raw, &o); err != nil {
		return Observation{}, err
	}
	expected := s.EffectiveSurface()
	if o.ID == "" || o.Epoch != s.Epoch || !o.Surface.ValidIdentity() || !expected.SameIdentity(o.Surface) {
		return o, errors.New("native observation scope changed")
	}
	if expected.Kind == SurfaceOSWindow && o.Surface.ProcessIdentity != expected.ProcessIdentity {
		return o, errors.New("native observation scope changed")
	}
	if o.Mode == ObservationModeSemantic {
		if mode == ObservationModeBracketed {
			return Observation{}, errors.New("broker returned semantic observation for bracketed request")
		}
		// It has no pixels, so the frame this client holds stays the baseline.
		return o, nil
	}
	if err := c.reconstructObservation(s, &o); err != nil {
		return Observation{}, err
	}
	return o, nil
}

// adoptLegacyWindow fills in the tagged surface of an observation from a broker
// that predates it and sends the window as `window`.
func adoptLegacyWindow(raw json.RawMessage, o *Observation) error {
	if o.Surface.Kind != "" {
		return nil
	}
	var legacy struct {
		Window Window `json:"window"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return err
	}
	if legacy.Window.PID != 0 {
		o.Surface = OSWindowSurface(legacy.Window)
	}
	return nil
}

func (c *Client) Resolve(ctx context.Context, s Session, observationID string, selector Selector) (Node, error) {
	var reply struct {
		TargetID string `json:"target_id"`
		Node     Node   `json:"node"`
	}
	p, err := json.Marshal(struct {
		ObservationID string   `json:"observation_id"`
		Selector      Selector `json:"selector"`
	}{observationID, selector})
	if err != nil {
		return Node{}, err
	}
	raw, err := c.Call(ctx, "resolve", &s, p)
	if err != nil {
		return Node{}, err
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return Node{}, err
	}
	if reply.TargetID == "" || reply.Node.ID != reply.TargetID {
		return Node{}, errors.New("invalid resolved target")
	}
	return reply.Node, nil
}

// Act dispatches one action and returns the broker's receipt for it.
func (c *Client) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	return c.dispatch(ctx, "act", s, a, "action receipt identity mismatch")
}

// dispatch sends an action over op and checks the receipt answers it. Act and
// HumanAct differ only in the operation and in how a mismatch is described.
func (c *Client) dispatch(ctx context.Context, op string, s Session, a Action, mismatch string) (Receipt, error) {
	var receipt Receipt
	err := c.withHint(a, func(a Action) (err error) {
		receipt, err = c.dispatchOnce(ctx, op, s, a, mismatch)
		return err
	})
	return receipt, err
}

// withHint sends a, and sends it again without its "sensitive" hint if the
// broker is one that predates it and refused the field. Such a broker reads
// nothing back, so there is nothing to protect. Approve and Act must agree on
// the field, because the approval is bound to the whole action.
func (c *Client) withHint(a Action, send func(Action) error) error {
	a.Sensitive = a.Sensitive && !c.legacyActionWire.Load()
	err := send(a)
	if a.Sensitive && isUnknownField(err, "sensitive") {
		c.legacyActionWire.Store(true)
		a.Sensitive = false
		return send(a)
	}
	return err
}

func (c *Client) dispatchOnce(ctx context.Context, op string, s Session, a Action, mismatch string) (Receipt, error) {
	var receipt Receipt
	if err := checkScript(a); err != nil {
		return receipt, err
	}
	p, err := json.Marshal(a)
	if err != nil {
		return receipt, err
	}
	raw, err := c.Call(ctx, op, &s, p)
	if err != nil {
		return receipt, err
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return receipt, err
	}
	if receipt.ActionID != a.ActionID {
		return Receipt{}, errors.New(mismatch)
	}
	c.resetDeltaBaseline(s.ID)
	return receipt, nil
}

// checkScript refuses a script that the pre-dispatch gate denies, before a
// person is asked to approve it and before it is sent.
func checkScript(a Action) error {
	if gate := CheckScriptPreDispatch(a, "", nil, false); !gate.Allowed {
		return fmt.Errorf("script refused (%s): %s", gate.Rule, gate.Reason)
	}
	return nil
}

func (c *Client) Approve(ctx context.Context, s Session, a Action) (string, error) {
	if err := checkScript(a); err != nil {
		return "", err
	}
	var raw json.RawMessage
	if err := c.withHint(a, func(a Action) error {
		p, err := json.Marshal(a)
		if err != nil {
			return err
		}
		raw, err = c.Call(ctx, "approve", &s, p)
		return err
	}); err != nil {
		return "", err
	}
	var result struct {
		ID string `json:"approval_id"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		return "", errors.New("approval id missing")
	}
	return result.ID, nil
}
func (c *Client) Control(ctx context.Context, s Session, op string) (Session, error) {
	if op != "pause" && op != "detach" {
		return s, errors.New("invalid control operation")
	}
	// Whole unmasked frames are held for screen.delta. None of them outlives
	// automation's control of the window, whatever the broker answers.
	c.clearDeltaSession(s.ID)
	raw, err := c.Call(ctx, op, &s, nil)
	if err != nil {
		return s, err
	}
	if op == "detach" {
		c.forgetSession(s.ID)
		return s, nil
	}
	var result struct {
		Epoch uint64 `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return s, err
	}
	if result.Epoch < s.Epoch {
		return s, errors.New("broker epoch regressed")
	}
	s.Epoch = result.Epoch
	c.trackSession(s)
	return s, nil
}

func (c *Client) Resume(ctx context.Context, s Session, observationID string) (Session, error) {
	p, err := json.Marshal(struct {
		ObservationID string `json:"observation_id"`
	}{observationID})
	if err != nil {
		return s, err
	}
	raw, err := c.Call(ctx, "resume", &s, p)
	if err != nil {
		return s, err
	}
	var result struct {
		Epoch uint64 `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return s, err
	}
	if result.Epoch <= s.Epoch {
		return s, errors.New("resume did not advance control epoch")
	}
	c.resetDeltaBaseline(s.ID)
	s.Epoch = result.Epoch
	c.trackSession(s)
	return s, nil
}

// SubscribeAX subscribes to debounced accessibility-only observation snapshots
// pushed by the broker for the client's active attached session. It directly
// satisfies Jarvis's AXUpdateSource interface. On non-macOS platforms the
// broker returns a structured unsupported_platform BrokerError.
func (c *Client) SubscribeAX(ctx context.Context) (<-chan Observation, error) {
	c.mu.Lock()
	sid := c.activeSessionID
	sess, ok := c.sessions[sid]
	c.mu.Unlock()
	if !ok || sid == "" {
		return nil, errors.New("no active attached session for AX subscription")
	}
	return c.SubscribeAXSession(ctx, sess)
}

// SubscribeAXSession subscribes to debounced accessibility-only observation
// snapshots pushed by the broker for session s. Pushed snapshots are delivered
// on a bounded drop-oldest channel (depth 2) and validated against s's epoch,
// window ID, and process identity.
func (c *Client) SubscribeAXSession(ctx context.Context, s Session) (<-chan Observation, error) {
	if s.ID == "" {
		return nil, errors.New("session ID required for AX subscription")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sub := &axSubscription{
		sessionID: s.ID,
		ch:        make(chan Observation, axSubQueueDepth),
	}
	c.mu.Lock()
	if c.closed {
		err := c.terminal
		c.mu.Unlock()
		return nil, err
	}
	if c.sessions == nil {
		c.sessions = map[string]Session{}
	}
	if c.axSubs == nil {
		c.axSubs = map[string]*axSubscription{}
	}
	c.sessions[s.ID] = s
	c.activeSessionID = s.ID
	c.closeAXSubLocked(s.ID)
	c.axSubs[s.ID] = sub
	c.mu.Unlock()

	if _, err := c.Call(ctx, "subscribe_ax", &s, nil); err != nil {
		c.mu.Lock()
		if c.axSubs[s.ID] == sub {
			c.closeAXSubLocked(s.ID)
		}
		c.mu.Unlock()
		return nil, err
	}

	go func() {
		select {
		case <-ctx.Done():
			c.mu.Lock()
			current := c.axSubs[s.ID] == sub
			if current {
				c.closeAXSubLocked(s.ID)
			}
			closed := c.closed
			latest, hasLatest := c.sessions[s.ID]
			c.mu.Unlock()
			if current && !closed {
				unsubSess := s
				if hasLatest {
					unsubSess = latest
				}
				unsubCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
				_, _ = c.Call(unsubCtx, "unsubscribe_ax", &unsubSess, nil)
				stop()
			}
		case <-c.done:
		}
	}()

	return sub.ch, nil
}

// HumanAct records an action a person took, over the broker's human_act
// operation.
func (c *Client) HumanAct(ctx context.Context, s Session, a Action) (Receipt, error) {
	return c.dispatch(ctx, "human_act", s, a, "human receipt identity mismatch")
}

// ShowOverlay sends a non-mutating visual guide overlay command (highlight,
// pointer, callout, or clear) to the native broker, which accepts it only on a
// ModeGuide session. At most one overlay is on screen: each one replaces the
// last. Overlays are strictly
// click-through and never steal focus or mutate OS input state.
func (c *Client) ShowOverlay(ctx context.Context, s Session, cmd OverlayCommand) (OverlayReceipt, error) {
	if err := cmd.Validate(); err != nil {
		return OverlayReceipt{}, err
	}
	payload, err := json.Marshal(cmd)
	if err != nil {
		return OverlayReceipt{}, err
	}
	raw, err := c.Call(ctx, "overlay", &s, payload)
	if err != nil {
		return OverlayReceipt{}, err
	}
	var receipt OverlayReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return OverlayReceipt{}, err
	}
	if receipt.ActionID != cmd.ActionID || receipt.Verb != cmd.Verb {
		return OverlayReceipt{}, errors.New("overlay receipt identity mismatch")
	}
	if receipt.Rendered != (cmd.Verb != OverlayClear) || !receipt.ClickThrough || !receipt.FocusPreserved {
		return OverlayReceipt{}, errors.New("overlay was not carried out as a click-through mark")
	}
	return receipt, nil
}
