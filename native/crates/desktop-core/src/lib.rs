//! Versioned native desktop contracts. Platform handles never cross this boundary.
mod capture_flow;
mod readback;
mod visual;
pub use capture_flow::{
    BracketedObservation, CaptureSource, OBSERVE_SETTLE_MS, SettlePolicy, TreeRead,
    observe_bracketed, settle_attach,
};
pub use readback::{
    ActionReadback, READBACK_POLL_INTERVAL_MS, READBACK_WINDOW_MS, ReadbackSource,
    evaluate_readback_snapshot, has_active_menu_layer, poll_action_readback,
};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    io::{BufRead, Write},
    time::{Instant, SystemTime, UNIX_EPOCH},
};
pub use visual::{
    PixelPoint, PixelRect, ResolvedTarget, VisualAnchor, VisualMatch, resolve_visual,
    revalidate_visual,
};

pub const PROTOCOL_VERSION: u32 = 1;
pub const MAX_WORKER_REQUEST_BYTES: usize = 21 * 1024 * 1024;
pub const MAX_REQUEST_BYTES: usize = 256 * 1024;
pub const MAX_RESPONSE_BYTES: usize = 20 * 1024 * 1024;
pub const MAX_NODES: usize = 2_000;
pub const MAX_DEPTH: usize = 40;
pub const MAX_TEXT_BYTES: usize = 8_192;
pub const MAX_IMAGE_PIXELS: usize = 8_000_000;

/// Serde helper: omit a recorded flag from the wire when nothing was recorded.
fn is_false(value: &bool) -> bool {
    !*value
}

