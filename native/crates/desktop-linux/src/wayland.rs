//! Linux Wayland backend using XDG Desktop Portal (`ScreenCast` + `RemoteDesktop`)
//! combined with AT-SPI accessibility tree inspection.
//!
//! Portal sessions are cached inside the persistent worker process so consent is
//! negotiated once per session and cleanly torn down when the worker exits.

use atspi::{
    AccessibilityConnection, CoordType, Role, State,
    proxy::{accessible::ObjectRefExt, component::ComponentProxy},
    zbus::{
        self,
        proxy::CacheProperties,
        zvariant::{OwnedObjectPath, OwnedValue, Value as ZValue},
    },
};
use desktop_core::{
    Action, ActionKind, Attach, Bounds, Delivery, DesktopError, MAX_NODES, Node, OBSERVE_SETTLE_MS,
    Observation, Receipt, ResolvedTarget, Result, Screenshot, Window, WorkerRequest,
    ax_state_fingerprint, bounded_text, err, now_ms,
    ocr::{OCR_TEXT_SOURCE, run_ocr_fallback, should_run_ocr},
    same_target, state_difference, state_fingerprint, validate_state,
};
use image::{DynamicImage, ImageFormat, RgbaImage};
use serde_json::{Value, json};
use std::{
    collections::{HashMap, HashSet},
    hash::{DefaultHasher, Hash, Hasher},
    io::Cursor,
    sync::{
        Mutex, OnceLock,
        atomic::{AtomicU64, Ordering},
    },
    time::Duration,
};

const PORTAL_BUS: &str = "org.freedesktop.portal.Desktop";
const PORTAL_PATH: &str = "/org/freedesktop/portal/desktop";
const REMOTE_DESKTOP_IFACE: &str = "org.freedesktop.portal.RemoteDesktop";
const SCREENCAST_IFACE: &str = "org.freedesktop.portal.ScreenCast";
const SCREENSHOT_IFACE: &str = "org.freedesktop.portal.Screenshot";
const REQUEST_IFACE: &str = "org.freedesktop.portal.Request";

static REQUEST_COUNTER: AtomicU64 = AtomicU64::new(1);
static PORTAL_STATE: OnceLock<Mutex<Option<PortalSession>>> = OnceLock::new();

/// Returns `true` when the desktop session is Wayland.
pub(crate) fn is_wayland_session() -> bool {
    is_wayland_env(std::env::var("XDG_SESSION_TYPE").ok().as_deref())
}

pub(crate) fn is_wayland_env(session_type: Option<&str>) -> bool {
    session_type.is_some_and(|v| v.eq_ignore_ascii_case("wayland"))
}

/// Maps XDG Desktop Portal `Request::Response` codes to deterministic errors.
pub(crate) fn map_portal_response(code: u32, operation: &str) -> Result<()> {
    match code {
        0 => Ok(()),
        1 => Err(err(
            "portal_cancelled",
            format!("User cancelled XDG Desktop Portal {operation}"),
        )),
        2 => Err(err(
            "portal_denied",
            format!("XDG Desktop Portal denied {operation}"),
        )),
        other => Err(err(
            "portal_denied",
            format!("XDG Desktop Portal {operation} failed with response code {other}"),
        )),
    }
}

/// Maps D-Bus transport / service errors from portal calls to `portal_unavailable`.
fn portal_error(e: impl std::fmt::Display) -> DesktopError {
    let msg = e.to_string();
    if msg.contains("AccessDenied") || msg.contains("NotAllowed") {
        err("portal_denied", msg)
    } else {
        err("portal_unavailable", msg)
    }
}

/// Computes a deterministic 64-bit window identifier from an AT-SPI bus/path pair.
pub(crate) fn stable_wayland_window_id(bus_name: &str, object_path: &str) -> u64 {
    let mut hasher = DefaultHasher::new();
    bus_name.hash(&mut hasher);
    object_path.hash(&mut hasher);
    let id = hasher.finish();
    if id == 0 { 1 } else { id }
}

/// Active XDG Desktop Portal session handle cached inside the persistent worker.
struct PortalSession {
    connection: zbus::Connection,
    session_handle: OwnedObjectPath,
    pipewire_node_id: Option<u32>,
}

