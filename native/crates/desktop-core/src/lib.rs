//! Versioned native desktop contracts. Platform handles never cross this boundary.
mod capture_flow;
mod sandbox_io;
mod visual;
pub use capture_flow::{
    BracketedObservation, CaptureSource, OBSERVE_SETTLE_MS, SettlePolicy, TreeRead,
    observe_bracketed, settle_attach,
};
pub use sandbox_io::{
    StreamCapture, capture_bounded_stream, collect_sandboxed_child, detect_sandbox_violations,
    resolve_script_invocation,
};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::time::{SystemTime, UNIX_EPOCH};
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
pub const MAX_SCRIPT_ARGS: usize = 64;
pub const DEFAULT_SCRIPT_TIMEOUT_MS: u64 = 5_000;
pub const MAX_SCRIPT_TIMEOUT_MS: u64 = 60_000;
pub const MAX_SANDBOX_ENTRIES: usize = 128;

/// Path segments denied by default across every OS sandbox backend to protect
/// Jarvis local state, DevCouncil state, and operator credentials.
pub const DEFAULT_DENIED_PATH_SEGMENTS: &[&str] = &[
    ".local",
    ".devcouncil",
    ".ssh",
    ".aws",
    ".gnupg",
    ".kube",
    ".netrc",
    ".npmrc",
    ".pypirc",
    ".git-credentials",
    ".env",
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

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Delivery {
    NotSent,
    Sent,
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

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Window {
    pub pid: u32,
    pub window_id: u64,
    pub title: String,
    pub process_identity: String,
    pub bounds: Bounds,
    pub foreground: bool,
    pub scale: f64,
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
    pub native_path: Vec<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Screenshot {
    pub mime_type: String,
    pub base64: String,
    pub width: u32,
    pub height: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum InputStamp {
    MacosHid { counters: [u32; 15] },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Observation {
    pub observation_id: String,
    pub epoch: u64,
    pub captured_at_ms: u64,
    pub tree_at_ms: u64,
    pub window: Window,
    pub nodes: Vec<Node>,
    pub screenshot: Screenshot,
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
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
#[serde(deny_unknown_fields)]
pub struct Selector {
    pub role: Option<String>,
    pub name: Option<String>,
    pub identifier: Option<String>,
    pub ancestor_name: Option<String>,
    pub visual: Option<VisualAnchor>,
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
            {
                return Err(DesktopError::new(
                    "invalid_selector",
                    "Visual and semantic selectors are mutually exclusive",
                ));
            }
            return anchor.validate();
        }
        if self.name.is_none() && self.identifier.is_none() {
            return Err(DesktopError::new(
                "invalid_selector",
                "An exact name or identifier is required",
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
    let matches = |node: &&Node| {
        if selector.role.as_ref().is_some_and(|s| &node.role != s)
            || selector.name.as_ref().is_some_and(|s| &node.name != s)
            || selector
                .identifier
                .as_ref()
                .is_some_and(|s| node.identifier.as_ref() != Some(s))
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

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(rename_all = "snake_case")]
pub enum NetworkEgressMode {
    #[default]
    DenyAll,
    Allowlist,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct NetworkEgressRule {
    pub host: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub port: Option<u16>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scheme: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(deny_unknown_fields)]
pub struct SandboxManifest {
    #[serde(default)]
    pub read_paths: Vec<String>,
    #[serde(default)]
    pub write_paths: Vec<String>,
    #[serde(default)]
    pub allowed_binaries: Vec<String>,
    #[serde(default)]
    pub network_mode: NetworkEgressMode,
    #[serde(default)]
    pub network_egress: Vec<NetworkEgressRule>,
    #[serde(default)]
    pub denied_paths: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_timeout_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_output_bytes: Option<usize>,
}

fn path_has_traversal(path: &str) -> bool {
    path.split(['/', '\\']).any(|seg| seg == "..")
}

fn path_hits_default_denied(path: &str) -> bool {
    path.split(['/', '\\']).any(|seg| {
        DEFAULT_DENIED_PATH_SEGMENTS
            .iter()
            .any(|denied| seg.eq_ignore_ascii_case(denied))
    })
}

fn validate_sandbox_path(path: &str, label: &str, reject_default_denied: bool) -> Result<()> {
    if path.trim().is_empty() || path.len() > MAX_TEXT_BYTES || path.contains('\0') {
        return Err(DesktopError::new(
            "invalid_sandbox",
            format!("{label} must be nonempty, bounded, and contain no NUL"),
        ));
    }
    if path_has_traversal(path) {
        return Err(DesktopError::new(
            "invalid_sandbox",
            format!("{label} must not contain path traversal segments"),
        ));
    }
    if reject_default_denied && path_hits_default_denied(path) {
        return Err(DesktopError::new(
            "invalid_sandbox",
            format!("{label} targets a default-denied state or credential path"),
        ));
    }
    Ok(())
}

impl SandboxManifest {
    pub fn validate(&self) -> Result<()> {
        if self.read_paths.len() > MAX_SANDBOX_ENTRIES
            || self.write_paths.len() > MAX_SANDBOX_ENTRIES
            || self.allowed_binaries.len() > MAX_SANDBOX_ENTRIES
            || self.network_egress.len() > MAX_SANDBOX_ENTRIES
            || self.denied_paths.len() > MAX_SANDBOX_ENTRIES
        {
            return Err(DesktopError::new(
                "invalid_sandbox",
                "Sandbox manifest exceeds entry limit",
            ));
        }
        for p in &self.read_paths {
            validate_sandbox_path(p, "Sandbox read_path", true)?;
        }
        for p in &self.write_paths {
            validate_sandbox_path(p, "Sandbox write_path", true)?;
        }
        for p in &self.denied_paths {
            validate_sandbox_path(p, "Sandbox denied_path", false)?;
        }
        for b in &self.allowed_binaries {
            validate_sandbox_path(b, "Sandbox allowed_binary", true)?;
        }
        match self.network_mode {
            NetworkEgressMode::DenyAll => {
                if !self.network_egress.is_empty() {
                    return Err(DesktopError::new(
                        "invalid_sandbox",
                        "network_egress rules require network_mode=allowlist",
                    ));
                }
            }
            NetworkEgressMode::Allowlist => {
                if self.network_egress.is_empty() {
                    return Err(DesktopError::new(
                        "invalid_sandbox",
                        "network_mode=allowlist requires at least one network_egress rule",
                    ));
                }
                for rule in &self.network_egress {
                    if rule.host.trim().is_empty()
                        || rule.host.len() > MAX_TEXT_BYTES
                        || rule.host.contains('\0')
                        || rule.host.chars().any(char::is_whitespace)
                    {
                        return Err(DesktopError::new(
                            "invalid_sandbox",
                            "Network egress host must be nonempty, bounded, and contain no whitespace or NUL",
                        ));
                    }
                    if let Some(scheme) = &rule.scheme
                        && !matches!(scheme.as_str(), "http" | "https")
                    {
                        return Err(DesktopError::new(
                            "invalid_sandbox",
                            "Network egress scheme must be http or https",
                        ));
                    }
                }
            }
        }
        if let Some(timeout) = self.max_timeout_ms
            && (timeout == 0 || timeout > MAX_SCRIPT_TIMEOUT_MS)
        {
            return Err(DesktopError::new(
                "invalid_sandbox",
                "Sandbox max_timeout_ms must be between 1 and 60000",
            ));
        }
        if let Some(limit) = self.max_output_bytes
            && (limit == 0 || limit > MAX_TEXT_BYTES)
        {
            return Err(DesktopError::new(
                "invalid_sandbox",
                "Sandbox max_output_bytes must be between 1 and MAX_TEXT_BYTES",
            ));
        }
        Ok(())
    }

    pub fn effective_timeout_ms(&self, requested: Option<u64>) -> u64 {
        let cap = self
            .max_timeout_ms
            .unwrap_or(DEFAULT_SCRIPT_TIMEOUT_MS)
            .clamp(1, MAX_SCRIPT_TIMEOUT_MS);
        match requested {
            Some(ms) if ms > 0 => ms.min(cap),
            _ => cap,
        }
    }

    pub fn effective_output_limit(&self) -> usize {
        self.max_output_bytes
            .unwrap_or(MAX_TEXT_BYTES)
            .clamp(1, MAX_TEXT_BYTES)
    }

    pub fn is_path_denied(&self, path: &str) -> bool {
        if path_hits_default_denied(path) {
            return true;
        }
        self.denied_paths.iter().any(|denied| {
            path == denied
                || path.starts_with(&format!("{}/", denied.trim_end_matches('/')))
                || path.starts_with(&format!("{}\\", denied.trim_end_matches('\\')))
        })
    }

    pub fn is_binary_allowed(&self, binary: &str) -> bool {
        if self.allowed_binaries.is_empty() {
            return false;
        }
        let base = std::path::Path::new(binary)
            .file_name()
            .and_then(|s| s.to_str())
            .unwrap_or(binary);
        self.allowed_binaries.iter().any(|allowed| {
            allowed == binary
                || (!allowed.contains('/') && !allowed.contains('\\') && allowed == base)
        })
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct SandboxViolation {
    pub kind: String,
    pub target: String,
    pub message: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ScriptExecutionResult {
    pub exit_code: i32,
    pub stdout_sha256: String,
    pub stdout_bytes: usize,
    pub stdout_truncated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stdout_preview: Option<String>,
    pub stderr_sha256: String,
    pub stderr_bytes: usize,
    pub stderr_truncated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stderr_preview: Option<String>,
    pub timed_out: bool,
    pub duration_ms: u64,
    pub sandbox_backend: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub violations: Vec<SandboxViolation>,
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
    /// Trusted host policy; only these exact named controls allow read-effect input without approval.
    #[serde(default)]
    pub read_only_targets: Vec<Selector>,
    /// Optional OS sandbox manifest compiled from the reviewed PolicyDocument.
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
    RunCommand,
    RunScript,
    EvalBrowserScript,
}

impl ActionKind {
    pub fn is_script(&self) -> bool {
        matches!(
            self,
            Self::RunCommand | Self::RunScript | Self::EvalBrowserScript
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
    pub argv: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub script: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub interpreter: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub working_dir: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub origin: Option<String>,
    pub effect: Effect,
    #[serde(default)]
    pub approval_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub recovery_scope: Option<String>,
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
            .approval_id
            .as_deref()
            .is_some_and(|s| s.trim().is_empty() || s.len() > 160 || s.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_action",
                "Approval ID must be nonempty, bounded, and contain no NUL",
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
            if self.x.is_some() || self.y.is_some() || self.scroll_y.is_some() {
                return Err(DesktopError::new(
                    "invalid_action",
                    "Script actions cannot specify pointer coordinates or scroll offsets",
                ));
            }
            if let Some(timeout) = self.timeout_ms
                && (timeout == 0 || timeout > MAX_SCRIPT_TIMEOUT_MS)
            {
                return Err(DesktopError::new(
                    "invalid_action",
                    "Script timeout_ms must be between 1 and 60000",
                ));
            }
            for (label, field) in [
                ("interpreter", &self.interpreter),
                ("working_dir", &self.working_dir),
                ("origin", &self.origin),
            ] {
                if let Some(val) = field
                    && (val.trim().is_empty() || val.len() > MAX_TEXT_BYTES || val.contains('\0'))
                {
                    return Err(DesktopError::new(
                        "invalid_action",
                        format!("Script {label} must be nonempty, bounded, and contain no NUL"),
                    ));
                }
            }
            if let Some(dir) = &self.working_dir
                && path_has_traversal(dir)
            {
                return Err(DesktopError::new(
                    "invalid_action",
                    "Script working_dir must not contain path traversal segments",
                ));
            }
            match self.kind {
                ActionKind::RunCommand => {
                    let Some(argv) = &self.argv else {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_command requires argv",
                        ));
                    };
                    if argv.is_empty() || argv.len() > MAX_SCRIPT_ARGS {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_command argv must contain between 1 and 64 arguments",
                        ));
                    }
                    if argv[0].trim().is_empty() {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_command executable must be nonempty",
                        ));
                    }
                    if argv
                        .iter()
                        .any(|arg| arg.len() > MAX_TEXT_BYTES || arg.contains('\0'))
                    {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_command argument exceeds MAX_TEXT_BYTES or contains NUL",
                        ));
                    }
                    if self.script.is_some() || self.origin.is_some() {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_command cannot specify script or origin",
                        ));
                    }
                }
                ActionKind::RunScript => {
                    let Some(script) = &self.script else {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_script requires script",
                        ));
                    };
                    if script.trim().is_empty()
                        || script.len() > MAX_TEXT_BYTES
                        || script.contains('\0')
                    {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_script body must be nonempty, bounded, and contain no NUL",
                        ));
                    }
                    if self.argv.is_some() || self.origin.is_some() {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "run_script cannot specify argv or origin",
                        ));
                    }
                }
                ActionKind::EvalBrowserScript => {
                    let Some(script) = &self.script else {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "eval_browser_script requires script",
                        ));
                    };
                    if script.trim().is_empty()
                        || script.len() > MAX_TEXT_BYTES
                        || script.contains('\0')
                    {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "eval_browser_script body must be nonempty, bounded, and contain no NUL",
                        ));
                    }
                    if self.argv.is_some() {
                        return Err(DesktopError::new(
                            "invalid_action",
                            "eval_browser_script cannot specify argv",
                        ));
                    }
                }
                _ => {}
            }
        } else if self.argv.is_some()
            || self.script.is_some()
            || self.interpreter.is_some()
            || self.working_dir.is_some()
            || self.timeout_ms.is_some()
            || self.origin.is_some()
        {
            return Err(DesktopError::new(
                "invalid_action",
                "GUI actions cannot specify script execution fields",
            ));
        }
        Ok(())
    }

    /// Enforces pre-spawn approval and effect checks for script actions.
    /// Every change-effect script action must carry a valid approval_id before
    /// any child process is spawned.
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
    /// Structured result from sandboxed script execution (hashed stdout/stderr,
    /// exit code, backend, and sandbox violation events).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub script_result: Option<ScriptExecutionResult>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct WorkerRequest {
    pub op: String,
    pub broker_pid: Option<u32>,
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
    #[serde(default)]
    pub sandbox: Option<SandboxManifest>,
}

