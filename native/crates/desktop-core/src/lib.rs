//! Versioned native desktop contracts. Platform handles never cross this boundary.
pub mod browser;
mod capture_flow;
mod chord;
mod frame;
pub mod ocr;
mod overlay;
mod privacy;
mod readback;
mod sandbox;
mod sandbox_io;
mod visual;
pub use browser::{
    BrowserDomAdapter, BrowserTransportKind, COMPOSED_MAX_DEPTH, COMPOSED_MAX_MS,
    COMPOSED_MAX_NODES, DomBudget, DomNode, DomQueryRequest, DomQueryResult, DomSelector,
    DomWriteRequest, DomWriteResult, FlowHaltReason, FlowStateSnapshot, FrameStepEvaluation,
    ReadbackCheck, ReadbackResult,
};
pub use capture_flow::{
    ATTACH_SETTLE, BracketedObservation, CaptureSource, DeltaObservation, OBSERVE_SETTLE_MS,
    PreviousObservation, SemanticObservation, SettlePolicy, TreeRead, observe_bracketed,
    observe_delta, observe_requested, observe_semantic, settle_attach,
};
pub use chord::{
    check_chord_scope, chord_key, chord_recipient, is_valid_key_token, is_valid_modifier_token,
};
pub use frame::{BgraFrame, MAX_SCREENSHOT_BYTES, encode_screenshot};
pub use ocr::{OCR_TEXT_SOURCE, OcrEngine};
pub use overlay::{
    OverlayCommand, OverlayFrame, OverlayLayout, OverlayReceipt, OverlaySurface, OverlayVerb,
    serve_overlay,
};
pub use privacy::{
    CapturePlan, PASSWORD_MANAGER_APPS, PASSWORD_MANAGER_TITLES, TargetBinding, VisibleWindow,
    blackout_rgba, hidden_after_grab, is_password_manager, is_password_node, mask_password_fields,
};
pub use readback::{
    ActionReadback, READBACK_MAX_SPENT_MS, READBACK_POLL_INTERVAL_MS, READBACK_WINDOW_MS,
    has_active_menu_layer, read_back,
};
pub use sandbox::{
    DEFAULT_DENIED_PATH_SEGMENTS, DEFAULT_SCRIPT_TIMEOUT_MS, MAX_SANDBOX_ENTRIES, MAX_SCRIPT_ARGS,
    MAX_SCRIPT_TIMEOUT_MS, NetworkEgressMode, NetworkEgressRule, SandboxManifest, SandboxViolation,
    ScriptExecutionResult,
};
pub use sandbox_io::resolve_script_invocation;
#[cfg(unix)]
pub use sandbox_io::{SandboxedChild, supervise};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::time::{Instant, SystemTime, UNIX_EPOCH};
pub use visual::{
    PixelPoint, PixelRect, ResolvedTarget, VisualAnchor, VisualMatch, resolve_visual,
    revalidate_visual,
};

pub const PROTOCOL_VERSION: u32 = 1;
pub const MAX_WORKER_REQUEST_BYTES: usize = 21 * 1024 * 1024;
pub const MAX_REQUEST_BYTES: usize = 256 * 1024;
pub const MAX_RESPONSE_BYTES: usize = 20 * 1024 * 1024;
/// Maximum serialized byte size of an unsolicited pushed accessibility
/// observation frame. Strictly below [`MAX_RESPONSE_BYTES`] so pushed snapshots
/// never exceed the client scanner buffer.
pub const MAX_PUSH_OBSERVATION_BYTES: usize = 4 * 1024 * 1024;
pub const MAX_NODES: usize = 2_000;
pub const MAX_DEPTH: usize = 40;
pub const MAX_TEXT_BYTES: usize = 8_192;
pub const MAX_IMAGE_PIXELS: usize = 8_000_000;

/// Event tag carried on unsolicited broker NDJSON frames for pushed
/// accessibility observations.
pub const EVENT_AX_OBSERVATION: &str = "ax_observation";

/// Native macOS accessibility notifications monitored by the AX watcher.
pub const AX_WATCHER_NOTIFICATIONS: &[&str] = &[
    "AXFocusedUIElementChanged",
    "AXFocusedWindowChanged",
    "AXWindowCreated",
    "AXSheetCreated",
    "AXValueChanged",
];

/// Serde helper: omit a recorded flag from the wire when nothing was recorded.
fn is_false(value: &bool) -> bool {
    !*value
}

/// Lowercase hex SHA-256, the form every binding, fingerprint and visual digest
/// carries on the wire. digest 0.11's output array has no `LowerHex`, so this is
/// the one place that spells it.
pub fn sha256_hex(bytes: impl AsRef<[u8]>) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(64);
    for &byte in Sha256::digest(bytes).iter() {
        out.push(char::from(HEX[usize::from(byte >> 4)]));
        out.push(char::from(HEX[usize::from(byte & 0x0f)]));
    }
    out
}

pub fn now_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_millis().min(u128::from(u64::MAX)) as u64)
}

/// Monotonic elapsed milliseconds since `started`, clamped to `u64::MAX`.
pub fn elapsed_ms(started: Instant) -> u64 {
    started.elapsed().as_millis().min(u128::from(u64::MAX)) as u64
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Request {
    pub id: String,
    pub op: String,
    #[serde(default)]
    pub session_id: Option<String>,
    #[serde(default)]
    pub run_id: Option<String>,
    #[serde(default)]
    pub epoch: Option<u64>,
    #[serde(default)]
    pub payload: serde_json::Value,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Response {
    pub id: String,
    pub ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub result: Option<serde_json::Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<DesktopError>,
}

impl Response {
    pub fn success(id: impl Into<String>, result: serde_json::Value) -> Self {
        Self {
            id: id.into(),
            ok: true,
            result: Some(result),
            error: None,
        }
    }
    pub fn failure(id: impl Into<String>, error: DesktopError) -> Self {
        Self {
            id: id.into(),
            ok: false,
            result: None,
            error: Some(error),
        }
    }
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(rename_all = "snake_case")]
pub enum SessionMode {
    #[default]
    Drive,
    DryRun,
    Background,
    Guide,
}

impl SessionMode {
    /// Refuses an action that this mode never dispatches, before anything is
    /// touched.
    pub fn admit(self, target: &ResolvedTarget) -> Result<()> {
        match (self, target) {
            (Self::Guide, _) => Err(err(
                "mode_violation",
                "Guide sessions cannot dispatch input actions",
            )),
            (Self::Background, ResolvedTarget::Visual { .. }) => Err(err(
                "foreground_mismatch",
                "A visual action needs the pointer and the foreground window",
            )),
            _ => Ok(()),
        }
    }
}

/// Unsolicited NDJSON event frame emitted by the broker when a debounced
/// accessibility-only snapshot settles for a subscribed session. Carries no
/// request `id` so it cannot collide with RPC [`Response`] dispatch.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ObservationEvent {
    pub event: String,
    pub session_id: String,
    pub epoch: u64,
    pub observation: Observation,
}

impl ObservationEvent {
    pub fn ax_observation(
        session_id: impl Into<String>,
        epoch: u64,
        observation: Observation,
    ) -> Self {
        Self {
            event: EVENT_AX_OBSERVATION.into(),
            session_id: session_id.into(),
            epoch,
            observation,
        }
    }
}

/// NDJSON line emitted by the supervised `ax-watcher` helper process to the
/// broker over stdout.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "event", rename_all = "snake_case")]
pub enum AxWatcherEvent {
    Ready,
    AxNotification { notification: String },
}

/// The operations a guide session answers. It shows and observes, so nothing
/// that dispatches, approves or focuses is among them.
pub const GUIDE_OPS: &[&str] = &[
    "observe",
    "resolve",
    "resolve_target",
    "overlay",
    "pause",
    "resume",
    "detach",
    "cancel",
    "subscribe_ax",
    "unsubscribe_ax",
];

/// Whether a guide session answers `op`.
pub fn is_guide_op(op: &str) -> bool {
    GUIDE_OPS.contains(&op)
}

/// The whole new value of a field a background session types into. Setting a
/// value replaces it, so what is there must be known.
pub fn background_text(existing: Option<String>, typed: Option<&str>) -> Result<String> {
    let typed = typed.ok_or_else(|| err("invalid_action", "Text required"))?;
    let mut text = existing.ok_or_else(|| {
        err(
            "foreground_mismatch",
            "Background typing needs a field whose value can be read",
        )
    })?;
    text.push_str(typed);
    if text.len() > MAX_TEXT_BYTES {
        return Err(err("attribute_limit", "Combined text exceeds byte limit"));
    }
    Ok(text)
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Delivery {
    NotSent,
    Sent,
    DryRun,
    Unknown,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DesktopError {
    pub code: String,
    pub message: String,
    pub delivery: Delivery,
}
impl DesktopError {
    pub fn new(code: &str, message: impl Into<String>) -> Self {
        Self {
            code: code.into(),
            message: message.into(),
            delivery: Delivery::NotSent,
        }
    }
    pub fn uncertain(mut self) -> Self {
        self.delivery = Delivery::Unknown;
        self
    }
}
impl std::fmt::Display for DesktopError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}: {}", self.code, self.message)
    }
}
impl std::error::Error for DesktopError {}
pub type Result<T> = std::result::Result<T, DesktopError>;