impl PortalSession {
    async fn establish() -> Result<Self> {
        let connection = zbus::Connection::session().await.map_err(portal_error)?;
        let remote = zbus::Proxy::new(&connection, PORTAL_BUS, PORTAL_PATH, REMOTE_DESKTOP_IFACE)
            .await
            .map_err(portal_error)?;

        let session_token = format!(
            "manvi_session_{}",
            REQUEST_COUNTER.fetch_add(1, Ordering::Relaxed)
        );
        let mut create_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        let req_token = next_request_token();
        create_opts.insert("handle_token", ZValue::from(req_token.as_str()));
        create_opts.insert("session_handle_token", ZValue::from(session_token.as_str()));

        let req_path: OwnedObjectPath = remote
            .call("CreateSession", &(create_opts,))
            .await
            .map_err(portal_error)?;
        let results = wait_portal_response(&connection, &req_path, "CreateSession").await?;
        let session_handle_str: String = results
            .get("session_handle")
            .and_then(|v| String::try_from(v.clone()).ok())
            .ok_or_else(|| {
                err(
                    "portal_unavailable",
                    "XDG Desktop Portal CreateSession did not return a session_handle",
                )
            })?;
        let session_handle = OwnedObjectPath::try_from(session_handle_str).map_err(portal_error)?;

        // Select keyboard (1) + pointer (2) devices on RemoteDesktop.
        let mut dev_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        let req_token = next_request_token();
        dev_opts.insert("handle_token", ZValue::from(req_token.as_str()));
        dev_opts.insert("types", ZValue::from(3u32));
        dev_opts.insert("persist_mode", ZValue::from(2u32));
        let req_path: OwnedObjectPath = remote
            .call("SelectDevices", &(session_handle.as_ref(), dev_opts))
            .await
            .map_err(portal_error)?;
        wait_portal_response(&connection, &req_path, "SelectDevices").await?;

        // Select window ScreenCast source (types = 2 for window, cursor_mode = 1 hidden).
        let screencast = zbus::Proxy::new(&connection, PORTAL_BUS, PORTAL_PATH, SCREENCAST_IFACE)
            .await
            .map_err(portal_error)?;
        let mut src_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        let req_token = next_request_token();
        src_opts.insert("handle_token", ZValue::from(req_token.as_str()));
        src_opts.insert("types", ZValue::from(2u32));
        src_opts.insert("multiple", ZValue::from(false));
        src_opts.insert("cursor_mode", ZValue::from(1u32));
        src_opts.insert("persist_mode", ZValue::from(2u32));
        let req_path: OwnedObjectPath = screencast
            .call("SelectSources", &(session_handle.as_ref(), src_opts))
            .await
            .map_err(portal_error)?;
        wait_portal_response(&connection, &req_path, "SelectSources").await?;

        // Start the combined RemoteDesktop + ScreenCast session.
        let mut start_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        let req_token = next_request_token();
        start_opts.insert("handle_token", ZValue::from(req_token.as_str()));
        let req_path: OwnedObjectPath = remote
            .call("Start", &(session_handle.as_ref(), "", start_opts))
            .await
            .map_err(portal_error)?;
        let start_results = wait_portal_response(&connection, &req_path, "Start").await?;
        let pipewire_node_id = extract_pipewire_node_id(&start_results);

        Ok(Self {
            connection,
            session_handle,
            pipewire_node_id,
        })
    }

    async fn notify_pointer_click(&self, x: f64, y: f64) -> Result<()> {
        let remote = zbus::Proxy::new(
            &self.connection,
            PORTAL_BUS,
            PORTAL_PATH,
            REMOTE_DESKTOP_IFACE,
        )
        .await
        .map_err(portal_error)?;
        let stream = self.pipewire_node_id.unwrap_or(0);
        let empty: HashMap<&str, ZValue<'_>> = HashMap::new();
        remote
            .call::<_, _, ()>(
                "NotifyPointerMotionAbsolute",
                &(self.session_handle.as_ref(), stream, x, y, empty.clone()),
            )
            .await
            .map_err(|e| portal_error(e).uncertain())?;
        // BTN_LEFT = 0x110 (272)
        remote
            .call::<_, _, ()>(
                "NotifyPointerButton",
                &(self.session_handle.as_ref(), empty.clone(), 272i32, 1u32),
            )
            .await
            .map_err(|e| portal_error(e).uncertain())?;
        remote
            .call::<_, _, ()>(
                "NotifyPointerButton",
                &(self.session_handle.as_ref(), empty, 272i32, 0u32),
            )
            .await
            .map_err(|e| portal_error(e).uncertain())?;
        Ok(())
    }