/// Lowercase hex SHA-256, the form every binding, fingerprint and visual digest
/// carries on the wire. digest 0.11's output array has no `LowerHex`, so this is
/// the one place that spells it.
pub(crate) fn sha256_hex(bytes: impl AsRef<[u8]>) -> String {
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
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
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

#[derive(Debug, Clone, Serialize, Deserialize)]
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
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub toggle_state: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub focused: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub secure: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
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

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum InputStamp {
    MacosHid { counters: [u32; 15] },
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

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Observation {
    pub observation_id: String,
    pub epoch: u64,
    pub captured_at_ms: u64,
    pub tree_at_ms: u64,
    pub surface: Surface,
    pub nodes: Vec<Node>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub screenshot: Option<Screenshot>,
    pub complete: bool,
    /// Private helper/broker admission state; removed from public observations.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_stamp: Option<InputStamp>,
    /// Bare pointer motion by a person was seen between admission and this
    /// point. Recorded so evidence shows someone was present at the machine;
    /// input that can change application state is refused rather than recorded
    /// here. Always false where no hardware admission guard exists.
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
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timings: Option<ObservationTimings>,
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
    // Even beside a name: matching only the part of a selector that this resolver
    // understands would claim an element its author did not describe.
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
                .is_some_and(|p| node.handle != NodeHandle::os_path(p.clone()))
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

#[derive(Debug, Clone, Serialize, Deserialize)]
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
}

/// Non-mutating broker operations allowed on a guide-mode session. `resume` only
/// lifts a pause: without it a paused guide run could never continue, and it
/// grants nothing, because every operation that acts stays off this list.
pub const GUIDE_OPS: &[&str] = &[
    "observe",
    "resolve",
    "resolve_target",
    "overlay",
    "pause",
    "resume",
    "detach",
    "cancel",
];

/// Returns true iff `op` is permitted on a guide-mode session.
pub fn is_guide_op(op: &str) -> bool {
    GUIDE_OPS.contains(&op)
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum OverlayVerb {
    Highlight,
    Pointer,
    Callout,
    Clear,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct OverlayCommand {
    pub action_id: String,
    #[serde(default)]
    pub observation_id: Option<String>,
    pub verb: OverlayVerb,
    #[serde(default)]
    pub bounds: Option<Bounds>,
    #[serde(default)]
    pub x: Option<f64>,
    #[serde(default)]
    pub y: Option<f64>,
    #[serde(default)]
    pub label: Option<String>,
    #[serde(default)]
    pub color: Option<String>,
    #[serde(default)]
    pub duration_ms: Option<u64>,
}

impl OverlayCommand {
    pub fn validate(&self) -> Result<()> {
        if self.action_id.is_empty() || self.action_id.len() > 160 || self.action_id.contains('\0')
        {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay action_id must be nonempty, bounded, and contain no NUL",
            ));
        }
        if self
            .observation_id
            .as_deref()
            .is_some_and(|s| s.len() > 160 || s.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay observation_id must be bounded and contain no NUL",
            ));
        }
        if self
            .label
            .as_deref()
            .is_some_and(|s| s.len() > 1024 || s.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay label must be bounded and contain no NUL",
            ));
        }
        if self
            .color
            .as_deref()
            .is_some_and(|s| s.len() > 32 || s.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay color must be bounded and contain no NUL",
            ));
        }
        if let Some(b) = self.bounds
            && !b.valid()
        {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay bounds must be finite with positive width and height",
            ));
        }
        if self.x.is_some() != self.y.is_some() {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay x and y coordinates must be provided together",
            ));
        }
        if self.x.is_some_and(|v| !v.is_finite()) || self.y.is_some_and(|v| !v.is_finite()) {
            return Err(DesktopError::new(
                "invalid_overlay",
                "Overlay coordinates must be finite",
            ));
        }
        match self.verb {
            OverlayVerb::Highlight => {
                if self.bounds.is_none() {
                    return Err(DesktopError::new(
                        "invalid_overlay",
                        "Highlight overlay requires valid bounds",
                    ));
                }
            }
            OverlayVerb::Pointer => {
                if self.x.is_none() && self.bounds.is_none() {
                    return Err(DesktopError::new(
                        "invalid_overlay",
                        "Pointer overlay requires coordinates or bounds",
                    ));
                }
            }
            OverlayVerb::Callout => {
                if self.label.as_deref().is_none_or(|s| s.trim().is_empty()) {
                    return Err(DesktopError::new(
                        "invalid_overlay",
                        "Callout overlay requires a non-empty label",
                    ));
                }
                if self.bounds.is_none() && self.x.is_none() {
                    return Err(DesktopError::new(
                        "invalid_overlay",
                        "Callout overlay requires bounds or coordinates",
                    ));
                }
            }
            OverlayVerb::Clear => {}
        }
        Ok(())
    }

    /// The box to draw in screen coordinates, or `None` when clearing. A pointer
    /// prefers its exact point; anything else prefers the bounds it names.
    pub fn frame(&self) -> Option<Bounds> {
        const POINT_BOX: f64 = 24.0;
        let point = self.x.zip(self.y).map(|(x, y)| Bounds {
            x: x - POINT_BOX / 2.0,
            y: y - POINT_BOX / 2.0,
            width: POINT_BOX,
            height: POINT_BOX,
        });
        match self.verb {
            OverlayVerb::Clear => None,
            OverlayVerb::Pointer => point.or(self.bounds),
            OverlayVerb::Highlight | OverlayVerb::Callout => self.bounds.or(point),
        }
    }

    /// The requested `#RRGGBB` tint, or the default amber.
    pub fn rgb(&self) -> [u8; 3] {
        self.color
            .as_deref()
            .and_then(|s| s.strip_prefix('#'))
            .filter(|s| s.len() == 6 && s.bytes().all(|b| b.is_ascii_hexdigit()))
            .and_then(|s| u32::from_str_radix(s, 16).ok())
            .map_or([0xFF, 0xB3, 0x00], |v| {
                let [_, r, g, b] = v.to_be_bytes();
                [r, g, b]
            })
    }
}

/// What a native overlay window has to put on screen.
#[derive(Debug, Clone, PartialEq)]
pub struct OverlayFrame {
    pub bounds: Bounds,
    pub label: String,
    pub rgb: [u8; 3],
}

/// Where an overlay window and its two parts go: the box always exactly on the
/// target, the label wherever the screen has room for it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct OverlayLayout {
    /// Screen position and size of the window that holds both parts.
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
    /// Offsets of the box and the label from the top of that window.
    pub box_y: i32,
    pub label_y: i32,
    pub box_height: i32,
}