/// The error constructor every platform backend calls. One owner, so the
/// backends cannot drift on what a refusal carries.
pub fn err(code: &str, message: impl Into<String>) -> DesktopError {
    DesktopError::new(code, message)
}

/// Accessibility text from a platform API, refused rather than truncated when
/// it exceeds [`MAX_TEXT_BYTES`]: a cut string would be reported as the value.
pub fn bounded_text(text: String) -> Result<String> {
    if text.len() > MAX_TEXT_BYTES {
        Err(err(
            "attribute_limit",
            "Accessibility text exceeds byte limit",
        ))
    } else {
        Ok(text)
    }
}

/// [`bounded_text`] for an API that hands back UTF-16, such as a Windows
/// `BSTR`. An unpaired surrogate becomes U+FFFD, so the element is still
/// reported, and the limit is on the converted text.
pub fn bounded_utf16_text(units: &[u16]) -> Result<String> {
    bounded_text(String::from_utf16_lossy(units))
}

/// Whether the HRESULT of a failed UI Automation lookup means only that there
/// is no such element. UI Automation answers "no child" and "no sibling" with a
/// null pointer and a success code, which the `windows` crate turns into an
/// empty error carrying `S_OK`; `E_POINTER` is accepted as well. Every other
/// code is a real failure.
pub fn is_no_element(hresult: i32) -> bool {
    const S_OK: i32 = 0;
    const E_POINTER: i32 = 0x8000_4003_u32 as i32;
    matches!(hresult, S_OK | E_POINTER)
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, Default, PartialEq)]
pub struct Bounds {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}
impl Bounds {
    pub fn valid(self) -> bool {
        [self.x, self.y, self.width, self.height]
            .into_iter()
            .all(f64::is_finite)
            && self.width > 0.0
            && self.height > 0.0
    }
    pub fn near(self, other: Self, tolerance: f64) -> bool {
        [
            self.x - other.x,
            self.y - other.y,
            self.width - other.width,
            self.height - other.height,
        ]
        .into_iter()
        .all(|v| v.is_finite() && v.abs() <= tolerance)
    }
    pub fn contains(self, x: f64, y: f64) -> bool {
        self.valid()
            && x >= self.x
            && y >= self.y
            && x < self.x + self.width
            && y < self.y + self.height
    }
    /// True when two valid rectangles share a positive area. Touching edges do
    /// not overlap.
    pub fn overlaps(self, other: Self) -> bool {
        self.valid()
            && other.valid()
            && self.x < other.x + other.width
            && other.x < self.x + self.width
            && self.y < other.y + other.height
            && other.y < self.y + self.height
    }
}

/// The one occlusion rule, for captures and for physical input: refuses when a
/// visible window stacked above `target` covers any part of it, or when the
/// target's own rectangle proves nothing.
pub fn check_unobscured(target: Bounds, above: impl IntoIterator<Item = Bounds>) -> Result<()> {
    if !target.valid() {
        return Err(err("geometry_invalid", "Target window bounds are invalid"));
    }
    if above.into_iter().any(|other| target.overlaps(other)) {
        return Err(err(
            "window_occluded",
            "Cannot prove an unobscured target while another window overlaps it",
        ));
    }
    Ok(())
}

#[derive(Debug, Clone, Serialize, Deserialize, Default, PartialEq)]
pub struct Window {
    pub pid: u32,
    pub window_id: u64,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub process_identity: String,
    #[serde(default)]
    pub bounds: Bounds,
    #[serde(default)]
    pub foreground: bool,
    #[serde(default)]
    pub scale: f64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Surface {
    OsWindow {
        pid: u32,
        window_id: u64,
        #[serde(default)]
        title: String,
        #[serde(default)]
        process_identity: String,
        #[serde(default)]
        bounds: Bounds,
        #[serde(default)]
        foreground: bool,
        #[serde(default)]
        scale: f64,
    },
    DomFrame {
        origin: String,
        frame_id: String,
        #[serde(default)]
        title: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        url: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        bounds: Option<Bounds>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        scale: Option<f64>,
    },
    ScriptContext {
        runtime: String,
        context_id: String,
        #[serde(default)]
        title: String,
    },
}

impl Default for Surface {
    fn default() -> Self {
        Self::from(Window::default())
    }
}

impl From<Window> for Surface {
    fn from(w: Window) -> Self {
        Self::OsWindow {
            pid: w.pid,
            window_id: w.window_id,
            title: w.title,
            process_identity: w.process_identity,
            bounds: w.bounds,
            foreground: w.foreground,
            scale: w.scale,
        }
    }
}

impl Surface {
    pub fn os_window(&self) -> Option<Window> {
        match self {
            Self::OsWindow {
                pid,
                window_id,
                title,
                process_identity,
                bounds,
                foreground,
                scale,
            } => Some(Window {
                pid: *pid,
                window_id: *window_id,
                title: title.clone(),
                process_identity: process_identity.clone(),
                bounds: *bounds,
                foreground: *foreground,
                scale: *scale,
            }),
            _ => None,
        }
    }

    pub fn requires_screenshot(&self) -> bool {
        matches!(self, Self::OsWindow { .. })
    }

    pub fn title(&self) -> &str {
        match self {
            Self::OsWindow { title, .. }
            | Self::DomFrame { title, .. }
            | Self::ScriptContext { title, .. } => title,
        }
    }

    pub fn valid_identity(&self) -> bool {
        match self {
            Self::OsWindow { pid, window_id, .. } => *pid != 0 && *window_id != 0,
            Self::DomFrame {
                origin, frame_id, ..
            } => !origin.is_empty() && !frame_id.is_empty(),
            Self::ScriptContext {
                runtime,
                context_id,
                ..
            } => !runtime.is_empty() && !context_id.is_empty(),
        }
    }