    async fn notify_pointer_scroll(&self, x: f64, y: f64, steps: i32) -> Result<()> {
        let remote = zbus::Proxy::new(
            &self.connection,
            PORTAL_BUS,
            PORTAL_PATH,
            REMOTE_DESKTOP_IFACE,
        )
        .await
        .map_err(portal_error)?;
        let stream = self.pipewire_node_id.unwrap_or(0);
        let empty: HashMap<&str, ZValue<'_>> = HashMap::new();
        remote
            .call::<_, _, ()>(
                "NotifyPointerMotionAbsolute",
                &(self.session_handle.as_ref(), stream, x, y, empty.clone()),
            )
            .await
            .map_err(|e| portal_error(e).uncertain())?;
        // Axis 0 = vertical
        remote
            .call::<_, _, ()>(
                "NotifyPointerAxisDiscrete",
                &(self.session_handle.as_ref(), empty, 0u32, steps),
            )
            .await
            .map_err(|e| portal_error(e).uncertain())?;
        Ok(())
    }

    async fn capture_window_frame(&self, window: &Window) -> Result<(RgbaImage, Screenshot)> {
        // Use the XDG Desktop Portal Screenshot interface (non-interactive) to
        // capture a frame when PipeWire DMA-BUF streaming is not attached, then
        // crop to the attached window bounds.
        let screenshot_proxy =
            zbus::Proxy::new(&self.connection, PORTAL_BUS, PORTAL_PATH, SCREENSHOT_IFACE)
                .await
                .map_err(portal_error)?;
        let mut opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        let req_token = next_request_token();
        opts.insert("handle_token", ZValue::from(req_token.as_str()));
        opts.insert("modal", ZValue::from(false));
        opts.insert("interactive", ZValue::from(false));
        let req_path: OwnedObjectPath = screenshot_proxy
            .call("Screenshot", &("", opts))
            .await
            .map_err(portal_error)?;
        let results = wait_portal_response(&self.connection, &req_path, "Screenshot").await?;
        let uri: String = results
            .get("uri")
            .and_then(|v| String::try_from(v.clone()).ok())
            .ok_or_else(|| {
                err(
                    "portal_unavailable",
                    "XDG Desktop Portal Screenshot did not return an image URI",
                )
            })?;
        let path = uri.strip_prefix("file://").ok_or_else(|| {
            err(
                "portal_unavailable",
                "Unsupported URI returned by XDG Desktop Portal Screenshot",
            )
        })?;
        let bytes = std::fs::read(path).map_err(portal_error)?;
        // Immediately remove any portal-created temporary file so raw frames do not persist.
        let _ = std::fs::remove_file(path);
        let decoded = image::load_from_memory(&bytes)
            .map_err(|e| err("image_encoding", e.to_string()))?
            .to_rgba8();
        let crop_x = window.bounds.x.max(0.0).round() as u32;
        let crop_y = window.bounds.y.max(0.0).round() as u32;
        let crop_w = (window.bounds.width.max(1.0).round() as u32)
            .min(decoded.width().saturating_sub(crop_x));
        let crop_h = (window.bounds.height.max(1.0).round() as u32)
            .min(decoded.height().saturating_sub(crop_y));
        if crop_w == 0 || crop_h == 0 {
            return Err(err(
                "capture_incomplete",
                "Wayland window bounds fall outside captured portal frame",
            ));
        }
        let cropped =
            image::imageops::crop_imm(&decoded, crop_x, crop_y, crop_w, crop_h).to_image();
        let mut encoded = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(cropped.clone())
            .write_to(&mut encoded, ImageFormat::Png)
            .map_err(|e| err("image_encoding", e.to_string()))?;
        use base64::{Engine, engine::general_purpose::STANDARD};
        let screenshot = Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(encoded.into_inner()),
            width: crop_w,
            height: crop_h,
        };
        Ok((cropped, screenshot))
    }
}

fn next_request_token() -> String {
    format!(
        "manvi_req_{}",
        REQUEST_COUNTER.fetch_add(1, Ordering::Relaxed)
    )
}