impl OverlayFrame {
    /// Lays the label out above the target, below it when the screen between
    /// `screen_top` and `screen_bottom` ends first, and over its upper edge when
    /// neither side has room. The screen's top is negative on a monitor placed
    /// above the primary one.
    pub fn layout(&self, label_height: i32, screen_top: i32, screen_bottom: i32) -> OverlayLayout {
        let label_height = if self.label.is_empty() {
            0
        } else {
            label_height
        };
        let top = self.bounds.y.round() as i32;
        let box_height = (self.bounds.height.round() as i32).max(4);
        let above = top.saturating_sub(label_height) >= screen_top;
        let below = top.saturating_add(box_height).saturating_add(label_height) <= screen_bottom;
        let (y, height, box_y, label_y) = if above {
            let y = top.saturating_sub(label_height);
            (y, box_height.saturating_add(label_height), label_height, 0)
        } else if below {
            (top, box_height.saturating_add(label_height), 0, box_height)
        } else {
            (top, box_height.max(label_height), 0, 0)
        };
        OverlayLayout {
            x: self.bounds.x.round() as i32,
            y,
            width: (self.bounds.width.round() as i32).max(4),
            height,
            box_y,
            label_y,
            box_height,
        }
    }
}

/// Serves overlay commands, one JSON line each, until the broker closes `input`.
/// `render` shows a frame in place of the previous one, or removes it for `None`.
pub fn serve_overlays(
    input: impl BufRead,
    mut output: impl Write,
    mut render: impl FnMut(Option<OverlayFrame>) -> Result<()>,
) -> Result<()> {
    for line in input.lines() {
        let line = line.map_err(|e| DesktopError::new("transport", e.to_string()))?;
        let shown = serde_json::from_str::<OverlayCommand>(&line)
            .map_err(|e| DesktopError::new("invalid_overlay", e.to_string()))
            .and_then(|command| {
                command.validate()?;
                render(command.frame().map(|bounds| OverlayFrame {
                    bounds,
                    rgb: command.rgb(),
                    label: command.label.unwrap_or_default(),
                }))
            });
        let reply = match shown {
            Ok(()) => Response::success("overlay", serde_json::json!({"rendered": true})),
            Err(e) => Response::failure("overlay", e),
        };
        let mut bytes = serde_json::to_vec(&reply)
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
        bytes.push(b'\n');
        output
            .write_all(&bytes)
            .and_then(|()| output.flush())
            .map_err(|e| DesktopError::new("transport", e.to_string()))?;
    }
    render(None)
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OverlayReceipt {
    pub action_id: String,
    pub verb: OverlayVerb,
    pub rendered: bool,
    pub click_through: bool,
    pub focus_preserved: bool,
    pub dispatched_at_ms: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ActionKind {
    Press,
    SetValue,
    TypeText,
    Click,
    Scroll,
    KeyChord,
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

/// Returns true if `token` is a canonical lowercase modifier token.
pub fn is_valid_modifier_token(token: &str) -> bool {
    matches!(token, "ctrl" | "alt" | "shift" | "meta")
}

/// Returns true if `token` is a canonical lowercase key token.
pub fn is_valid_key_token(token: &str) -> bool {
    if token.len() == 1 {
        let b = token.as_bytes()[0];
        return b.is_ascii_lowercase()
            || b.is_ascii_digit()
            || matches!(
                b,
                b'+' | b'-' | b'=' | b'[' | b']' | b'\\' | b';' | b'\'' | b',' | b'.' | b'/' | b'`'
            );
    }
    matches!(
        token,
        "enter"
            | "tab"
            | "escape"
            | "space"
            | "backspace"
            | "delete"
            | "up"
            | "down"
            | "left"
            | "right"
            | "home"
            | "end"
            | "page_up"
            | "page_down"
            | "f1"
            | "f2"
            | "f3"
            | "f4"
            | "f5"
            | "f6"
            | "f7"
            | "f8"
            | "f9"
            | "f10"
            | "f11"
            | "f12"
    )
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
            let Some(key) = self.key.as_deref() else {
                return Err(DesktopError::new(
                    "invalid_action",
                    "Key chord requires a normalized key token",
                ));
            };
            if !is_valid_key_token(key) {
                return Err(DesktopError::new(
                    "invalid_action",
                    "Key chord key token is not valid or normalized",
                ));
            }
            if let Some(mods) = &self.modifiers {
                if mods.len() > 4 {
                    return Err(DesktopError::new(
                        "invalid_action",
                        "Key chord supports at most 4 modifiers",
                    ));
                }
                for (i, m) in mods.iter().enumerate() {
                    if !is_valid_modifier_token(m) {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "Key chord modifier token is not valid or normalized",
                        ));
                    }
                    if mods[..i].iter().any(|prev| prev == m) {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "Key chord modifiers must not repeat",
                        ));
                    }
                }
            }
        } else if self.key.is_some() || self.modifiers.as_ref().is_some_and(|m| !m.is_empty()) {
            return Err(DesktopError::new(
                "invalid_action",
                "Modifiers and key are only valid on key_chord actions",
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
    /// here. Always false where no hardware admission guard exists.
    #[serde(default, skip_serializing_if = "is_false")]
    pub pointer_motion: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timings: Option<ReceiptTimings>,
    /// Structured post-action accessibility readback observed by the native
    /// worker within a bounded window, without an extra screenshot capture.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub readback: Option<ActionReadback>,
}

impl Receipt {
    /// Receipt for an action that was resolved and validated but, because of the
    /// session mode, deliberately not dispatched.
    pub fn dry_run(action: &Action, dispatched_at_ms: u64, pointer_motion: bool) -> Self {
        Self {
            action_id: action.action_id.clone(),
            delivery: Delivery::DryRun,
            dispatched_at_ms,
            verified: false,
            pointer_motion,
            timings: None,
            readback: None,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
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
                &n.toggle_state,
                n.focused,
                n.secure,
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
            if before.toggle_state != after.toggle_state {
                fields.push("toggle_state");
            }
            if before.focused != after.focused {
                fields.push("focused");
            }
            if before.secure != after.secure {
                fields.push("secure");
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
            toggle_state: None,
            focused: false,
            secure: false,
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
                toggle_state: None,
                focused: false,
                secure: false,
            }],
            screenshot: None,
            complete: true,
            input_stamp: None,
            pointer_motion: false,
            truncated_reason: None,
            changed_rect: None,
            verified_t: None,
            heartbeat: false,
            timings: None,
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
            epoch: 1,
            captured_at_ms: 100,
            tree_at_ms: 90,
            surface: Surface::from(Window {
                pid: 1,
                window_id: 2,
                title: "Bank".into(),
                process_identity: "1:0:0:/bin/bank".into(),
                bounds: Bounds::default(),
                foreground: true,
                scale: 1.0,
            }),
            nodes: vec![],
            screenshot: Some(Screenshot {
                mime_type: "image/png".into(),
                base64: "AAAA".into(),
                width: 10,
                height: 10,
                delta_rect: None,
            }),
            complete: true,
            input_stamp: None,
            pointer_motion: false,
            truncated_reason: None,
            changed_rect: None,
            verified_t: None,
            heartbeat: false,
            timings: None,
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
        for op in ["act", "human_act", "approve", "focus", "attach"] {
            assert!(!is_guide_op(op), "expected {op} blocked in guide mode");
        }
    }
    #[test]
    fn overlay_command_validation_enforces_verb_contracts() {
        let valid_bounds = Bounds {
            x: 10.0,
            y: 20.0,
            width: 80.0,
            height: 30.0,
        };
        let highlight = OverlayCommand {
            action_id: "ov-1".into(),
            observation_id: None,
            verb: OverlayVerb::Highlight,
            bounds: Some(valid_bounds),
            x: None,
            y: None,
            label: Some("Search".into()),
            color: None,
            duration_ms: Some(1500),
        };
        assert!(highlight.validate().is_ok());
        let missing_bounds = OverlayCommand {
            bounds: None,
            ..highlight.clone()
        };
        assert_eq!(
            missing_bounds.validate().unwrap_err().code,
            "invalid_overlay"
        );
        for bad in [
            OverlayCommand {
                bounds: Some(Bounds {
                    width: 0.0,
                    ..valid_bounds
                }),
                ..highlight.clone()
            },
            OverlayCommand {
                label: Some("Click\0Submit".into()),
                ..highlight.clone()
            },
        ] {
            assert_eq!(bad.validate().unwrap_err().code, "invalid_overlay");
        }
        let empty_callout = OverlayCommand {
            verb: OverlayVerb::Callout,
            label: Some("   ".into()),
            ..highlight.clone()
        };
        assert_eq!(
            empty_callout.validate().unwrap_err().code,
            "invalid_overlay"
        );
        let clear = OverlayCommand {
            action_id: "ov-2".into(),
            observation_id: None,
            verb: OverlayVerb::Clear,
            bounds: None,
            x: None,
            y: None,
            label: None,
            color: None,
            duration_ms: None,
        };
        assert!(clear.validate().is_ok());
    }
    #[test]
    fn overlay_box_stays_on_its_target_wherever_the_label_goes() {
        let frame = |y: f64, height: f64, label: &str| OverlayFrame {
            bounds: Bounds {
                x: 40.0,
                y,
                width: 200.0,
                height,
            },
            label: label.into(),
            rgb: [0, 0, 0],
        };
        for (y, height, top, bottom) in [
            (300.0, 30.0, 0, 1080),
            (4.0, 30.0, 0, 1080),
            (0.0, 1080.0, 0, 1080),
            // A monitor above the primary one.
            (-900.0, 30.0, -1080, 0),
            (-1078.0, 30.0, -1080, 0),
        ] {
            let layout = frame(y, height, "Click here").layout(22, top, bottom);
            assert_eq!(layout.y + layout.box_y, y as i32, "box at {y}");
            assert_eq!(layout.box_height, height as i32);
            let label = layout.y + layout.label_y;
            assert!(label >= top && label + 22 <= bottom, "label at {label}");
            assert!(layout.label_y + 22 <= layout.height);
            assert!(layout.box_y + layout.box_height <= layout.height);
        }
        let plain = frame(4.0, 30.0, "").layout(22, 0, 1080);
        assert_eq!((plain.y, plain.height, plain.box_y), (4, 30, 0));
    }

    #[test]
    fn overlay_worker_renders_replaces_and_clears() {
        let lines = [
            r##"{"action_id":"a","verb":"pointer","x":50,"y":60,"color":"#2563EB"}"##,
            r#"{"action_id":"b","verb":"callout","bounds":{"x":1,"y":2,"width":3,"height":4},"label":"Here","color":"teal"}"#,
            r#"{"action_id":"c","verb":"clear"}"#,
            r#"{"overlay":null}"#,
        ];
        let mut frames = Vec::new();
        let mut out = Vec::new();
        serve_overlays(lines.join("\n").as_bytes(), &mut out, |frame| {
            frames.push(frame);
            Ok(())
        })
        .unwrap();
        let first = frames[0].as_ref().unwrap();
        assert_eq!(first.rgb, [0x25, 0x63, 0xEB]);
        assert!(first.bounds.contains(50.0, 60.0));
        let second = frames[1].as_ref().unwrap();
        assert_eq!((second.bounds.x, second.label.as_str()), (1.0, "Here"));
        assert_eq!(second.rgb, [0xFF, 0xB3, 0x00]);
        // The explicit clear, and the one that follows the broker closing the pipe.
        assert_eq!(frames[2..], [None, None]);
        let replies: Vec<Response> = String::from_utf8(out)
            .unwrap()
            .lines()
            .map(|l| serde_json::from_str(l).unwrap())
            .collect();
        assert_eq!(
            replies.iter().map(|r| r.ok).collect::<Vec<_>>(),
            [true, true, true, false]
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
            sensitive: false,
            effect: Effect::Read,
            approval_id: None,
            recovery_scope: None,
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
        let mixed = Selector {
            name: Some("Search".into()),
            ..sel
        };
        let err = resolve(&[node("n1", "Search")], &mixed).unwrap_err();
        assert_eq!(err.code, "unsupported_backend");
    }
}