    pub fn same_identity(&self, other: &Self) -> bool {
        match (self, other) {
            (
                Self::OsWindow {
                    pid: a_pid,
                    window_id: a_wid,
                    process_identity: a_proc,
                    ..
                },
                Self::OsWindow {
                    pid: b_pid,
                    window_id: b_wid,
                    process_identity: b_proc,
                    ..
                },
            ) => {
                a_pid == b_pid
                    && a_wid == b_wid
                    && (a_proc.is_empty() || b_proc.is_empty() || a_proc == b_proc)
            }
            (
                Self::DomFrame {
                    origin: a_origin,
                    frame_id: a_frame,
                    ..
                },
                Self::DomFrame {
                    origin: b_origin,
                    frame_id: b_frame,
                    ..
                },
            ) => a_origin == b_origin && a_frame == b_frame,
            (
                Self::ScriptContext {
                    runtime: a_runtime,
                    context_id: a_ctx,
                    ..
                },
                Self::ScriptContext {
                    runtime: b_runtime,
                    context_id: b_ctx,
                    ..
                },
            ) => a_runtime == b_runtime && a_ctx == b_ctx,
            _ => false,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, Hash)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum NodeHandle {
    OsPath {
        #[serde(default)]
        path: Vec<u32>,
    },
    DomBackendId {
        #[serde(default)]
        backend_id: u64,
    },
    ScriptKey {
        #[serde(default)]
        key: String,
    },
}

impl Default for NodeHandle {
    fn default() -> Self {
        Self::os_path(vec![])
    }
}

impl NodeHandle {
    pub fn os_path(path: Vec<u32>) -> Self {
        Self::OsPath { path }
    }

    pub fn dom_backend_id(backend_id: u64) -> Self {
        Self::DomBackendId { backend_id }
    }

    pub fn script_key(key: impl Into<String>) -> Self {
        Self::ScriptKey { key: key.into() }
    }

    pub fn as_os_path(&self) -> Option<&[u32]> {
        match self {
            Self::OsPath { path } => Some(path),
            _ => None,
        }
    }

    /// Non-reversible diagnostic label that never exposes raw script keys or identifiers.
    pub fn diagnostic_label(&self) -> String {
        match self {
            Self::OsPath { path } => format!("os_path:{path:?}"),
            Self::DomBackendId { backend_id } => format!("dom_backend_id:{backend_id}"),
            Self::ScriptKey { key } => {
                let digest = sha256_hex(key.as_bytes());
                format!("script_key:{}", &digest[..12])
            }
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct Node {
    pub id: String,
    pub role: String,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub value: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub identifier: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub parent: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub bounds: Option<Bounds>,
    pub enabled: bool,
    pub editable: bool,
    pub actions: Vec<String>,
    pub handle: NodeHandle,
    /// Where a node that is not an accessibility element came from; see
    /// [`OCR_TEXT_SOURCE`]. Absent for accessibility nodes.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source: Option<String>,
    /// The platform calls this a password field. Its value is never read and
    /// its pixels are blacked out before the image leaves the helper.
    #[serde(default, skip_serializing_if = "is_false")]
    pub secure: bool,
    /// `on`, `off` or `mixed` for a control that has such a state.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub toggle_state: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub focused: bool,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(rename_all = "snake_case")]
pub enum ObservationMode {
    /// Pixels between two equal tree walks.
    #[default]
    Bracketed,
    /// One tree walk and no pixels. Nothing shows that the tree had settled.
    Semantic,
}

impl ObservationMode {
    pub fn is_bracketed(&self) -> bool {
        matches!(self, Self::Bracketed)
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct Screenshot {
    pub mime_type: String,
    pub base64: String,
    pub width: u32,
    pub height: u32,
    /// When `screen.delta` is negotiated and a cropped region payload is transmitted,
    /// `[x, y, w, h]` specifies the destination rectangle within the full `width x height` frame.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub delta_rect: Option<[u32; 4]>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum InputStamp {
    MacosHid {
        counters: [u32; 15],
    },
    /// Coarse Linux X11 input-activity counters. Stores only XSync idle-time
    /// values, monotonic sample time, and held key/button counts — never
    /// keycodes, text, button identities, or pointer coordinates.
    LinuxX11 {
        idle_time_ms: u64,
        sampled_at_ms: u64,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        keyboard_idle_ms: Option<u64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pointer_idle_ms: Option<u64>,
        active_counts: [u32; 2],
    },
    /// Bounded Win32 `GetLastInputInfo` tick timestamp (`dwTime`, 32-bit ms).
    /// Stores only the coarse tick counter — never keycodes, text, or pointer
    /// coordinates.
    WindowsLastInput {
        last_input_tick: u32,
    },
}

impl InputStamp {
    pub fn windows_last_input(last_input_tick: u32) -> Self {
        Self::WindowsLastInput { last_input_tick }
    }

    /// Compares two Windows last-input timestamps. Equality rather than
    /// ordering handles 32-bit `GetTickCount` wraparound (~49.7 days). The
    /// refusal message never discloses raw tick values, keycodes, text, or
    /// pointer coordinates.
    pub fn compare_windows(&self, actual: &Self) -> Result<()> {
        let (
            Self::WindowsLastInput {
                last_input_tick: before,
            },
            Self::WindowsLastInput {
                last_input_tick: after,
            },
        ) = (self, actual)
        else {
            return Err(DesktopError::new(
                "input_guard_mismatch",
                "Expected a Windows external-input admission baseline",
            ));
        };
        if before != after {
            return Err(DesktopError::new(
                "external_interaction",
                "External input changed since admission; automation requires reconciliation",
            ));
        }
        Ok(())
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ObservationTimings {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worker_spawn_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tree_walk_1_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub settle_pause_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub screenshot_capture_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tree_walk_2_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub sanitize_frame_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolve_ms: Option<u64>,
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct Observation {
    pub observation_id: String,
    pub epoch: u64,
    pub captured_at_ms: u64,
    pub tree_at_ms: u64,
    pub surface: Surface,
    pub nodes: Vec<Node>,
    /// Absent when nothing was captured: a semantic observation, or a surface
    /// that has no pixels.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub screenshot: Option<Screenshot>,
    #[serde(default, skip_serializing_if = "ObservationMode::is_bracketed")]
    pub mode: ObservationMode,
    pub complete: bool,
    /// Private helper/broker admission state; removed from public observations.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_stamp: Option<InputStamp>,
    /// Bare pointer motion by a person was seen between admission and this
    /// point. Recorded so evidence shows someone was present at the machine;
    /// input that can change application state is refused rather than recorded
    /// here. Always false where no hardware admission guard exists. On X11 a
    /// click or scroll that was over by then looks the same: the server counts
    /// time since the pointer was used, not what it did.
    #[serde(default, skip_serializing_if = "is_false")]
    pub pointer_motion: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub truncated_reason: Option<String>,
    /// Bounding box `[x, y, w, h]` of changed pixels when `screen.delta` is negotiated,
    /// or `Some(vec![])` when unchanged or heartbeat. `None` for legacy full-frame sessions.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub changed_rect: Option<Vec<u32>>,
    /// Freshness timestamp (epoch ms) updated even when unchanged frames skip image encoding.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub verified_t: Option<u64>,
    /// True when this observation is a periodic full-frame heartbeat emitted after 1s unchanged.
    #[serde(default, skip_serializing_if = "is_false")]
    pub heartbeat: bool,
    /// The accessibility tree and window equal the previous observation, so no
    /// image was taken: the pixels, and `captured_at_ms`, are the previous ones.
    #[serde(default, skip_serializing_if = "is_false")]
    pub unchanged: bool,
    /// The observation `unchanged` was measured against.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub delta_from_observation_id: Option<String>,
    /// Why the local text recognition a sparse tree asked for added nothing:
    /// an error code such as `ocr_unavailable`. The observation itself stands.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ocr_error: Option<String>,
    /// How long the phases of this observation took. A phase that did not run
    /// is absent.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timings: Option<ObservationTimings>,
}

impl Observation {
    /// The desktop window this observation is about. Everything that touches
    /// pixels or input needs one; other surfaces have none.
    pub fn os_window(&self) -> Result<Window> {
        self.surface
            .os_window()
            .ok_or_else(|| err("window_required", "This surface is not a desktop window"))
    }
    /// The captured image, if this observation carries one.
    pub fn pixels(&self) -> Option<&Screenshot> {
        self.screenshot.as_ref().filter(|s| !s.base64.is_empty())
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(deny_unknown_fields)]
pub struct BackendSelector {
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub locator: Option<String>,
    #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
    pub fields: std::collections::BTreeMap<String, String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
#[serde(deny_unknown_fields)]
pub struct Selector {
    pub role: Option<String>,
    pub name: Option<String>,
    pub identifier: Option<String>,
    pub ancestor_name: Option<String>,
    pub visual: Option<VisualAnchor>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub native_path: Option<Vec<u32>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub backend: Option<BackendSelector>,
}

impl Selector {
    pub fn validate(&self) -> Result<()> {
        if let Some(anchor) = &self.visual {
            if [
                &self.role,
                &self.name,
                &self.identifier,
                &self.ancestor_name,
            ]
            .into_iter()
            .any(Option::is_some)
                || self.native_path.is_some()
                || self.backend.is_some()
            {
                return Err(DesktopError::new(
                    "invalid_selector",
                    "Visual and semantic selectors are mutually exclusive",
                ));
            }
            return anchor.validate();
        }
        if let Some(path) = &self.native_path
            && (path.is_empty() || path.len() > MAX_DEPTH)
        {
            return Err(DesktopError::new(
                "invalid_selector",
                "native_path must be nonempty and within maximum depth",
            ));
        }
        if let Some(backend) = &self.backend {
            if backend.kind.trim().is_empty()
                || backend.kind.len() > 64
                || backend.kind.contains('\0')
            {
                return Err(DesktopError::new(
                    "invalid_selector",
                    "Backend selector kind must be nonempty and bounded",
                ));
            }
            if let Some(loc) = &backend.locator
                && (loc.trim().is_empty() || loc.len() > MAX_TEXT_BYTES || loc.contains('\0'))
            {
                return Err(DesktopError::new(
                    "invalid_selector",
                    "Backend selector locator must be nonempty and bounded",
                ));
            }
            if backend.fields.len() > 32
                || backend.fields.iter().any(|(k, v)| {
                    k.trim().is_empty()
                        || k.len() > 128
                        || k.contains('\0')
                        || v.len() > MAX_TEXT_BYTES
                        || v.contains('\0')
                })
            {
                return Err(DesktopError::new(
                    "invalid_selector",
                    "Backend selector fields must be bounded",
                ));
            }
        }
        if self.name.is_none()
            && self.identifier.is_none()
            && self.native_path.is_none()
            && self.backend.is_none()
        {
            return Err(DesktopError::new(
                "invalid_selector",
                "An exact name, identifier, native_path, or backend selector is required",
            ));
        }
        if [
            &self.role,
            &self.name,
            &self.identifier,
            &self.ancestor_name,
        ]
        .into_iter()
        .flatten()
        .any(|v| v.trim().is_empty() || v.len() > MAX_TEXT_BYTES || v.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_selector",
                "Selector fields must be nonempty and bounded",
            ));
        }
        Ok(())
    }
}

pub fn resolve<'a>(nodes: &'a [Node], selector: &Selector) -> Result<&'a Node> {
    selector.validate()?;
    if selector.visual.is_some() {
        return Err(DesktopError::new(
            "visual_target_required",
            "Visual anchors require tagged target resolution",
        ));
    }
    if let Some(backend) = &selector.backend {
        return Err(DesktopError::new(
            "unsupported_backend",
            format!(
                "Desktop resolver does not execute backend selector kind {:?}",
                backend.kind
            ),
        ));
    }
    let matches = |node: &&Node| {
        if selector.role.as_ref().is_some_and(|s| &node.role != s)
            || selector.name.as_ref().is_some_and(|s| &node.name != s)
            || selector
                .identifier
                .as_ref()
                .is_some_and(|s| node.identifier.as_ref() != Some(s))
            || selector
                .native_path
                .as_ref()
                .is_some_and(|p| node.handle.as_os_path() != Some(p.as_slice()))
        {
            return false;
        }
        if let Some(name) = &selector.ancestor_name {
            let mut parent = node.parent.as_ref();
            for _ in 0..MAX_DEPTH {
                let Some(id) = parent else {
                    return false;
                };
                let Some(ancestor) = nodes.iter().find(|n| &n.id == id) else {
                    return false;
                };
                if &ancestor.name == name {
                    return true;
                }
                parent = ancestor.parent.as_ref();
            }
            return false;
        }
        true
    };
    let mut found = nodes.iter().filter(matches);
    let first = found
        .next()
        .ok_or_else(|| DesktopError::new("target_missing", "No element matches the selector"))?;
    if found.next().is_some() {
        return Err(DesktopError::new(
            "target_ambiguous",
            "More than one element matches the selector",
        ));
    }
    Ok(first)
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
#[serde(deny_unknown_fields)]
pub struct Attach {
    pub pid: u32,
    #[serde(default)]
    pub window_id: Option<u64>,
    /// Trusted host navigation: raise the unique attached window before admission.
    #[serde(default)]
    pub focus: bool,
    /// Execution mode enforced by the broker for the lifetime of this session.
    #[serde(default)]
    pub mode: SessionMode,
    /// Trusted host policy; only these exact named controls allow read-effect input without approval.
    #[serde(default)]
    pub read_only_targets: Vec<Selector>,
    /// Optional additive capabilities requested by the host (e.g. `"screen.delta"`).
    #[serde(default)]
    pub capabilities: Vec<String>,
    /// Desktop rectangles the host declares off limits to text recognition.
    #[serde(default)]
    pub protected_regions: Vec<Bounds>,
    /// What script actions of the session may reach. Without it they are refused.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub sandbox: Option<SandboxManifest>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ActionKind {
    Press,
    SetValue,
    TypeText,
    Click,
    Scroll,
    KeyChord,
    RunCommand,
    RunScript,
    EvalBrowserScript,
    DomQuery,
    DomWrite,
    DomReadback,
    DomFrameState,
}

impl ActionKind {
    pub fn is_script(&self) -> bool {
        matches!(
            self,
            Self::RunCommand | Self::RunScript | Self::EvalBrowserScript
        )
    }

    /// Actions on a web page's DOM, which only a [`BrowserDomAdapter`] performs.
    pub fn is_dom(&self) -> bool {
        matches!(
            self,
            Self::DomQuery | Self::DomWrite | Self::DomReadback | Self::DomFrameState
        )
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Effect {
    Read,
    Change,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Action {
    pub action_id: String,
    pub observation_id: String,
    pub target_id: String,
    pub kind: ActionKind,
    #[serde(default)]
    pub text: Option<String>,
    #[serde(default)]
    pub x: Option<f64>,
    #[serde(default)]
    pub y: Option<f64>,
    #[serde(default)]
    pub scroll_y: Option<i32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub modifiers: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub argv: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub script: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub interpreter: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub working_dir: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
    /// The page a browser script was reviewed for. It is part of what an
    /// approval covers; no backend acts on it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub origin: Option<String>,
    pub effect: Effect,
    #[serde(default)]
    pub approval_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub recovery_scope: Option<String>,
    /// Host privacy hint: when true, the target is protected by PrivacyPolicy
    /// and post-action readback must never return raw values across IPC.
    #[serde(default, skip_serializing_if = "is_false")]
    pub sensitive: bool,
}

impl Action {
    pub fn validate(&self) -> Result<()> {
        if [
            self.action_id.as_str(),
            self.observation_id.as_str(),
            self.target_id.as_str(),
        ]
        .into_iter()
        .any(|s| s.is_empty() || s.len() > 160)
        {
            return Err(DesktopError::new(
                "invalid_action",
                "Action and target identities must be nonempty and bounded",
            ));
        }
        if self
            .recovery_scope
            .as_deref()
            .is_some_and(|s| s.is_empty() || s.len() > 160 || s.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_action",
                "Recovery scope must be nonempty, bounded, and contain no NUL",
            ));
        }
        if self
            .text
            .as_ref()
            .is_some_and(|s| s.len() > MAX_TEXT_BYTES || s.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_action",
                "Text exceeds limit or contains a NUL",
            ));
        }
        if matches!(self.kind, ActionKind::SetValue | ActionKind::TypeText) && self.text.is_none() {
            return Err(DesktopError::new("invalid_action", "Text is required"));
        }
        if self.x.is_some_and(|v| !v.is_finite()) || self.y.is_some_and(|v| !v.is_finite()) {
            return Err(DesktopError::new(
                "invalid_action",
                "Coordinates must be finite",
            ));
        }
        if matches!(self.kind, ActionKind::Scroll)
            && !self
                .scroll_y
                .is_some_and(|v| (-20..=20).contains(&v) && v != 0)
        {
            return Err(DesktopError::new(
                "invalid_action",
                "Scroll must be between -20 and 20, excluding zero",
            ));
        }
        if self.kind.is_script() {
            sandbox::validate_script(self)?;
        } else if self.argv.is_some()
            || self.script.is_some()
            || self.interpreter.is_some()
            || self.working_dir.is_some()
            || self.timeout_ms.is_some()
            || self.origin.is_some()
        {
            return Err(DesktopError::new(
                "invalid_action",
                "Script fields are only valid on script actions",
            ));
        }
        if matches!(self.kind, ActionKind::KeyChord) {
            if self.text.is_some()
                || self.x.is_some()
                || self.y.is_some()
                || self.scroll_y.is_some()
            {
                return Err(DesktopError::new(
                    "invalid_action",
                    "Key chord cannot carry text, coordinate, or scroll fields",
                ));
            }
            chord::validate(
                self.modifiers.as_deref().unwrap_or_default(),
                self.key.as_deref(),
            )?;
        } else if self.key.is_some() || self.modifiers.as_ref().is_some_and(|m| !m.is_empty()) {
            return Err(DesktopError::new(
                "invalid_action",
                "Modifiers and key are only valid on key_chord actions",
            ));
        }
        Ok(())
    }
    /// What a script executor checks again right before it starts anything.
    pub fn validate_dispatch(&self) -> Result<()> {
        self.validate()?;
        if self.kind.is_script()
            && self.effect == Effect::Change
            && self
                .approval_id
                .as_deref()
                .is_none_or(|id| id.trim().is_empty())
        {
            return Err(DesktopError::new(
                "approval_required",
                "Change-effect script actions require a valid approval_id before spawning",
            ));
        }
        Ok(())
    }
    pub fn binding(&self, session: &str, run: &str, epoch: u64) -> Result<String> {
        let mut action = self.clone();
        action.approval_id = None;
        let bytes = serde_json::to_vec(&(session, run, epoch, action))
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
        Ok(sha256_hex(bytes))
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReceiptTimings {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worker_spawn_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dispatch_ms: Option<u64>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Receipt {
    pub action_id: String,
    pub delivery: Delivery,
    pub dispatched_at_ms: u64,
    pub verified: bool,
    /// Bare pointer motion by a person was seen between admission and this
    /// point. Recorded so evidence shows someone was present at the machine;
    /// input that can change application state is refused rather than recorded
    /// here. Always false where no hardware admission guard exists. On X11 a
    /// click or scroll that was over by then looks the same: the server counts
    /// time since the pointer was used, not what it did.
    #[serde(default, skip_serializing_if = "is_false")]
    pub pointer_motion: bool,
    /// Private helper/broker post-dispatch admission baseline; stripped from
    /// public receipts before leaving the broker.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_stamp: Option<InputStamp>,
    /// Exit status, hashed output and sandbox violations of a script action.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub script_result: Option<ScriptExecutionResult>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timings: Option<ReceiptTimings>,
    /// What the accessibility tree showed after the action; see [`read_back`].
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub readback: Option<ActionReadback>,
}

impl ReceiptTimings {
    /// For a dispatch that began at `started` and is over now.
    pub fn dispatched(started: Instant) -> Option<Self> {
        Some(Self {
            worker_spawn_ms: None,
            dispatch_ms: Some(elapsed_ms(started)),
        })
    }
}

impl Receipt {
    /// Every check of the action passed and nothing was dispatched.
    pub fn dry_run(action: &Action) -> Self {
        Self {
            action_id: action.action_id.clone(),
            delivery: Delivery::DryRun,
            dispatched_at_ms: now_ms(),
            verified: false,
            pointer_motion: false,
            input_stamp: None,
            script_result: None,
            timings: None,
            readback: None,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct WorkerRequest {
    pub op: String,
    pub broker_pid: Option<u32>,
    #[serde(default)]
    pub mode: SessionMode,
    pub attach: Option<Attach>,
    pub window: Option<Window>,
    pub action: Option<Action>,
    pub target: Option<ResolvedTarget>,
    pub visual_anchor: Option<VisualAnchor>,
    pub capture: Option<Screenshot>,
    pub observation_id: Option<String>,
    pub expected_state: Option<String>,
    pub expected_nodes: Option<Vec<Node>>,
    #[serde(default)]
    pub expected_input: Option<InputStamp>,
    /// Lets the worker answer "unchanged" after one walk; see `observe_delta`.
    #[serde(default)]
    pub previous: Option<PreviousObservation>,
    /// [`Attach::protected_regions`] of the session.
    #[serde(default)]
    pub protected_regions: Vec<Bounds>,
    #[serde(default)]
    pub observe_mode: ObservationMode,
    /// [`Attach::sandbox`] of the session, for a script action.
    #[serde(default)]
    pub sandbox: Option<SandboxManifest>,
}

pub fn state_fingerprint(nodes: &[Node]) -> Result<String> {
    // IDs and parent IDs are traversal-generated observation handles, not surface
    // state. NodeHandle represents stable target identity across surfaces. Retain
    // every actual node and all semantic/state/geometry fields in the binding,
    // sorted so sibling DOM order shifts do not invalidate the fingerprint.
    let mut entries: Vec<String> = nodes
        .iter()
        .map(|n| {
            serde_json::to_string(&(
                &n.handle,
                &n.role,
                &n.name,
                &n.value,
                &n.identifier,
                n.bounds,
                n.enabled,
                n.editable,
                &n.actions,
                n.secure,
                &n.toggle_state,
                n.focused,
            ))
            .map_err(|e| DesktopError::new("serialization", e.to_string()))
        })
        .collect::<Result<Vec<_>>>()?;
    entries.sort_unstable();
    let bytes = serde_json::to_vec(&entries)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    Ok(sha256_hex(bytes))
}

/// Diagnostic contains only normalized handle labels and changed attribute names;
/// it never includes text values, names, identifiers, or their reversible encodings.
pub fn state_difference(expected: &[Node], actual: &[Node]) -> String {
    let mut changes = Vec::new();
    let mut total = 0usize;
    for before in expected {
        if let Some(after) = actual.iter().find(|n| n.handle == before.handle) {
            let mut fields = Vec::new();
            if before.id != after.id {
                fields.push("id");
            }
            if before.role != after.role {
                fields.push("role");
            }
            if before.name != after.name {
                fields.push("name");
            }
            if before.value != after.value {
                fields.push("value");
            }
            if before.identifier != after.identifier {
                fields.push("identifier");
            }
            if before.parent != after.parent {
                fields.push("parent");
            }
            if before.bounds != after.bounds {
                fields.push("bounds");
            }
            if before.enabled != after.enabled {
                fields.push("enabled");
            }
            if before.editable != after.editable {
                fields.push("editable");
            }
            if before.actions != after.actions {
                fields.push("actions");
            }
            if before.secure != after.secure {
                fields.push("secure");
            }
            if before.toggle_state != after.toggle_state {
                fields.push("toggle_state");
            }
            if before.focused != after.focused {
                fields.push("focused");
            }
            if !fields.is_empty() {
                total += 1;
                if changes.len() < 20 {
                    changes.push(format!(
                        "{}:{}",
                        before.handle.diagnostic_label(),
                        fields.join(",")
                    ));
                }
            }
        } else {
            total += 1;
            if changes.len() < 20 {
                changes.push(format!("{}:removed", before.handle.diagnostic_label()));
            }
        }
    }
    for after in actual {
        if !expected.iter().any(|n| n.handle == after.handle) {
            total += 1;
            if changes.len() < 20 {
                changes.push(format!("{}:added", after.handle.diagnostic_label()));
            }
        }
    }
    format!(
        "nodes {} -> {}; changed {total}; sample {}: {}",
        expected.len(),
        actual.len(),
        changes.len(),
        changes.join("; ")
    )
}

pub fn validate_state(expected: &[Node], actual: &[Node], fingerprint: &str) -> Result<()> {
    if state_fingerprint(expected)? != fingerprint {
        return Err(DesktopError::new(
            "invalid_request",
            "Worker expected-state binding is inconsistent",
        ));
    }
    if state_fingerprint(actual)? != fingerprint {
        return Err(DesktopError::new(
            "state_changed",
            format!(
                "Application state changed after observation: {}",
                state_difference(expected, actual)
            ),
        ));
    }
    Ok(())
}

pub fn same_target(expected: &Node, actual: &Node) -> bool {
    expected.role == actual.role
        && expected.name == actual.name
        && expected.identifier == actual.identifier
        && expected.handle == actual.handle
        && actual.enabled
        && match (expected.bounds, actual.bounds) {
            (Some(a), Some(b)) => a.near(b, 1.0),
            (None, None) => true,
            _ => false,
        }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn sha256_hex_is_lowercase_two_digits_per_byte() {
        // Vectors from `shasum -a 256`; the last pins zero-padding and both nibbles.
        assert_eq!(
            sha256_hex(b""),
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
        );
        assert_eq!(
            sha256_hex(b"hello world"),
            "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"
        );
        assert_eq!(
            sha256_hex([0x00, 0x0f, 0xf0, 0xff]),
            "18468ac83ad30a5794186af3abcbbfe310ab144ea15a908145a8f17890bf2e37"
        );
    }
    #[test]
    fn bounded_text_refuses_past_the_limit_and_keeps_text_at_it() {
        let at = "a".repeat(MAX_TEXT_BYTES);
        assert_eq!(bounded_text(at.clone()).unwrap(), at);
        let over = bounded_text("a".repeat(MAX_TEXT_BYTES + 1)).unwrap_err();
        assert_eq!(over.code, "attribute_limit");
        assert_eq!(over.delivery, Delivery::NotSent);
    }
    #[test]
    fn bounded_utf16_text_replaces_unpaired_surrogates_and_keeps_the_limit() {
        let text: Vec<u16> = "a\u{e9}\u{1f600}\0z".encode_utf16().collect();
        assert_eq!(bounded_utf16_text(&text).unwrap(), "a\u{e9}\u{1f600}\0z");
        assert_eq!(bounded_utf16_text(&[]).unwrap(), "");
        let unpaired = [0x61, 0xD800, 0x62, 0xDC00];
        assert_eq!(bounded_utf16_text(&unpaired).unwrap(), "a\u{fffd}b\u{fffd}");
        // The limit counts UTF-8 bytes: each of these units becomes three.
        let fits = vec![0xD800; MAX_TEXT_BYTES / 3];
        assert_eq!(
            bounded_utf16_text(&fits).unwrap().len(),
            MAX_TEXT_BYTES / 3 * 3
        );
        let over = vec![0xD800; MAX_TEXT_BYTES / 3 + 1];
        assert_eq!(
            bounded_utf16_text(&over).unwrap_err().code,
            "attribute_limit"
        );
    }
    #[test]
    fn only_an_empty_or_null_pointer_result_means_no_element() {
        assert!(is_no_element(0));
        assert!(is_no_element(0x8000_4003_u32 as i32));
        // S_FALSE, E_FAIL, E_ACCESSDENIED, the UI Automation "element not
        // available" and "timeout" codes, and a disconnected provider.
        for code in [
            1,
            0x8000_4005_u32,
            0x8007_0005,
            0x8004_0201,
            0x8013_1505,
            0x8001_0108,
        ] {
            assert!(!is_no_element(code as i32), "{code:#010x}");
        }
    }
    fn node(id: &str, name: &str) -> Node {
        Node {
            id: id.into(),
            role: "button".into(),
            name: name.into(),
            value: None,
            identifier: None,
            parent: None,
            bounds: None,
            enabled: true,
            editable: false,
            actions: vec!["press".into()],
            handle: NodeHandle::os_path(vec![]),
            ..Node::default()
        }
    }
    #[test]
    fn rejects_ambiguous_and_empty_selectors() {
        let nodes = vec![node("1", "Save"), node("2", "Save")];
        assert_eq!(
            resolve(
                &nodes,
                &Selector {
                    name: Some("Save".into()),
                    ..Default::default()
                }
            )
            .unwrap_err()
            .code,
            "target_ambiguous"
        );
        assert!(resolve(&nodes, &Selector::default()).is_err());
    }
    #[test]
    fn bounds_reject_nan_and_offscreen_point() {
        assert!(
            !Bounds {
                x: f64::NAN,
                y: 0.,
                width: 5.,
                height: 5.
            }
            .valid()
        );
        assert!(
            !Bounds {
                x: 0.,
                y: 0.,
                width: 5.,
                height: 5.
            }
            .contains(5., 2.)
        );
    }
    #[test]
    fn approval_binds_input_epoch_and_target() {
        let mut a = Action {
            action_id: "a".into(),
            observation_id: "o".into(),
            target_id: "n".into(),
            kind: ActionKind::SetValue,
            text: Some("one".into()),
            x: None,
            y: None,
            scroll_y: None,
            modifiers: None,
            key: None,
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Change,
            approval_id: None,
            recovery_scope: None,
            sensitive: false,
        };
        let hash = a.binding("s", "r", 1).unwrap();
        assert_ne!(hash, a.binding("s", "r", 2).unwrap());
        a.recovery_scope = Some("dismiss_overlay:1".into());
        let scoped = a.binding("s", "r", 1).unwrap();
        assert_ne!(hash, scoped);
        a.recovery_scope = Some("dismiss_overlay:2".into());
        assert_ne!(scoped, a.binding("s", "r", 1).unwrap());
        a.recovery_scope = None;
        a.text = Some("two".into());
        assert_ne!(hash, a.binding("s", "r", 1).unwrap());
    }
    #[test]
    fn recovery_scope_validation_rejects_empty_oversized_and_nul() {
        let mut a = Action {
            action_id: "a".into(),
            observation_id: "o".into(),
            target_id: "n".into(),
            kind: ActionKind::Press,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            modifiers: None,
            key: None,
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Read,
            approval_id: None,
            recovery_scope: None,
            sensitive: false,
        };
        a.validate().unwrap();
        a.recovery_scope = Some("dismiss_overlay:1".into());
        a.validate().unwrap();
        a.recovery_scope = Some(String::new());
        assert_eq!(a.validate().unwrap_err().code, "invalid_action");
        a.recovery_scope = Some("x".repeat(161));
        assert_eq!(a.validate().unwrap_err().code, "invalid_action");
        a.recovery_scope = Some("dismiss\0overlay:1".into());
        assert_eq!(a.validate().unwrap_err().code, "invalid_action");
    }
    #[test]
    fn state_binding_includes_other_form_values_and_geometry() {
        let mut nodes = vec![node("1", "Confirm"), node("2", "Amount")];
        nodes[1].value = Some("100".into());
        let before = state_fingerprint(&nodes).unwrap();
        nodes[1].value = Some("900".into());
        assert_ne!(before, state_fingerprint(&nodes).unwrap());
        nodes[1].value = Some("100".into());
        nodes[0].bounds = Some(Bounds {
            x: 1.,
            y: 1.,
            width: 10.,
            height: 10.,
        });
        assert_ne!(before, state_fingerprint(&nodes).unwrap());
    }
    #[test]
    fn ancestor_selector_disambiguates_and_bounds_cyclic_ancestry() {
        let mut first = node("1", "Save");
        first.parent = Some("a".into());
        let mut second = node("2", "Save");
        second.parent = Some("b".into());
        let mut a = node("a", "North");
        a.parent = Some("a".into());
        let nodes = vec![first, second, a, node("b", "South")];
        let selected = resolve(
            &nodes,
            &Selector {
                name: Some("Save".into()),
                ancestor_name: Some("North".into()),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(selected.id, "1");
        assert!(
            resolve(
                &nodes,
                &Selector {
                    name: Some("Save".into()),
                    ancestor_name: Some("Missing".into()),
                    ..Default::default()
                }
            )
            .is_err()
        );
    }
    #[test]
    fn generated_handles_do_not_change_semantic_state_binding() {
        let mut nodes = vec![node("n1", "Member ID")];
        nodes[0].handle = NodeHandle::os_path(vec![0, 4]);
        nodes[0].parent = Some("n0".into());
        let before = state_fingerprint(&nodes).unwrap();
        nodes[0].id = "n500".into();
        nodes[0].parent = Some("n499".into());
        assert_eq!(before, state_fingerprint(&nodes).unwrap());
        nodes[0].value = Some("M-1002".into());
        assert_ne!(before, state_fingerprint(&nodes).unwrap());
    }
    #[test]
    fn diagnostic_identifies_fields_without_disclosing_values() {
        let before = vec![node("field", "Private customer name")];
        let mut after = before.clone();
        after[0].value = Some("SECRET-MEMBER".into());
        let difference = state_difference(&before, &after);
        assert!(difference.contains("value"));
        assert!(!difference.contains("SECRET"));
        assert!(!difference.contains("Private"));
    }
    #[test]
    fn linux_x11_input_stamp_round_trips_and_receipt_omits_empty_stamp() {
        let stamp = InputStamp::LinuxX11 {
            idle_time_ms: 420,
            sampled_at_ms: 10_000,
            keyboard_idle_ms: Some(420),
            pointer_idle_ms: Some(900),
            active_counts: [0, 0],
        };
        let encoded = serde_json::to_value(&stamp).unwrap();
        assert_eq!(encoded["kind"], "linux_x11");
        let decoded: InputStamp = serde_json::from_value(encoded).unwrap();
        assert_eq!(decoded, stamp);

        let receipt = Receipt {
            action_id: "act-1".into(),
            delivery: Delivery::Sent,
            dispatched_at_ms: 10_001,
            verified: false,
            pointer_motion: false,
            input_stamp: None,
            script_result: None,
            timings: None,
            readback: None,
        };
        let json = serde_json::to_value(&receipt).unwrap();
        assert!(json.get("input_stamp").is_none());
    }

    #[test]
    fn windows_input_stamp_detects_changes_wraparound_and_redacts_values() {
        let baseline = InputStamp::windows_last_input(u32::MAX);
        baseline.compare_windows(&baseline).unwrap();

        let wrapped = InputStamp::windows_last_input(0);
        let err_wrap = baseline.compare_windows(&wrapped).unwrap_err();
        assert_eq!(err_wrap.code, "external_interaction");
        assert_eq!(err_wrap.delivery, Delivery::NotSent);
        assert!(!err_wrap.message.contains("4294967295"));

        let err_reverse = wrapped.compare_windows(&baseline).unwrap_err();
        assert_eq!(err_reverse.code, "external_interaction");
        assert_eq!(err_reverse.delivery, Delivery::NotSent);

        let a = InputStamp::windows_last_input(123_456_789);
        let b = InputStamp::windows_last_input(987_654_321);
        let err_privacy = a.compare_windows(&b).unwrap_err();
        assert_eq!(err_privacy.code, "external_interaction");
        assert!(!err_privacy.message.contains("123456789"));
        assert!(!err_privacy.message.contains("987654321"));

        let macos = InputStamp::MacosHid { counters: [1; 15] };
        let err_mismatch = a.compare_windows(&macos).unwrap_err();
        assert_eq!(err_mismatch.code, "input_guard_mismatch");
        assert_eq!(err_mismatch.delivery, Delivery::NotSent);
    }

    #[test]
    fn windows_input_stamp_serializes_bounded_tick_and_rejects_unknown_fields() {
        let stamp = InputStamp::windows_last_input(42);
        let json = serde_json::to_string(&stamp).unwrap();
        assert_eq!(
            json,
            r#"{"kind":"windows_last_input","last_input_tick":42}"#
        );
        let roundtrip: InputStamp = serde_json::from_str(&json).unwrap();
        assert_eq!(roundtrip, stamp);
        assert!(
            serde_json::from_str::<InputStamp>(
                r#"{"kind":"windows_last_input","last_input_tick":42,"keycode":65}"#
            )
            .is_err()
        );
    }

    fn rect(x: f64, y: f64, width: f64, height: f64) -> Bounds {
        Bounds {
            x,
            y,
            width,
            height,
        }
    }

    #[test]
    fn unobscured_accepts_disjoint_and_edge_touching_windows_including_negative_origins() {
        let target = rect(-1920.0, 100.0, 800.0, 600.0);
        let above = [
            // Touching right edge
            rect(-1120.0, 100.0, 400.0, 600.0),
            // Touching bottom edge
            rect(-1920.0, 700.0, 800.0, 200.0),
            // Disjoint on primary monitor
            rect(0.0, 0.0, 1280.0, 720.0),
            // Degenerate zero-area window ignored
            rect(-1500.0, 200.0, 0.0, 100.0),
        ];
        check_unobscured(target, above).unwrap();
    }

    #[test]
    fn unobscured_rejects_partial_and_full_overlap_with_not_sent_delivery() {
        let target = rect(100.0, 100.0, 800.0, 600.0);
        let partial = [rect(850.0, 650.0, 200.0, 200.0)];
        let err = check_unobscured(target, partial).unwrap_err();
        assert_eq!(err.code, "window_occluded");
        assert_eq!(err.delivery, Delivery::NotSent);

        let full = [rect(0.0, 0.0, 1920.0, 1080.0)];
        assert_eq!(
            check_unobscured(target, full).unwrap_err().code,
            "window_occluded"
        );
        assert!(rect(-500.0, -300.0, 400.0, 300.0).overlaps(rect(-200.0, -100.0, 300.0, 300.0)));
    }

    #[test]
    fn unobscured_rejects_invalid_target_bounds() {
        let err = check_unobscured(rect(0.0, 0.0, 0.0, 100.0), []).unwrap_err();
        assert_eq!(err.code, "geometry_invalid");
        assert_eq!(err.delivery, Delivery::NotSent);
    }

    #[test]
    fn session_mode_and_dry_run_delivery_serialize_as_snake_case() {
        assert_eq!(SessionMode::default(), SessionMode::Drive);
        assert_eq!(
            serde_json::to_string(&SessionMode::DryRun).unwrap(),
            "\"dry_run\""
        );
        assert_eq!(
            serde_json::to_string(&SessionMode::Background).unwrap(),
            "\"background\""
        );
        assert_eq!(
            serde_json::to_string(&SessionMode::Guide).unwrap(),
            "\"guide\""
        );
        assert_eq!(
            serde_json::to_string(&Delivery::DryRun).unwrap(),
            "\"dry_run\""
        );
        let attach: Attach = serde_json::from_str(r#"{"pid":42}"#).unwrap();
        assert_eq!(attach.mode, SessionMode::Drive);
        let attach_bg: Attach = serde_json::from_str(r#"{"pid":42,"mode":"background"}"#).unwrap();
        assert_eq!(attach_bg.mode, SessionMode::Background);
    }

    #[test]
    fn modes_admit_only_what_they_can_do() {
        let semantic = ResolvedTarget::Semantic {
            node: Node::default(),
        };
        let code =
            |mode: SessionMode, target: &ResolvedTarget| mode.admit(target).map_err(|e| e.code);
        for mode in [
            SessionMode::Drive,
            SessionMode::DryRun,
            SessionMode::Background,
        ] {
            code(mode, &semantic).unwrap();
        }
        assert_eq!(
            code(SessionMode::Guide, &semantic).unwrap_err(),
            "mode_violation"
        );
        let visual: ResolvedTarget = serde_json::from_value(serde_json::json!({
            "kind": "visual",
            "visual": {
                "target_id": "v", "anchor_sha256": "",
                "matched": {"x": 0, "y": 0, "width": 8, "height": 8},
                "screen_bounds": {"x": 0.0, "y": 0.0, "width": 8.0, "height": 8.0}
            }
        }))
        .unwrap();
        code(SessionMode::DryRun, &visual).unwrap();
        assert_eq!(
            code(SessionMode::Background, &visual).unwrap_err(),
            "foreground_mismatch"
        );
    }

    #[test]
    fn background_typing_appends_and_never_overwrites_what_it_cannot_read() {
        let typed = background_text(Some("Ada".into()), Some(" L")).unwrap();
        assert_eq!(typed, "Ada L");
        assert_eq!(
            background_text(None, Some("x")).unwrap_err().code,
            "foreground_mismatch"
        );
        assert_eq!(
            background_text(Some("a".repeat(MAX_TEXT_BYTES)), Some("x"))
                .unwrap_err()
                .code,
            "attribute_limit"
        );
    }

    #[test]
    fn key_chord_validation_enforces_normalized_tokens_and_exclusive_fields() {
        let base = Action {
            action_id: "chord-1".into(),
            observation_id: "obs-1".into(),
            target_id: "node-0".into(),
            kind: ActionKind::KeyChord,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            modifiers: Some(vec!["ctrl".into(), "shift".into()]),
            key: Some("tab".into()),
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Read,
            approval_id: None,
            recovery_scope: None,
            sensitive: false,
        };
        base.validate().unwrap();
        let serialized = serde_json::to_string(&base).unwrap();
        assert!(serialized.contains("\"kind\":\"key_chord\""));

        let mut no_mods = base.clone();
        no_mods.modifiers = None;
        no_mods.key = Some("escape".into());
        no_mods.validate().unwrap();

        let mut missing_key = base.clone();
        missing_key.key = None;
        assert_eq!(missing_key.validate().unwrap_err().code, "invalid_action");

        let mut bad_mod = base.clone();
        bad_mod.modifiers = Some(vec!["cmd".into()]);
        assert_eq!(bad_mod.validate().unwrap_err().code, "invalid_action");

        let mut dup_mod = base.clone();
        dup_mod.modifiers = Some(vec!["ctrl".into(), "ctrl".into()]);
        assert_eq!(dup_mod.validate().unwrap_err().code, "invalid_action");

        let mut bad_key = base.clone();
        bad_key.key = Some("F99".into());
        assert_eq!(bad_key.validate().unwrap_err().code, "invalid_action");

        let mut stray_text = base.clone();
        stray_text.text = Some("nope".into());
        assert_eq!(stray_text.validate().unwrap_err().code, "invalid_action");

        let mut wrong_kind = base.clone();
        wrong_kind.kind = ActionKind::Press;
        assert_eq!(wrong_kind.validate().unwrap_err().code, "invalid_action");
    }
    #[test]
    fn surface_variants_round_trip_and_check_identity() {
        let os = Surface::from(Window {
            pid: 42,
            window_id: 7,
            title: "Bank".into(),
            process_identity: "42:1:2:/bin/bank".into(),
            bounds: Bounds {
                x: 10.0,
                y: 20.0,
                width: 800.0,
                height: 600.0,
            },
            foreground: true,
            scale: 2.0,
        });
        let dom = Surface::DomFrame {
            origin: "https://bank.example".into(),
            frame_id: "frame-main".into(),
            title: "Transfer".into(),
            url: Some("https://bank.example/transfer".into()),
            bounds: None,
            scale: None,
        };
        let script = Surface::ScriptContext {
            runtime: "node".into(),
            context_id: "ctx-1".into(),
            title: "ledger-sync".into(),
        };
        for (surface, expected_kind, requires_shot) in [
            (&os, "os_window", true),
            (&dom, "dom_frame", false),
            (&script, "script_context", false),
        ] {
            let value = serde_json::to_value(surface).unwrap();
            assert_eq!(value["kind"], expected_kind);
            let decoded: Surface = serde_json::from_value(value).unwrap();
            assert_eq!(&decoded, surface);
            assert!(decoded.valid_identity());
            assert!(decoded.same_identity(surface));
            assert_eq!(decoded.requires_screenshot(), requires_shot);
        }
        assert!(!os.same_identity(&dom));
        assert!(!dom.same_identity(&script));
        assert!(
            !Surface::DomFrame {
                origin: String::new(),
                frame_id: "f".into(),
                title: String::new(),
                url: None,
                bounds: None,
                scale: None,
            }
            .valid_identity()
        );
        assert!(
            !Surface::ScriptContext {
                runtime: "node".into(),
                context_id: String::new(),
                title: String::new(),
            }
            .valid_identity()
        );
    }
    #[test]
    fn observation_omits_screenshot_for_non_visual_surfaces() {
        let obs = Observation {
            observation_id: "obs-dom-1".into(),
            epoch: 1,
            captured_at_ms: 100,
            tree_at_ms: 90,
            surface: Surface::DomFrame {
                origin: "https://bank.example".into(),
                frame_id: "main".into(),
                title: "Dashboard".into(),
                url: None,
                bounds: None,
                scale: None,
            },
            nodes: vec![Node {
                id: "n0".into(),
                role: "button".into(),
                name: "Submit".into(),
                value: None,
                identifier: Some("submit-btn".into()),
                parent: None,
                bounds: None,
                enabled: true,
                editable: false,
                actions: vec!["press".into()],
                handle: NodeHandle::dom_backend_id(9001),
                ..Node::default()
            }],
            complete: true,
            ..Observation::default()
        };
        let encoded = serde_json::to_value(&obs).unwrap();
        assert!(encoded.get("screenshot").is_none());
        assert_eq!(encoded["surface"]["kind"], "dom_frame");
        assert_eq!(encoded["nodes"][0]["handle"]["kind"], "dom_backend_id");
        assert_eq!(encoded["nodes"][0]["handle"]["backend_id"], 9001);
        let decoded: Observation = serde_json::from_value(encoded).unwrap();
        assert!(decoded.screenshot.is_none());
        assert_eq!(decoded.nodes[0].handle, NodeHandle::dom_backend_id(9001));
    }
    #[test]
    fn dom_fingerprint_and_target_matching_survive_sibling_order_shift() {
        let mut a = node("n0", "Cancel");
        a.handle = NodeHandle::dom_backend_id(101);
        let mut b = node("n1", "Submit");
        b.handle = NodeHandle::dom_backend_id(202);
        let before = vec![a.clone(), b.clone()];
        let fp_before = state_fingerprint(&before).unwrap();

        // Sibling nodes shift order and get new ephemeral IDs while keeping backend IDs.
        let mut b_reordered = b.clone();
        b_reordered.id = "n0".into();
        let mut a_reordered = a.clone();
        a_reordered.id = "n1".into();
        let after = vec![b_reordered.clone(), a_reordered];
        let fp_after = state_fingerprint(&after).unwrap();

        assert_eq!(fp_before, fp_after);
        assert!(same_target(&b, &b_reordered));

        // Changing backend ID breaks target matching.
        let mut wrong_handle = b_reordered;
        wrong_handle.handle = NodeHandle::dom_backend_id(999);
        assert!(!same_target(&b, &wrong_handle));
    }
    #[test]
    fn script_key_handle_never_leaks_into_state_difference() {
        let mut before = node("n0", "Secret step");
        before.handle = NodeHandle::script_key("acct-SECRET-TOKEN-42");
        let mut after = before.clone();
        after.value = Some("SECRET-VALUE-99".into());
        let diff = state_difference(&[before], &[after]);
        assert!(diff.contains("script_key:"));
        assert!(diff.contains("value"));
        assert!(!diff.contains("SECRET-TOKEN-42"));
        assert!(!diff.contains("SECRET-VALUE-99"));
    }
    #[test]
    fn observation_and_receipt_timings_roundtrip_and_omit_when_absent() {
        let obs_without = Observation {
            observation_id: "obs-1".into(),
            complete: true,
            ..Observation::default()
        };
        let raw_without = serde_json::to_string(&obs_without).unwrap();
        assert!(!raw_without.contains("timings"));
        let decoded_without: Observation = serde_json::from_str(&raw_without).unwrap();
        assert_eq!(decoded_without.timings, None);

        let mut obs_with = obs_without;
        obs_with.timings = Some(ObservationTimings {
            worker_spawn_ms: Some(12),
            tree_walk_1_ms: Some(34),
            settle_pause_ms: Some(150),
            screenshot_capture_ms: Some(25),
            tree_walk_2_ms: Some(0),
            sanitize_frame_ms: Some(7),
            resolve_ms: Some(3),
        });
        let raw_with = serde_json::to_string(&obs_with).unwrap();
        assert!(raw_with.contains("\"tree_walk_2_ms\":0"));
        let decoded_with: Observation = serde_json::from_str(&raw_with).unwrap();
        assert_eq!(decoded_with.timings, obs_with.timings);

        let receipt_without = Receipt {
            action_id: "act-1".into(),
            delivery: Delivery::Sent,
            dispatched_at_ms: 200,
            verified: false,
            pointer_motion: false,
            input_stamp: None,
            script_result: None,
            timings: None,
            readback: None,
        };
        let raw_r_without = serde_json::to_string(&receipt_without).unwrap();
        assert!(!raw_r_without.contains("timings"));
        let decoded_r_without: Receipt = serde_json::from_str(&raw_r_without).unwrap();
        assert_eq!(decoded_r_without.timings, None);

        let mut receipt_with = receipt_without;
        receipt_with.timings = Some(ReceiptTimings {
            worker_spawn_ms: Some(10),
            dispatch_ms: Some(18),
        });
        let raw_r_with = serde_json::to_string(&receipt_with).unwrap();
        let decoded_r_with: Receipt = serde_json::from_str(&raw_r_with).unwrap();
        assert_eq!(decoded_r_with.timings, receipt_with.timings);
    }

    #[test]
    fn guide_ops_allowlist_blocks_mutating_operations() {
        for op in [
            "observe",
            "resolve",
            "resolve_target",
            "overlay",
            "pause",
            "resume",
            "detach",
            "cancel",
        ] {
            assert!(is_guide_op(op), "expected {op} allowed in guide mode");
        }
        for op in ["act", "human_act", "approve", "focus"] {
            assert!(!is_guide_op(op), "expected {op} blocked in guide mode");
        }
    }

    #[test]
    fn native_path_selector_resolves_uniquely_and_disambiguates() {
        let mut first = node("n1", "Submit");
        first.handle = NodeHandle::os_path(vec![0, 1, 2]);
        let mut second = node("n2", "Submit");
        second.handle = NodeHandle::os_path(vec![0, 1, 3]);
        let nodes = vec![first, second];

        let selected = resolve(
            &nodes,
            &Selector {
                native_path: Some(vec![0, 1, 3]),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(selected.id, "n2");

        let missing = resolve(
            &nodes,
            &Selector {
                native_path: Some(vec![0, 9, 9]),
                ..Default::default()
            },
        )
        .unwrap_err();
        assert_eq!(missing.code, "target_missing");

        let empty_path = Selector {
            native_path: Some(vec![]),
            ..Default::default()
        };
        assert_eq!(empty_path.validate().unwrap_err().code, "invalid_selector");
    }

    #[test]
    fn backend_selector_envelope_validates_and_fails_closed_on_desktop() {
        let mut fields = std::collections::BTreeMap::new();
        fields.insert("data-testid".into(), "search-btn".into());
        let sel = Selector {
            backend: Some(BackendSelector {
                kind: "dom".into(),
                locator: Some("button[data-testid='search-btn']".into()),
                fields,
            }),
            ..Default::default()
        };
        sel.validate().unwrap();
        let err = resolve(&[node("n1", "Search")], &sel).unwrap_err();
        assert_eq!(err.code, "unsupported_backend");
        // A name beside it does not make the backend part optional.
        let named = Selector {
            name: Some("Search".into()),
            ..sel
        };
        let err = resolve(&[node("n1", "Search")], &named).unwrap_err();
        assert_eq!(err.code, "unsupported_backend");
    }
}