async fn wait_portal_response(
    connection: &zbus::Connection,
    request_path: &OwnedObjectPath,
    operation: &str,
) -> Result<HashMap<String, OwnedValue>> {
    let proxy = zbus::Proxy::new(connection, PORTAL_BUS, request_path.as_ref(), REQUEST_IFACE)
        .await
        .map_err(portal_error)?;
    let mut stream = proxy
        .receive_signal("Response")
        .await
        .map_err(portal_error)?;
    use futures_util_compat::next_signal;
    let msg = tokio::time::timeout(Duration::from_secs(8), next_signal(&mut stream))
        .await
        .map_err(|_| {
            err(
                "portal_unavailable",
                format!("Timed out waiting for XDG Desktop Portal {operation} response"),
            )
        })?
        .ok_or_else(|| {
            err(
                "portal_unavailable",
                format!("XDG Desktop Portal {operation} closed without response"),
            )
        })?;
    let (code, results): (u32, HashMap<String, OwnedValue>) =
        msg.body().deserialize().map_err(portal_error)?;
    map_portal_response(code, operation)?;
    Ok(results)
}

/// Minimal `StreamExt::next` helper using `std::future::poll_fn` so we do not
/// require adding `futures-util` to `Cargo.toml` / `Cargo.lock`.
mod futures_util_compat {
    use atspi::zbus::proxy::SignalStream;
    use std::pin::Pin;

    pub async fn next_signal(stream: &mut SignalStream<'_>) -> Option<atspi::zbus::Message> {
        use atspi::zbus::export::futures_core::Stream;
        std::future::poll_fn(|cx| Pin::new(&mut *stream).poll_next(cx)).await
    }
}

fn extract_pipewire_node_id(results: &HashMap<String, OwnedValue>) -> Option<u32> {
    let streams = results.get("streams")?;
    let val: &ZValue<'_> = streams;
    if let ZValue::Array(arr) = val
        && let Some(ZValue::Structure(s)) = arr.first()
        && let Some(ZValue::U32(node_id)) = s.fields().first()
    {
        return Some(*node_id);
    }
    None
}

async fn check_portal_available() -> bool {
    let Ok(conn) = zbus::Connection::session().await else {
        return false;
    };
    let Ok(dbus) = zbus::fdo::DBusProxy::new(&conn).await else {
        return false;
    };
    dbus.name_has_owner(PORTAL_BUS.try_into().unwrap())
        .await
        .unwrap_or(false)
}

async fn take_or_establish_portal_session() -> Result<PortalSession> {
    let cell = PORTAL_STATE.get_or_init(|| Mutex::new(None));
    let existing = cell.lock().unwrap_or_else(|e| e.into_inner()).take();
    if let Some(session) = existing {
        return Ok(session);
    }
    PortalSession::establish().await
}

fn return_portal_session(session: PortalSession) {
    let cell = PORTAL_STATE.get_or_init(|| Mutex::new(None));
    *cell.lock().unwrap_or_else(|e| e.into_inner()) = Some(session);
}