pub fn state_fingerprint(nodes: &[Node]) -> Result<String> {
    // IDs and parent IDs are traversal-generated observation handles, not native
    // state. native_path already represents stable traversal ancestry. Retain
    // every actual node and all semantic/state/geometry fields in the binding.
    let state: Vec<_> = nodes
        .iter()
        .map(|n| {
            (
                &n.native_path,
                &n.role,
                &n.name,
                &n.value,
                &n.identifier,
                n.bounds,
                n.enabled,
                n.editable,
                &n.actions,
            )
        })
        .collect();
    let bytes = serde_json::to_vec(&state)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    Ok(sha256_hex(bytes))
}

/// Diagnostic contains only normalized paths and changed attribute names;
/// it never includes text values, names, identifiers, or their reversible encodings.
pub fn state_difference(expected: &[Node], actual: &[Node]) -> String {
    let mut changes = Vec::new();
    let mut total = 0usize;
    for before in expected {
        if let Some(after) = actual.iter().find(|n| n.native_path == before.native_path) {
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
            if !fields.is_empty() {
                total += 1;
                if changes.len() < 20 {
                    changes.push(format!("{:?}:{}", before.native_path, fields.join(",")));
                }
            }
        } else {
            total += 1;
            if changes.len() < 20 {
                changes.push(format!("{:?}:removed", before.native_path));
            }
        }
    }
    for after in actual {
        if !expected.iter().any(|n| n.native_path == after.native_path) {
            total += 1;
            if changes.len() < 20 {
                changes.push(format!("{:?}:added", after.native_path));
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
        && expected.native_path == actual.native_path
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
            native_path: vec![],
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
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Change,
            approval_id: None,
            recovery_scope: None,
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
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Read,
            approval_id: None,
            recovery_scope: None,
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
        nodes[0].native_path = vec![0, 4];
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
    fn script_actions_serialize_validate_and_reject_unknown_fields() {
        let cmd: Action = serde_json::from_str(
            r#"{"action_id":"a1","observation_id":"o1","target_id":"script","kind":"run_command","argv":["/bin/echo","hi"],"timeout_ms":2000,"effect":"read"}"#,
        )
        .unwrap();
        cmd.validate_dispatch().unwrap();
        assert_eq!(cmd.kind, ActionKind::RunCommand);
        let roundtrip: Action =
            serde_json::from_str(&serde_json::to_string(&cmd).unwrap()).unwrap();
        assert_eq!(roundtrip.argv, Some(vec!["/bin/echo".into(), "hi".into()]));

        let script: Action = serde_json::from_str(
            r#"{"action_id":"a2","observation_id":"o1","target_id":"script","kind":"run_script","script":"echo ok","interpreter":"sh","effect":"read"}"#,
        )
        .unwrap();
        script.validate_dispatch().unwrap();
        assert_eq!(script.kind, ActionKind::RunScript);

        let browser: Action = serde_json::from_str(
            r#"{"action_id":"a3","observation_id":"o1","target_id":"script","kind":"eval_browser_script","script":"document.title","origin":"https://example.com","effect":"read"}"#,
        )
        .unwrap();
        browser.validate_dispatch().unwrap();
        assert_eq!(browser.kind, ActionKind::EvalBrowserScript);

        // deny_unknown_fields remains intact
        assert!(
            serde_json::from_str::<Action>(
                r#"{"action_id":"a4","observation_id":"o1","target_id":"script","kind":"run_command","argv":["ls"],"effect":"read","extra":1}"#
            )
            .is_err()
        );
    }
    #[test]
    fn change_effect_script_action_fails_closed_without_approval_id() {
        let mut cmd: Action = serde_json::from_str(
            r#"{"action_id":"a1","observation_id":"o1","target_id":"script","kind":"run_command","argv":["/bin/touch","/tmp/x"],"effect":"change"}"#,
        )
        .unwrap();
        cmd.validate().unwrap();
        let err = cmd.validate_dispatch().unwrap_err();
        assert_eq!(err.code, "approval_required");
        assert_eq!(err.delivery, Delivery::NotSent);

        cmd.approval_id = Some("approval-1-1".into());
        cmd.validate_dispatch().unwrap();
    }
    #[test]
    fn sandbox_manifest_validates_and_blocks_default_denied_paths() {
        let mut m = SandboxManifest {
            read_paths: vec!["/tmp/work".into()],
            write_paths: vec!["/tmp/work/out".into()],
            allowed_binaries: vec!["/bin/cat".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        m.validate().unwrap();
        assert!(m.is_path_denied("/home/user/.ssh/id_rsa"));
        assert!(m.is_path_denied("/repo/.local/bank/state.json"));
        assert!(m.is_path_denied("/repo/.devcouncil/state.db"));
        assert!(m.is_binary_allowed("/bin/cat"));
        assert!(!m.is_binary_allowed("/bin/rm"));

        m.read_paths.push("/home/user/.ssh".into());
        assert_eq!(m.validate().unwrap_err().code, "invalid_sandbox");
        m.read_paths.pop();

        m.write_paths.push("/repo/.local".into());
        assert_eq!(m.validate().unwrap_err().code, "invalid_sandbox");
        m.write_paths.pop();

        m.read_paths.push("/repo/.devcouncil".into());
        assert_eq!(m.validate().unwrap_err().code, "invalid_sandbox");
    }
}