async fn atspi_window_candidates(
    connection: &AccessibilityConnection,
    pid: u32,
) -> Result<Vec<(Window, atspi::ObjectRefOwned)>> {
    let identity = crate::platform::process_identity(pid)?;
    let registry = connection
        .root_accessible_on_registry()
        .await
        .map_err(|e| err("native_api", e.to_string()))?;
    let apps = registry
        .get_children()
        .await
        .map_err(|e| err("native_api", e.to_string()))?;
    if apps.len() > MAX_NODES {
        return Err(err("node_limit", "Accessibility registry exceeds limit"));
    }
    let bus = zbus::fdo::DBusProxy::new(connection.connection())
        .await
        .map_err(|e| err("native_api", e.to_string()))?;
    let mut out = Vec::new();
    for app in apps {
        let Some(name) = app.name() else {
            continue;
        };
        let owner = bus
            .get_connection_unix_process_id(name.clone().into())
            .await
            .map_err(|e| err("native_api", e.to_string()))?;
        if owner != pid {
            continue;
        }
        let proxy = app
            .as_accessible_proxy(connection.connection())
            .await
            .map_err(|e| err("native_api", e.to_string()))?;
        let children = proxy
            .get_children()
            .await
            .map_err(|e| err("native_api", e.to_string()))?;
        if children.len() > MAX_NODES {
            return Err(err("node_limit", "Application child array exceeds limit"));
        }
        for child in children {
            let accessible = child
                .as_accessible_proxy(connection.connection())
                .await
                .map_err(|e| err("native_api", e.to_string()))?;
            let (role, state, title_raw) = crate::platform::try_join3(
                accessible.get_role(),
                accessible.get_state(),
                accessible.name(),
            )
            .await
            .map_err(|e| err("native_api", e.to_string()))?;
            if !matches!(role, Role::Frame | Role::Window) {
                continue;
            }
            if !state.contains(State::Showing) && !state.contains(State::Visible) {
                continue;
            }
            let comp = ComponentProxy::builder(connection.connection())
                .destination(
                    child
                        .name()
                        .ok_or_else(|| err("target_missing", "Missing accessibility bus identity"))?
                        .clone(),
                )
                .map_err(|e| err("native_api", e.to_string()))?
                .path(child.path())
                .map_err(|e| err("native_api", e.to_string()))?
                .cache_properties(CacheProperties::No)
                .build()
                .await
                .map_err(|e| err("native_api", e.to_string()))?;
            let (x, y, w, h) = comp
                .get_extents(CoordType::Screen)
                .await
                .map_err(|e| err("native_api", e.to_string()))?;
            let window_id =
                stable_wayland_window_id(child.name_as_str().unwrap_or(""), child.path_as_str());
            let window = Window {
                pid,
                window_id,
                title: bounded_text(title_raw)?,
                process_identity: identity.clone(),
                bounds: Bounds {
                    x: f64::from(x),
                    y: f64::from(y),
                    width: f64::from(w),
                    height: f64::from(h),
                },
                foreground: state.contains(State::Active),
                scale: 1.0,
            };
            out.push((window, child));
        }
    }
    Ok(out)
}

async fn resolve_wayland_window(
    connection: &AccessibilityConnection,
    pid: u32,
    window_id: Option<u64>,
) -> Result<(Window, atspi::ObjectRefOwned)> {
    let mut candidates = atspi_window_candidates(connection, pid).await?;
    if let Some(id) = window_id {
        candidates.retain(|(w, _)| w.window_id == id);
    }
    if candidates.len() != 1 {
        return Err(err(
            if candidates.is_empty() {
                "window_missing"
            } else {
                "window_ambiguous"
            },
            "Wayland attach requires one exact visible AT-SPI application window",
        ));
    }
    Ok(candidates.remove(0))
}

async fn walk_wayland_tree(
    connection: &AccessibilityConnection,
    root: atspi::ObjectRefOwned,
) -> Result<(Vec<Node>, Vec<atspi::ObjectRefOwned>, bool)> {
    let mut stack = vec![(root, Vec::<u32>::new(), None)];
    let mut nodes = Vec::new();
    let mut objects = Vec::new();
    let mut seen = HashSet::new();
    let mut complete = true;
    while let Some((object, path, parent)) = stack.pop() {
        if nodes.len() >= MAX_NODES || path.len() > desktop_core::MAX_DEPTH {
            complete = false;
            break;
        }
        let key = (
            object.name_as_str().map(str::to_owned),
            object.path_as_str().to_owned(),
        );
        if !seen.insert(key) {
            return Err(err(
                "tree_cycle",
                "Accessibility tree contains a cycle or shared child",
            ));
        }
        let id = format!("n{}", nodes.len());
        nodes.push(
            crate::platform::describe(connection, &object, path.clone(), id.clone(), parent)
                .await?,
        );
        let proxy = object
            .as_accessible_proxy(connection.connection())
            .await
            .map_err(|e| err("native_api", e.to_string()))?;
        let children = proxy
            .get_children()
            .await
            .map_err(|e| err("native_api", e.to_string()))?;
        if children.len() > MAX_NODES {
            return Err(err("node_limit", "Child array exceeds limit"));
        }
        for (index, child) in children.into_iter().enumerate().rev() {
            let mut next = path.clone();
            next.push(index as u32);
            stack.push((child, next, Some(id.clone())));
        }
        objects.push(object);
    }
    Ok((nodes, objects, complete))
}

pub(crate) async fn execute_wayland(request: WorkerRequest) -> Result<Value> {
    if request.op == "probe" {
        let a11y = atspi::connection::read_session_accessibility().await;
        let portal_ok = check_portal_available().await;
        let ocr_ok = crate::ocr::TesseractOcrEngine::is_available();
        return Ok(json!({
            "protocol_version": 1,
            "platform": "linux",
            "architecture": std::env::consts::ARCH,
            "session": "wayland",
            "external_input": {
                "implementation": "xdg_portal_remote_desktop",
                "continuous": false,
                "state": if portal_ok { "available" } else { "unavailable" },
                "qualification": "not_tested"
            },
            "screen_capture": {
                "backend": "xdg_portal_screencast",
                "scope": "portal_window",
                "state": if portal_ok { "available" } else { "unavailable" }
            },
            "accessibility": {
                "backend": "atspi",
                "state": match a11y {
                    Ok(true) => "enabled",
                    Ok(false) => "disabled",
                    Err(_) => "unavailable"
                }
            },
            "ocr": {
                "backend": "tesseract",
                "state": if ocr_ok { "available" } else { "unavailable" }
            },
            "qualification": "not_tested"
        }));
    }

    if !atspi::connection::read_session_accessibility()
        .await
        .map_err(|e| err("native_api", e.to_string()))?
    {
        return Err(err(
            "accessibility_disabled",
            "AT-SPI accessibility is not enabled in this Wayland session",
        ));
    }
    let connection = AccessibilityConnection::new()
        .await
        .map_err(|e| err("native_api", e.to_string()))?;

    match request.op.as_str() {
        "attach" => {
            let payload: Attach = request
                .attach
                .ok_or_else(|| err("invalid_request", "Attach required"))?;
            let (window, _) =
                resolve_wayland_window(&connection, payload.pid, payload.window_id).await?;
            // Establish the portal session eagerly on attach so consent is
            // negotiated up front.
            let portal = take_or_establish_portal_session().await?;
            return_portal_session(portal);
            serde_json::to_value(window).map_err(|e| err("native_api", e.to_string()))
        }
        "focus" => {
            let expected = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let (window, root) =
                resolve_wayland_window(&connection, expected.pid, Some(expected.window_id)).await?;
            if window.process_identity != expected.process_identity {
                return Err(err(
                    "process_changed",
                    "Application process identity changed",
                ));
            }
            let comp = ComponentProxy::builder(connection.connection())
                .destination(
                    root.name()
                        .ok_or_else(|| err("target_missing", "Missing accessibility bus identity"))?
                        .clone(),
                )
                .map_err(|e| err("native_api", e.to_string()))?
                .path(root.path())
                .map_err(|e| err("native_api", e.to_string()))?
                .cache_properties(CacheProperties::No)
                .build()
                .await
                .map_err(|e| err("native_api", e.to_string()))?;
            let _ = comp.grab_focus().await;
            serde_json::to_value(window).map_err(|e| err("native_api", e.to_string()))
        }
        "observe" => {
            let expected = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let (window, root) =
                resolve_wayland_window(&connection, expected.pid, Some(expected.window_id)).await?;
            if window.process_identity != expected.process_identity {
                return Err(err(
                    "process_changed",
                    "Application process identity changed",
                ));
            }
            let tree_at_ms = now_ms();
            let (mut nodes, _, complete) = walk_wayland_tree(&connection, root).await?;

            // Change-gated delta fast path: skip settle sleep and portal capture
            // when the batched AT-SPI fingerprint and window geometry are unchanged.
            if let (Some(prev_state), Some(prev_window), Some(prev_complete)) = (
                request.previous_state.as_deref(),
                request.previous_window.as_ref(),
                request.previous_complete,
            ) && prev_complete == complete
                && window.bounds.near(prev_window.bounds, 0.0)
                && window.scale == prev_window.scale
                && window.foreground == prev_window.foreground
                && ax_state_fingerprint(&nodes)? == prev_state
            {
                return serde_json::to_value(Observation {
                    input_stamp: None,
                    pointer_motion: false,
                    observation_id: String::new(),
                    epoch: 0,
                    captured_at_ms: now_ms(),
                    tree_at_ms,
                    window,
                    nodes: Vec::new(),
                    screenshot: Screenshot {
                        mime_type: String::new(),
                        base64: String::new(),
                        width: 0,
                        height: 0,
                    },
                    complete,
                    truncated_reason: if complete {
                        None
                    } else {
                        Some("node_or_depth_limit".into())
                    },
                    unchanged: true,
                    delta_from_observation_id: None,
                })
                .map_err(|e| err("native_api", e.to_string()));
            }

            tokio::time::sleep(Duration::from_millis(OBSERVE_SETTLE_MS)).await;
            let portal = take_or_establish_portal_session().await?;
            let capture_res = portal.capture_window_frame(&window).await;
            return_portal_session(portal);
            let (_raw_image, screenshot) = capture_res?;
            let (after, after_root) =
                resolve_wayland_window(&connection, expected.pid, Some(expected.window_id)).await?;
            if after.process_identity != window.process_identity
                || !after.bounds.near(window.bounds, 0.0)
            {
                return Err(err(
                    "observation_inconsistent",
                    "Window geometry changed between accessibility and portal capture",
                ));
            }
            let (stable_nodes, _, stable_complete) =
                walk_wayland_tree(&connection, after_root).await?;
            if complete != stable_complete
                || state_fingerprint(&nodes)? != state_fingerprint(&stable_nodes)?
            {
                return Err(err(
                    "observation_inconsistent",
                    format!(
                        "Accessibility state changed between two scoped captures: {}",
                        state_difference(&nodes, &stable_nodes)
                    ),
                ));
            }

            if should_run_ocr(&nodes, complete) {
                let ocr_nodes = run_ocr_fallback(
                    &crate::ocr::TesseractOcrEngine::default(),
                    &after,
                    &screenshot,
                    &nodes,
                    &request.protected_regions,
                )?;
                nodes.extend(ocr_nodes);
            }

            serde_json::to_value(Observation {
                input_stamp: None,
                pointer_motion: false,
                observation_id: String::new(),
                epoch: 0,
                captured_at_ms: now_ms(),
                tree_at_ms,
                window: after,
                nodes,
                screenshot,
                complete,
                truncated_reason: if complete {
                    None
                } else {
                    Some("node_or_depth_limit".into())
                },
                unchanged: false,
                delta_from_observation_id: None,
            })
            .map_err(|e| err("native_api", e.to_string()))
        }
        "act" => {
            let expected = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let action: Action = request
                .action
                .ok_or_else(|| err("invalid_request", "Action required"))?;
            let target = request
                .target
                .ok_or_else(|| err("invalid_request", "Target required"))?;
            let expected_nodes = request
                .expected_nodes
                .ok_or_else(|| err("invalid_request", "Expected nodes required"))?;
            let expected_state = request
                .expected_state
                .ok_or_else(|| err("invalid_request", "Expected observation state required"))?;
            action.validate()?;
            let (fresh, root) =
                resolve_wayland_window(&connection, expected.pid, Some(expected.window_id)).await?;
            if fresh.process_identity != expected.process_identity
                || !fresh.bounds.near(expected.bounds, 1.0)
            {
                return Err(err("window_changed", "Window changed; observe again"));
            }
            let (nodes, objects, complete) = walk_wayland_tree(&connection, root).await?;
            let dispatched_at_ms = now_ms();
            match target {
                ResolvedTarget::Semantic { node } => {
                    if node.source.as_deref() == Some(OCR_TEXT_SOURCE) {
                        if !matches!(action.kind, ActionKind::Click) {
                            return Err(err(
                                "unsupported_action",
                                "OCR-synthesized targets only support click actions",
                            ));
                        }
                        if ax_state_fingerprint(&nodes)? != expected_state {
                            return Err(err(
                                "state_changed",
                                "Window state changed before OCR click",
                            ));
                        }
                        let b = node.bounds.ok_or_else(|| {
                            err("geometry_unavailable", "OCR target has no bounds")
                        })?;
                        let x = action.x.unwrap_or(b.x + b.width / 2.0);
                        let y = action.y.unwrap_or(b.y + b.height / 2.0);
                        if !b.contains(x, y) || !fresh.bounds.contains(x, y) {
                            return Err(err(
                                "outside_target",
                                "Input point is outside attached target",
                            ));
                        }
                        let portal = take_or_establish_portal_session().await?;
                        let res = portal
                            .notify_pointer_click(x - fresh.bounds.x, y - fresh.bounds.y)
                            .await;
                        return_portal_session(portal);
                        res?;
                    } else {
                        if !complete {
                            return Err(err(
                                "tree_incomplete",
                                "Cannot act using an incomplete tree",
                            ));
                        }
                        validate_state(&expected_nodes, &nodes, &expected_state)?;
                        let index = nodes
                            .iter()
                            .position(|n| n.native_path == node.native_path)
                            .ok_or_else(|| err("target_missing", "Target path disappeared"))?;
                        if !same_target(&node, &nodes[index]) {
                            return Err(err(
                                "target_changed",
                                "Target identity or geometry changed",
                            ));
                        }
                        match action.kind {
                            ActionKind::Click | ActionKind::Scroll => {
                                let b = node.bounds.ok_or_else(|| {
                                    err("geometry_unavailable", "Target has no bounds")
                                })?;
                                let x = action.x.unwrap_or(b.x + b.width / 2.0);
                                let y = action.y.unwrap_or(b.y + b.height / 2.0);
                                let portal = take_or_establish_portal_session().await?;
                                let res = if matches!(action.kind, ActionKind::Click) {
                                    portal
                                        .notify_pointer_click(
                                            x - fresh.bounds.x,
                                            y - fresh.bounds.y,
                                        )
                                        .await
                                } else {
                                    portal
                                        .notify_pointer_scroll(
                                            x - fresh.bounds.x,
                                            y - fresh.bounds.y,
                                            action.scroll_y.unwrap_or(0),
                                        )
                                        .await
                                };
                                return_portal_session(portal);
                                res?;
                            }
                            ActionKind::Press | ActionKind::SetValue | ActionKind::TypeText => {
                                crate::platform::dispatch_atspi_semantic_action(
                                    &connection,
                                    &objects[index],
                                    &nodes[index],
                                    &action,
                                )
                                .await?;
                            }
                        }
                    }
                }
                ResolvedTarget::Visual { visual } => {
                    if !complete {
                        return Err(err(
                            "tree_incomplete",
                            "Visual action requires a complete observation",
                        ));
                    }
                    validate_state(&expected_nodes, &nodes, &expected_state)?;
                    let anchor = request
                        .visual_anchor
                        .ok_or_else(|| err("invalid_request", "Visual anchor required"))?;
                    let portal = take_or_establish_portal_session().await?;
                    let capture_res = portal.capture_window_frame(&fresh).await;
                    let (_, capture) = match capture_res {
                        Ok(v) => v,
                        Err(e) => {
                            return_portal_session(portal);
                            return Err(e);
                        }
                    };
                    let reval = desktop_core::revalidate_visual(
                        &fresh, &capture, &anchor, &visual, &action,
                    );
                    let (x, y) = match reval {
                        Ok(v) => v,
                        Err(e) => {
                            return_portal_session(portal);
                            return Err(e);
                        }
                    };
                    let res = if matches!(action.kind, ActionKind::Click) {
                        portal
                            .notify_pointer_click(x - fresh.bounds.x, y - fresh.bounds.y)
                            .await
                    } else {
                        portal
                            .notify_pointer_scroll(
                                x - fresh.bounds.x,
                                y - fresh.bounds.y,
                                action.scroll_y.unwrap_or(0),
                            )
                            .await
                    };
                    return_portal_session(portal);
                    res?;
                }
            }
            serde_json::to_value(Receipt {
                action_id: action.action_id,
                delivery: Delivery::Sent,
                dispatched_at_ms,
                verified: false,
                pointer_motion: false,
            })
            .map_err(|e| err("native_api", e.to_string()))
        }
        _ => Err(err("unknown_operation", "Unknown native helper operation")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn wayland_session_detection_handles_case_and_x11() {
        assert!(is_wayland_env(Some("wayland")));
        assert!(is_wayland_env(Some("Wayland")));
        assert!(!is_wayland_env(Some("x11")));
        assert!(!is_wayland_env(None));
    }

    #[test]
    fn portal_response_codes_map_deterministically() {
        assert!(map_portal_response(0, "Start").is_ok());
        assert_eq!(
            map_portal_response(1, "Start").unwrap_err().code,
            "portal_cancelled"
        );
        assert_eq!(
            map_portal_response(2, "Start").unwrap_err().code,
            "portal_denied"
        );
        assert_eq!(
            map_portal_response(99, "Start").unwrap_err().code,
            "portal_denied"
        );
    }

    #[test]
    fn stable_wayland_window_id_is_deterministic_and_nonzero() {
        let a = stable_wayland_window_id(":1.42", "/org/a11y/atspi/accessible/10");
        let b = stable_wayland_window_id(":1.42", "/org/a11y/atspi/accessible/10");
        let c = stable_wayland_window_id(":1.42", "/org/a11y/atspi/accessible/11");
        assert_ne!(a, 0);
        assert_eq!(a, b);
        assert_ne!(a, c);
    }
}
