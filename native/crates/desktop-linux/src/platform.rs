//! Linux execution uses X11 + AT-SPI with a bounded X11 external-input guard,
//! and session-type detection. Wayland is refused (see `wayland`).
use crate::{
    input_guard::{self, Interference, X11InputGuard},
    overlay::GUIDE_OVERLAY_ATOM,
    portal::{PortalAvailability, probe_portal},
    pw::pipewire_available,
    session::SessionKind,
    wayland,
};
use atspi::{
    AccessibilityConnection, CoordType, Interface, ObjectRefOwned, Role, State, StateSet,
    proxy::{
        accessible::ObjectRefExt, action::ActionProxy, component::ComponentProxy,
        editable_text::EditableTextProxy, text::TextProxy, value::ValueProxy,
    },
    zbus::{self, proxy::CacheProperties},
};
use desktop_core::{
    ATTACH_SETTLE, Action, ActionKind, Attach, Bounds, CaptureSource, Delivery, DesktopError,
    InputStamp, MAX_DEPTH, MAX_IMAGE_PIXELS, MAX_NODES, MAX_TEXT_BYTES, Node, NodeHandle,
    READBACK_WINDOW_MS, Receipt, ReceiptTimings, ResolvedTarget, Result, Screenshot, SessionMode,
    TreeRead, VisualAnchor, VisualMatch, Window, WorkerRequest, bounded_text, check_chord_scope,
    check_unobscured, chord_key, chord_recipient, elapsed_ms, encode_screenshot, err, now_ms,
    observe_requested, read_back, revalidate_visual, same_target, settle_attach, validate_state,
};
use serde_json::{Value, json};
use std::{
    cell::Cell,
    collections::HashSet,
    future::Future,
    time::{Duration, Instant},
};
use x11rb::{
    connection::Connection,
    protocol::{
        xproto::{
            AtomEnum, ClientMessageEvent, ConnectionExt, EventMask, GetKeyboardMappingReply,
            GetModifierMappingReply, ImageFormat as XImageFormat, ImageOrder, MapState,
            WindowClass,
        },
        xtest::ConnectionExt as XTestExt,
    },
    rust_connection::RustConnection,
};

const WORKER_TIMEOUT: Duration = Duration::from_secs(10);

fn native(e: impl std::fmt::Display) -> DesktopError {
    err("native_api", e.to_string())
}
fn process_identity(pid: u32) -> Result<String> {
    let stat = std::fs::read_to_string(format!("/proc/{pid}/stat")).map_err(native)?;
    let end = stat
        .rfind(')')
        .ok_or_else(|| err("identity_invalid", "Invalid process stat record"))?;
    let start = stat[end + 1..]
        .split_whitespace()
        .nth(19)
        .ok_or_else(|| err("identity_invalid", "Process start time unavailable"))?;
    let executable = std::fs::read_link(format!("/proc/{pid}/exe")).map_err(native)?;
    Ok(format!("{pid}:{start}:{}", executable.display()))
}
struct Display {
    connection: RustConnection,
    root: u32,
    input_guard: X11InputGuard,
    mode: SessionMode,
}
impl Display {
    fn new(mode: SessionMode) -> Result<Self> {
        if SessionKind::detect() == SessionKind::Wayland {
            return Err(wayland::refuse());
        }
        let (connection, screen) = x11rb::connect(None).map_err(native)?;
        let root = connection.setup().roots[screen].root;
        let input_guard = X11InputGuard::new(&connection)?;
        Ok(Self {
            connection,
            root,
            input_guard,
            mode,
        })
    }
    fn snapshot_input(&self) -> Result<InputStamp> {
        self.input_guard.snapshot(&self.connection, self.root)
    }
    fn check_input(&self, expected: &InputStamp) -> Result<()> {
        self.input_guard
            .check(&self.connection, self.root, expected)
    }
    fn check_semantic_input(&self, expected: &InputStamp) -> Result<Interference> {
        self.input_guard
            .check_semantic(&self.connection, self.root, expected)
    }
    fn atom(&self, name: &str) -> Result<u32> {
        Ok(self
            .connection
            .intern_atom(false, name.as_bytes())
            .map_err(native)?
            .reply()
            .map_err(native)?
            .atom)
    }
    fn cardinal(&self, window: u32, name: &str) -> Result<Vec<u32>> {
        let reply = self
            .connection
            .get_property(false, window, self.atom(name)?, AtomEnum::ANY, 0, 8192)
            .map_err(native)?
            .reply()
            .map_err(native)?;
        if reply.bytes_after != 0 {
            return Err(err(
                "property_limit",
                "X11 property exceeds bounded response",
            ));
        }
        Ok(reply.value32().map_or_else(Vec::new, Iterator::collect))
    }
    fn window(&self, id: u32) -> Result<Window> {
        let attrs = self
            .connection
            .get_window_attributes(id)
            .map_err(native)?
            .reply()
            .map_err(native)?;
        if attrs.map_state != MapState::VIEWABLE {
            return Err(err("window_missing", "Window is not viewable"));
        }
        let geometry = self
            .connection
            .get_geometry(id)
            .map_err(native)?
            .reply()
            .map_err(native)?;
        let point = self
            .connection
            .translate_coordinates(id, self.root, 0, 0)
            .map_err(native)?
            .reply()
            .map_err(native)?;
        let pid = self
            .cardinal(id, "_NET_WM_PID")?
            .first()
            .copied()
            .ok_or_else(|| err("identity_unavailable", "Window has no process ID"))?;
        let title = self
            .connection
            .get_property(
                false,
                id,
                self.atom("_NET_WM_NAME")?,
                AtomEnum::ANY,
                0,
                MAX_TEXT_BYTES as u32 / 4,
            )
            .map_err(native)?
            .reply()
            .map_err(native)?;
        if title.bytes_after != 0 {
            return Err(err("attribute_limit", "Window title exceeds limit"));
        }
        let title = String::from_utf8(title.value).map_err(native)?;
        let foreground = self
            .cardinal(self.root, "_NET_ACTIVE_WINDOW")?
            .first()
            .copied()
            == Some(id);
        Ok(Window {
            pid,
            window_id: u64::from(id),
            title,
            process_identity: process_identity(pid)?,
            bounds: Bounds {
                x: f64::from(point.dst_x),
                y: f64::from(point.dst_y),
                width: f64::from(geometry.width),
                height: f64::from(geometry.height),
            },
            foreground,
            scale: 1.0,
        })
    }
    fn attach(&self, payload: &Attach) -> Result<Window> {
        if let Some(id) = payload.window_id {
            let window = self.window(u32::try_from(id).map_err(native)?)?;
            if window.pid != payload.pid {
                return Err(err("pid_mismatch", "Window belongs to another process"));
            }
            return Ok(window);
        }
        let mut candidates = Vec::new();
        for id in self.cardinal(self.root, "_NET_CLIENT_LIST_STACKING")? {
            if self.cardinal(id, "_NET_WM_PID")?.first().copied() == Some(payload.pid) {
                candidates.push(self.window(id)?);
            }
        }
        if candidates.len() != 1 {
            return Err(err(
                if candidates.is_empty() {
                    "window_missing"
                } else {
                    "window_ambiguous"
                },
                "Attach requires one exact visible application window",
            ));
        }
        Ok(candidates.remove(0))
    }
    fn visible_window_count(&self, pid: u32) -> Result<usize> {
        let mut count = 0;
        for id in self.cardinal(self.root, "_NET_CLIENT_LIST_STACKING")? {
            if self.cardinal(id, "_NET_WM_PID")?.first().copied() != Some(pid) {
                continue;
            }
            let attributes = self
                .connection
                .get_window_attributes(id)
                .map_err(native)?
                .reply()
                .map_err(native)?;
            if attributes.map_state == MapState::VIEWABLE {
                count += 1;
            }
        }
        Ok(count)
    }
    /// Whether `id` is the highlight of a guide session.
    fn is_guide_overlay(&self, id: u32) -> Result<bool> {
        Ok(self.cardinal(id, GUIDE_OVERLAY_ATOM)?.first() == Some(&1))
    }
    fn unobscured(&self, window: &Window) -> Result<()> {
        let mut top = u32::try_from(window.window_id).map_err(native)?;
        for _ in 0..64 {
            let tree = self
                .connection
                .query_tree(top)
                .map_err(native)?
                .reply()
                .map_err(native)?;
            if tree.parent == self.root {
                break;
            }
            if tree.parent == 0 {
                return Err(err("window_missing", "Window has no desktop ancestor"));
            }
            top = tree.parent;
        }
        let children = self
            .connection
            .query_tree(self.root)
            .map_err(native)?
            .reply()
            .map_err(native)?
            .children;
        let position = children.iter().position(|id| *id == top).ok_or_else(|| {
            err(
                "visibility_unknown",
                "Cannot establish window stacking order",
            )
        })?;
        let mut above = Vec::new();
        for id in &children[position + 1..] {
            let attrs = self
                .connection
                .get_window_attributes(*id)
                .map_err(native)?
                .reply()
                .map_err(native)?;
            if attrs.map_state != MapState::VIEWABLE || attrs.class == WindowClass::INPUT_ONLY {
                continue;
            }
            // Its own highlight is meant to be over the window of a guide
            // session. Every other mode treats it like any window above: it
            // would be part of the captured pixels.
            if self.mode == SessionMode::Guide && self.is_guide_overlay(*id)? {
                continue;
            }
            let geometry = self
                .connection
                .get_geometry(*id)
                .map_err(native)?
                .reply()
                .map_err(native)?;
            let b = Bounds {
                x: f64::from(geometry.x),
                y: f64::from(geometry.y),
                width: f64::from(geometry.width),
                height: f64::from(geometry.height),
            };
            #[cfg(test)]
            if window.bounds.overlaps(b) {
                eprintln!(
                    "occlusion_diagnostic={}",
                    json!({"attached_window":window.window_id,"attached_frame":top,"above_window":id,"above_bounds":b,"above_attributes":format!("{attrs:?}"),"above_pid":self.cardinal(*id,"_NET_WM_PID").ok(),"screen":self.connection.setup().roots.iter().map(|root| (root.width_in_pixels,root.height_in_pixels)).collect::<Vec<_>>()})
                );
            }
            above.push(b);
        }
        check_unobscured(window.bounds, above)
    }
    fn capture(&self, window: &Window) -> Result<Screenshot> {
        self.unobscured(window)?;
        let id = u32::try_from(window.window_id).map_err(native)?;
        let width = window.bounds.width as u16;
        let height = window.bounds.height as u16;
        if width == 0 || height == 0 || usize::from(width) * usize::from(height) > MAX_IMAGE_PIXELS
        {
            return Err(err("image_limit", "Window dimensions exceed image limit"));
        }
        let reply = self
            .connection
            .get_image(XImageFormat::Z_PIXMAP, id, 0, 0, width, height, u32::MAX)
            .map_err(native)?
            .reply()
            .map_err(native)?;
        let setup = self.connection.setup();
        let format = setup
            .pixmap_formats
            .iter()
            .find(|f| f.depth == reply.depth)
            .ok_or_else(|| err("pixel_format", "Unknown X11 pixel format"))?;
        if ![16, 24, 32].contains(&format.bits_per_pixel) {
            return Err(err("pixel_format", "Unsupported X11 pixel depth"));
        }
        let visual = setup
            .roots
            .iter()
            .flat_map(|s| &s.allowed_depths)
            .flat_map(|d| &d.visuals)
            .find(|v| v.visual_id == reply.visual)
            .ok_or_else(|| err("pixel_format", "Unknown X11 visual"))?;
        let bytes = usize::from(format.bits_per_pixel) / 8;
        let pad = usize::from(format.scanline_pad);
        let stride =
            (usize::from(width) * usize::from(format.bits_per_pixel)).div_ceil(pad) * pad / 8;
        if reply.data.len() != stride * usize::from(height) {
            return Err(err("capture_incomplete", "X11 capture has incomplete rows"));
        }
        let mut pixels = Vec::with_capacity(usize::from(width) * usize::from(height) * 4);
        let channel = |pixel: u32, mask: u32| -> u8 {
            if mask == 0 {
                return 0;
            }
            let shift = mask.trailing_zeros();
            let max = mask >> shift;
            ((((pixel & mask) >> shift) as u64 * 255) / u64::from(max)) as u8
        };
        for y in 0..usize::from(height) {
            for x in 0..usize::from(width) {
                let start = y * stride + x * bytes;
                let chunk = &reply.data[start..start + bytes];
                let mut pixel = 0u32;
                if setup.image_byte_order == ImageOrder::LSB_FIRST {
                    for (i, b) in chunk.iter().enumerate() {
                        pixel |= u32::from(*b) << (i * 8);
                    }
                } else {
                    for b in chunk {
                        pixel = (pixel << 8) | u32::from(*b);
                    }
                }
                pixels.extend([
                    channel(pixel, visual.red_mask),
                    channel(pixel, visual.green_mask),
                    channel(pixel, visual.blue_mask),
                    255,
                ]);
            }
        }
        self.unobscured(window)?;
        encode_screenshot(u32::from(width), u32::from(height), pixels)
    }
    fn exact_pointer_recipient(&self, window: &Window, x: i16, y: i16) -> Result<()> {
        let target = u32::try_from(window.window_id).map_err(native)?;
        let mut destination = self.root;
        let mut seen = HashSet::new();
        for _ in 0..64 {
            if !seen.insert(destination) {
                break;
            }
            let hit = self
                .connection
                .translate_coordinates(self.root, destination, x, y)
                .map_err(native)?
                .reply()
                .map_err(native)?;
            if !hit.same_screen {
                break;
            }
            if hit.child == 0 {
                if destination == target {
                    return Ok(());
                }
                break;
            }
            destination = hit.child;
        }
        Err(err(
            "hit_test_unknown",
            "Native pointer recipient is not the exact attached X11 window",
        ))
    }
    fn pointer(
        &self,
        window: &Window,
        b: Bounds,
        action: &Action,
        after_move: impl FnOnce() -> Result<()>,
    ) -> Result<()> {
        let fresh = self.window(u32::try_from(window.window_id).map_err(native)?)?;
        if fresh.process_identity != window.process_identity
            || !fresh.bounds.near(window.bounds, 0.0)
        {
            return Err(err(
                "window_changed",
                "Window identity or geometry changed before input",
            ));
        }
        if !fresh.foreground {
            return Err(err(
                "foreground_mismatch",
                "Physical input requires the attached foreground window",
            ));
        }
        self.unobscured(&fresh)?;
        let x = action.x.unwrap_or(b.x + b.width / 2.);
        let y = action.y.unwrap_or(b.y + b.height / 2.);
        if !b.contains(x, y) || !window.bounds.contains(x, y) {
            return Err(err(
                "outside_target",
                "Input point is outside attached target",
            ));
        }
        let px = i16::try_from(x.round() as i64).map_err(native)?;
        let py = i16::try_from(y.round() as i64).map_err(native)?;
        self.exact_pointer_recipient(&fresh, px, py)?;
        self.connection
            .xtest_fake_input(6, 0, 0, self.root, px, py, 0)
            .map_err(|e| native(e).uncertain())?
            .check()
            .map_err(|e| native(e).uncertain())?;
        after_move().map_err(DesktopError::uncertain)?;
        self.exact_pointer_recipient(&fresh, px, py)
            .map_err(DesktopError::uncertain)?;
        let (button, count) = if matches!(action.kind, ActionKind::Click) {
            (1, 1)
        } else {
            let amount = action.scroll_y.unwrap_or(0);
            (if amount < 0 { 4 } else { 5 }, amount.unsigned_abs())
        };
        for _ in 0..count {
            for event in [4, 5] {
                self.connection
                    .xtest_fake_input(event, button, 0, self.root, 0, 0, 0)
                    .map_err(|e| native(e).uncertain())?
                    .check()
                    .map_err(|e| native(e).uncertain())?;
            }
        }
        self.connection.flush().map_err(|e| native(e).uncertain())?;
        Ok(())
    }
}

/// One accessibility proxy for `object`, built the same way for every
/// interface: the bus identity as destination, the object path, and no
/// property cache (a cached value would answer for a stale tree).
macro_rules! proxy_builder {
    ($name:ident, $proxy:ident) => {
        async fn $name<'a>(
            connection: &'a AccessibilityConnection,
            object: &'a ObjectRefOwned,
        ) -> Result<$proxy<'a>> {
            $proxy::builder(connection.connection())
                .destination(
                    object
                        .name()
                        .ok_or_else(|| err("target_missing", "Missing accessibility bus identity"))?
                        .clone(),
                )
                .map_err(native)?
                .path(object.path())
                .map_err(native)?
                .cache_properties(CacheProperties::No)
                .build()
                .await
                .map_err(native)
        }
    };
}
proxy_builder!(component, ComponentProxy);
proxy_builder!(action_proxy, ActionProxy);
proxy_builder!(text_proxy, TextProxy);
proxy_builder!(value_proxy, ValueProxy);
proxy_builder!(editable_proxy, EditableTextProxy);
async fn extents(connection: &AccessibilityConnection, object: &ObjectRefOwned) -> Result<Bounds> {
    let (x, y, w, h) = component(connection, object)
        .await?
        .get_extents(CoordType::Screen)
        .await
        .map_err(native)?;
    Ok(Bounds {
        x: f64::from(x),
        y: f64::from(y),
        width: f64::from(w),
        height: f64::from(h),
    })
}
fn root_matches(
    window: &Window,
    role: Role,
    name: &str,
    bounds: Bounds,
    visible_windows: usize,
) -> bool {
    matches!(role, Role::Frame | Role::Window)
        && bounds.near(window.bounds, 0.0)
        && if name.is_empty() {
            visible_windows == 1
        } else {
            name == window.title
        }
}

async fn screen_reader_enabled() -> Result<bool> {
    let session = zbus::Connection::session().await.map_err(native)?;
    atspi::proxy::bus::StatusProxy::new(&session)
        .await
        .map_err(native)?
        .screen_reader_enabled()
        .await
        .map_err(native)
}

async fn root(
    display: &Display,
    connection: &AccessibilityConnection,
    window: &Window,
) -> Result<ObjectRefOwned> {
    let visible_windows = display.visible_window_count(window.pid)?;
    let registry = connection
        .root_accessible_on_registry()
        .await
        .map_err(native)?;
    let apps = registry.get_children().await.map_err(native)?;
    if apps.len() > MAX_NODES {
        return Err(err("node_limit", "Accessibility registry exceeds limit"));
    }
    let bus = zbus::fdo::DBusProxy::new(connection.connection())
        .await
        .map_err(native)?;
    let mut candidates = Vec::new();
    let mut selected_apps = 0;
    for app in apps {
        let Some(name) = app.name() else {
            continue;
        };
        let pid = bus
            .get_connection_unix_process_id(name.clone().into())
            .await
            .map_err(native)?;
        if pid != window.pid {
            continue;
        }
        selected_apps += 1;
        let proxy = app
            .as_accessible_proxy(connection.connection())
            .await
            .map_err(native)?;
        let children = proxy.get_children().await.map_err(native)?;
        if children.len() > MAX_NODES {
            return Err(err("node_limit", "Application child array exceeds limit"));
        }
        for child in children {
            let Some(child_name) = child.name() else {
                continue;
            };
            if child_name != name
                && bus
                    .get_connection_unix_process_id(child_name.clone().into())
                    .await
                    .map_err(native)?
                    != window.pid
            {
                continue;
            }
            let accessible = child
                .as_accessible_proxy(connection.connection())
                .await
                .map_err(native)?;
            let role = accessible.get_role().await.map_err(native)?;
            if !matches!(role, Role::Frame | Role::Window) {
                continue;
            }
            if root_matches(
                window,
                role,
                &bounded_text(accessible.name().await.map_err(native)?)?,
                extents(connection, &child).await?,
                visible_windows,
            ) {
                candidates.push(child);
            }
        }
    }
    if selected_apps == 0 {
        let active = screen_reader_enabled().await?;
        return Err(err(
            if active {
                "accessibility_pending"
            } else {
                "accessibility_inactive"
            },
            if active {
                "Selected process has not registered its AT-SPI application"
            } else {
                "Selected process is absent from AT-SPI; ScreenReaderEnabled is false (AccessKit activation requires it)"
            },
        ));
    }
    if candidates.len() != 1 {
        return Err(err(
            "window_ambiguous",
            "Cannot uniquely bind the X11 window to its AT-SPI root",
        ));
    }
    Ok(candidates.remove(0))
}
/// Awaits both on this task, so their D-Bus calls are in flight together.
async fn join2<F1: Future, F2: Future>(f1: F1, f2: F2) -> (F1::Output, F2::Output) {
    let mut f1 = Box::pin(f1);
    let mut f2 = Box::pin(f2);
    let mut o1 = None;
    let mut o2 = None;
    std::future::poll_fn(|cx: &mut std::task::Context<'_>| {
        if o1.is_none()
            && let std::task::Poll::Ready(v) = std::pin::Pin::as_mut(&mut f1).poll(cx)
        {
            o1 = Some(v);
        }
        if o2.is_none()
            && let std::task::Poll::Ready(v) = std::pin::Pin::as_mut(&mut f2).poll(cx)
        {
            o2 = Some(v);
        }
        if o1.is_some() && o2.is_some() {
            std::task::Poll::Ready((o1.take().unwrap(), o2.take().unwrap()))
        } else {
            std::task::Poll::Pending
        }
    })
    .await
}

/// Polls three futures concurrently so optional AT-SPI interface fetches
/// (`Action`, `Text`, `Component`) pipeline over the same D-Bus socket.
async fn join3<F1: Future, F2: Future, F3: Future>(
    f1: F1,
    f2: F2,
    f3: F3,
) -> (F1::Output, F2::Output, F3::Output) {
    let ((a, b), c) = join2(join2(f1, f2), f3).await;
    (a, b, c)
}
/// `on`, `off` or `mixed` for a control that has such a state. Toolkits report a
/// toggle button that is down as checked, pressed or both.
fn toggle_state(role: Role, state: StateSet) -> Option<String> {
    let down = match role {
        Role::CheckBox | Role::RadioButton | Role::CheckMenuItem | Role::RadioMenuItem => {
            state.contains(State::Checked)
        }
        Role::ToggleButton => state.contains(State::Checked) || state.contains(State::Pressed),
        _ => return None,
    };
    let name = if state.contains(State::Indeterminate) {
        "mixed"
    } else if down {
        "on"
    } else {
        "off"
    };
    Some(name.into())
}

/// One node and the children to walk next. The calls are pipelined on one
/// connection: each is a D-Bus round trip, and a walk makes several per node.
async fn describe_with_children(
    connection: &AccessibilityConnection,
    object: &ObjectRefOwned,
    path: Vec<u32>,
    id: String,
    parent: Option<String>,
) -> Result<(Node, Vec<ObjectRefOwned>)> {
    let proxy = object
        .as_accessible_proxy(connection.connection())
        .await
        .map_err(native)?;
    // Pipeline all six core Accessible calls concurrently on the same proxy.
    let ((role, state, interfaces), (raw_name, raw_id, children)) = join2(
        join3(proxy.get_role(), proxy.get_state(), proxy.get_interfaces()),
        join3(proxy.name(), proxy.accessible_id(), proxy.get_children()),
    )
    .await;
    let role = role.map_err(native)?;
    let state = state.map_err(native)?;
    let interfaces = interfaces.map_err(native)?;
    let name = bounded_text(raw_name.map_err(native)?)?;
    let identifier = bounded_text(raw_id.map_err(native)?)?;
    let children = children.map_err(native)?;
    if children.len() > MAX_NODES {
        return Err(err("node_limit", "Child array exceeds limit"));
    }
    let role_name = match role {
        Role::Button => "button",
        Role::Entry | Role::Text | Role::PasswordText => "text_field",
        Role::Frame | Role::Window => "window",
        Role::Label => "text",
        Role::CheckBox => "checkbox",
        Role::RadioButton => "radio",
        Role::ToggleButton => "toggle",
        Role::ComboBox => "combo_box",
        Role::ScrollPane => "scroll_area",
        Role::Table => "table",
        Role::TableRow => "row",
        Role::PopupMenu => "popup_menu",
        Role::MenuBar => "menu_bar",
        Role::Menu => "menu",
        Role::MenuItem | Role::CheckMenuItem | Role::RadioMenuItem => "menu_item",
        Role::PageTab => "tab",
        Role::PageTabList => "tab_list",
        _ => "group",
    };
    // AccessKit currently exposes Editable + Text without EditableText. Such
    // controls require the separately fenced physical keyboard path below.
    let editable = state.contains(State::Editable)
        && (interfaces.contains(Interface::EditableText) || interfaces.contains(Interface::Text));

    let read_value = interfaces.contains(Interface::Text) && role != Role::PasswordText;
    let has_action = interfaces.contains(Interface::Action);
    let has_component = interfaces.contains(Interface::Component);

    // Pipeline optional interface fetches concurrently; never invoke TextProxy
    // when Role::PasswordText is set.
    let (actions_res, value_res, bounds_res) = join3(
        async {
            let mut actions = Vec::new();
            if has_action {
                let advertised = action_proxy(connection, object)
                    .await?
                    .get_actions()
                    .await
                    .map_err(native)?;
                if advertised
                    .iter()
                    .any(|a| ["click", "press", "activate"].contains(&a.name.as_str()))
                {
                    actions.push("press".into());
                }
            }
            if editable {
                actions.extend(["set_value".into(), "type_text".into()]);
            }
            Ok::<Vec<String>, DesktopError>(actions)
        },
        async {
            if read_value {
                let text = text_proxy(connection, object).await?;
                let count = text.character_count().await.map_err(native)?;
                if count > MAX_TEXT_BYTES as i32 {
                    return Err(err("attribute_limit", "Text exceeds character limit"));
                }
                Ok::<Option<String>, DesktopError>(Some(bounded_text(
                    text.get_text(0, count).await.map_err(native)?,
                )?))
            } else {
                Ok(None)
            }
        },
        async {
            if has_component {
                Ok::<Option<Bounds>, DesktopError>(Some(extents(connection, object).await?))
            } else {
                Ok(None)
            }
        },
    )
    .await;

    let node = Node {
        id,
        role: role_name.into(),
        name,
        value: value_res?,
        identifier: if identifier.is_empty() {
            None
        } else {
            Some(identifier)
        },
        parent,
        bounds: bounds_res?,
        enabled: state.contains(State::Enabled) && state.contains(State::Sensitive),
        editable,
        actions: actions_res?,
        handle: NodeHandle::os_path(path),
        secure: role == Role::PasswordText,
        source: None,
        toggle_state: toggle_state(role, state),
        focused: state.contains(State::Focused),
    };
    Ok((node, children))
}

async fn tree(
    display: &Display,
    connection: &AccessibilityConnection,
    window: &Window,
) -> Result<(Vec<Node>, Vec<ObjectRefOwned>, bool)> {
    let root = root(display, connection, window).await?;
    let mut stack = vec![(root, Vec::<u32>::new(), None)];
    let mut nodes = Vec::new();
    let mut objects = Vec::new();
    let mut seen = HashSet::new();
    let mut complete = true;
    while let Some((object, path, parent)) = stack.pop() {
        if nodes.len() >= MAX_NODES || path.len() > MAX_DEPTH {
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
        let (node, children) =
            describe_with_children(connection, &object, path.clone(), id.clone(), parent).await?;
        nodes.push(node);
        for (index, child) in children.into_iter().enumerate().rev() {
            let mut next = path.clone();
            next.push(index as u32);
            stack.push((child, next, Some(id.clone())));
        }
        objects.push(object);
    }
    Ok((nodes, objects, complete))
}
fn keyboard_unavailable() -> DesktopError {
    err(
        "foreground_mismatch",
        "A background session needs AT-SPI EditableText and cannot use the keyboard",
    )
}

/// The new value of a scroll bar after `lines` of the wheel; down is positive, as
/// for the wheel button of a drive session, and is towards the maximum. `None`
/// when the bar cannot move: its range comes from the application, so it can be
/// empty, inverted or not a number.
fn scrolled([current, min, max, step]: [f64; 4], lines: i32) -> Option<f64> {
    if ![current, min, max].into_iter().all(f64::is_finite) || max <= min {
        return None;
    }
    let step = if step.is_finite() && step > 0.0 {
        step
    } else {
        (max - min) * 0.05
    };
    Some((current + step * f64::from(lines)).clamp(min, max))
}

/// The first scroll bar that can move, and its new value. The bar of a pane whose
/// content fits has an empty range and must not hide the one that scrolls.
fn first_scrolled(bars: &[[f64; 4]], lines: i32) -> Option<(usize, f64)> {
    bars.iter()
        .enumerate()
        .find_map(|(i, bar)| Some((i, scrolled(*bar, lines)?)))
}

/// Whether a scroll bar moves its content up and down. A toolkit that states no
/// orientation is judged by the bar's shape.
fn scrolls_vertically(state: StateSet, shape: Option<Bounds>) -> bool {
    match (
        state.contains(State::Vertical),
        state.contains(State::Horizontal),
    ) {
        (true, _) => true,
        (false, true) => false,
        (false, false) => shape.is_some_and(|b| b.height > b.width),
    }
}

/// Moves the vertical scroll bar that is the target or one of its children. Any
/// other control with a value, such as a slider, would change what it means.
async fn scroll_in_background(
    connection: &AccessibilityConnection,
    object: &ObjectRefOwned,
    lines: i32,
) -> Result<()> {
    let proxy = object
        .as_accessible_proxy(connection.connection())
        .await
        .map_err(native)?;
    let mut candidates = vec![object.clone()];
    candidates.extend(
        proxy
            .get_children()
            .await
            .map_err(native)?
            .into_iter()
            .take(64),
    );
    let (mut bars, mut ranges) = (Vec::new(), Vec::new());
    for candidate in &candidates {
        let bar = candidate
            .as_accessible_proxy(connection.connection())
            .await
            .map_err(native)?;
        if bar.get_role().await.map_err(native)? != Role::ScrollBar
            || !scrolls_vertically(
                bar.get_state().await.map_err(native)?,
                extents(connection, candidate).await.ok(),
            )
            || !bar
                .get_interfaces()
                .await
                .map_err(native)?
                .contains(Interface::Value)
        {
            continue;
        }
        let value = value_proxy(connection, candidate).await?;
        ranges.push([
            value.current_value().await.map_err(native)?,
            value.minimum_value().await.map_err(native)?,
            value.maximum_value().await.map_err(native)?,
            value.minimum_increment().await.unwrap_or(0.0),
        ]);
        bars.push(value);
    }
    let (index, next) = first_scrolled(&ranges, lines).ok_or_else(|| {
        err(
            "foreground_mismatch",
            "A background scroll needs an accessible vertical scroll bar that can move",
        )
    })?;
    bars[index]
        .set_current_value(next)
        .await
        .map_err(|e| native(e).uncertain())
}

#[cfg(test)]
#[test]
fn a_background_scroll_moves_like_the_wheel_and_stays_in_range() {
    // Button 5, wheel down, is what a positive amount presses in drive mode.
    assert_eq!(scrolled([10.0, 0.0, 100.0, 3.0], 2), Some(16.0));
    assert_eq!(scrolled([10.0, 0.0, 100.0, 3.0], -20), Some(0.0));
    assert_eq!(scrolled([50.0, 0.0, 100.0, 0.0], 1), Some(55.0));
    assert_eq!(scrolled([95.0, 0.0, 100.0, 10.0], 1), Some(100.0));
    // Nothing to scroll: writing a value there would claim input that did nothing.
    let fixed = [
        [0.0, 0.0, 0.0, 1.0],
        [0.0, 9.0, 1.0, 1.0],
        [0.0, 0.0, f64::NAN, 1.0],
    ];
    assert_eq!(first_scrolled(&fixed, 1), None);
    // Such a bar beside one that can move does not stop the scroll.
    let [empty, inverted, _] = fixed;
    let bars = [empty, inverted, [10.0, 0.0, 100.0, 3.0]];
    assert_eq!(first_scrolled(&bars, 2), Some((2, 16.0)));
}

#[cfg(test)]
#[test]
fn horizontal_scroll_bars_are_not_used_for_vertical_scrolling() {
    let shape = |width, height| {
        Some(Bounds {
            x: 0.0,
            y: 0.0,
            width,
            height,
        })
    };
    let none = StateSet::empty();
    assert!(scrolls_vertically(
        State::Vertical.into(),
        shape(100.0, 9.0)
    ));
    assert!(!scrolls_vertically(
        State::Horizontal.into(),
        shape(9.0, 100.0)
    ));
    assert!(scrolls_vertically(none, shape(9.0, 100.0)));
    assert!(!scrolls_vertically(none, shape(100.0, 9.0)));
    assert!(!scrolls_vertically(none, None));
}

#[cfg(test)]
#[test]
fn a_pressed_toggle_button_is_on() {
    let state = |role, state: StateSet| toggle_state(role, state).unwrap();
    assert_eq!(state(Role::ToggleButton, State::Pressed.into()), "on");
    assert_eq!(state(Role::ToggleButton, State::Checked.into()), "on");
    assert_eq!(state(Role::ToggleButton, StateSet::empty()), "off");
    // Pressed on a check box is only the mouse button being held on it.
    assert_eq!(state(Role::CheckBox, State::Pressed.into()), "off");
}

#[allow(clippy::too_many_arguments)]
async fn act(
    display: &Display,
    connection: &AccessibilityConnection,
    window: &Window,
    node: &Node,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
    mode: SessionMode,
    dispatching: &Cell<bool>,
) -> Result<Receipt> {
    let mut pointer_motion =
        display.check_semantic_input(expected_input)? == Interference::PointerMotion;
    action.validate()?;
    if matches!(action.kind, ActionKind::KeyChord) {
        check_chord_scope(
            action.modifiers.as_deref().unwrap_or_default(),
            chord_key(action.key.as_deref())?,
        )?;
    }
    let fresh = display.window(u32::try_from(window.window_id).map_err(native)?)?;
    if fresh.process_identity != window.process_identity || !fresh.bounds.near(window.bounds, 1.0) {
        return Err(err("window_changed", "Window changed; observe again"));
    }
    let (nodes, objects, complete) = tree(display, connection, &fresh).await?;
    if !complete {
        return Err(err(
            "tree_incomplete",
            "Cannot act using an incomplete tree",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let index = nodes
        .iter()
        .position(|n| n.handle == node.handle)
        .ok_or_else(|| err("target_missing", "Target handle disappeared"))?;
    if !same_target(node, &nodes[index]) {
        return Err(err("target_changed", "Target identity or geometry changed"));
    }
    let object = &objects[index];
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action));
    }
    let background = mode == SessionMode::Background;
    let dispatched_at_ms = now_ms();
    // Input may reach the application from here on.
    dispatching.set(true);
    let dispatch_started = Instant::now();
    let mut used_xtest = false;
    match action.kind {
        ActionKind::Press => {
            let proxy = action_proxy(connection, object).await?;
            let actions = proxy.get_actions().await.map_err(native)?;
            let indices: Vec<_> = actions
                .iter()
                .enumerate()
                .filter(|(_, a)| ["click", "press", "activate"].contains(&a.name.as_str()))
                .map(|(i, _)| i)
                .collect();
            if indices.len() != 1 {
                return Err(err(
                    "action_ambiguous",
                    "Target requires one exact activation action",
                ));
            }
            pointer_motion |=
                display.check_semantic_input(expected_input)? == Interference::PointerMotion;
            if !proxy
                .do_action(indices[0] as i32)
                .await
                .map_err(|e| native(e).uncertain())?
            {
                return Err(err("action_failed", "AT-SPI rejected activation").uncertain());
            }
        }
        ActionKind::SetValue => {
            if !nodes[index].editable {
                return Err(err("not_editable", "Target is not editable"));
            }
            let interfaces = object
                .as_accessible_proxy(connection.connection())
                .await
                .map_err(native)?
                .get_interfaces()
                .await
                .map_err(native)?;
            if interfaces.contains(Interface::EditableText) {
                pointer_motion |=
                    display.check_semantic_input(expected_input)? == Interference::PointerMotion;
                if !editable_proxy(connection, object)
                    .await?
                    .set_text_contents(
                        action
                            .text
                            .as_deref()
                            .ok_or_else(|| err("invalid_action", "Text required"))?,
                    )
                    .await
                    .map_err(|e| native(e).uncertain())?
                {
                    return Err(
                        err("action_failed", "AT-SPI rejected text replacement").uncertain()
                    );
                }
            } else if background {
                return Err(keyboard_unavailable());
            } else {
                keyboard_text(
                    display,
                    connection,
                    &fresh,
                    object,
                    node,
                    action,
                    expected_input,
                )
                .await?;
                used_xtest = true;
            }
        }
        ActionKind::TypeText => {
            if !nodes[index].editable {
                return Err(err("not_editable", "Target is not editable"));
            }
            let proxy = object
                .as_accessible_proxy(connection.connection())
                .await
                .map_err(native)?;
            if !background
                && !proxy
                    .get_state()
                    .await
                    .map_err(native)?
                    .contains(State::Focused)
            {
                return Err(err(
                    "focus_required",
                    "Text insertion requires the target already focused",
                ));
            }
            let text = action
                .text
                .as_deref()
                .ok_or_else(|| err("invalid_action", "Text required"))?;
            let content = text_proxy(connection, object).await?;
            // Without the focus there is no caret to speak of: append.
            let caret = if background {
                content.character_count().await
            } else {
                content.caret_offset().await
            }
            .map_err(native)?;
            let interfaces = proxy.get_interfaces().await.map_err(native)?;
            if interfaces.contains(Interface::EditableText) {
                pointer_motion |=
                    display.check_semantic_input(expected_input)? == Interference::PointerMotion;
                if !editable_proxy(connection, object)
                    .await?
                    .insert_text(caret, text, text.chars().count() as i32)
                    .await
                    .map_err(|e| native(e).uncertain())?
                {
                    return Err(err("action_failed", "AT-SPI rejected text insertion").uncertain());
                }
            } else if background {
                return Err(keyboard_unavailable());
            } else {
                keyboard_text(
                    display,
                    connection,
                    &fresh,
                    object,
                    node,
                    action,
                    expected_input,
                )
                .await?;
                used_xtest = true;
            }
        }
        ActionKind::Click | ActionKind::Scroll if background => {
            let Some(lines) = action
                .scroll_y
                .filter(|_| matches!(action.kind, ActionKind::Scroll))
            else {
                return Err(err(
                    "foreground_mismatch",
                    "A background session cannot use the pointer",
                ));
            };
            pointer_motion |=
                display.check_semantic_input(expected_input)? == Interference::PointerMotion;
            scroll_in_background(connection, object, lines).await?;
        }
        ActionKind::Click | ActionKind::Scroll => {
            display.check_input(expected_input)?;
            let b = node
                .bounds
                .ok_or_else(|| err("geometry_unavailable", "Target has no bounds"))?;
            let x = action.x.unwrap_or(b.x + b.width / 2.);
            let y = action.y.unwrap_or(b.y + b.height / 2.);
            let root = &objects[0];
            let hit = component(connection, root)
                .await?
                .get_accessible_at_point(x as i32, y as i32, CoordType::Screen)
                .await
                .map_err(native)?;
            if &hit != object {
                return Err(err(
                    "hit_test_unknown",
                    "Cannot establish that the exact target receives pointer input",
                ));
            }
            display.check_input(expected_input)?;
            display.pointer(&fresh, b, action, || Ok(()))?;
            used_xtest = true;
        }
        ActionKind::RunCommand | ActionKind::RunScript | ActionKind::EvalBrowserScript => {
            return Err(err("invalid_action", "Scripts run in the sandbox only"));
        }
        ActionKind::KeyChord if background => return Err(keyboard_unavailable()),
        ActionKind::KeyChord => {
            keyboard_chord(
                display,
                connection,
                &fresh,
                object,
                &nodes[index],
                action,
                expected_input,
            )
            .await?;
            used_xtest = true;
        }
        ActionKind::DomQuery
        | ActionKind::DomWrite
        | ActionKind::DomReadback
        | ActionKind::DomFrameState => {
            return Err(err(
                "unsupported_action",
                "DOM actions require a browser DOM adapter",
            ));
        }
    }
    let post_stamp = if used_xtest {
        // The input is already delivered: a baseline that cannot be read must
        // not be reported as an action that was never sent.
        Some(display.snapshot_input().map_err(DesktopError::uncertain)?)
    } else {
        None
    };
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: false,
        pointer_motion,
        input_stamp: post_stamp,
        script_result: None,
        timings: ReceiptTimings::dispatched(dispatch_started),
        readback: None,
    })
}
/// The keyboard as it was when the strokes were planned.
struct KeyboardMap {
    first: u8,
    count: u8,
    mapping: GetKeyboardMappingReply,
    modifiers: GetModifierMappingReply,
}

impl KeyboardMap {
    fn read(display: &Display) -> Result<Self> {
        let first = display.connection.setup().min_keycode;
        let count = display
            .connection
            .setup()
            .max_keycode
            .checked_sub(first)
            .and_then(|n| n.checked_add(1))
            .ok_or_else(|| err("keyboard_mapping_unavailable", "Invalid X11 keycode range"))?;
        Ok(Self {
            first,
            count,
            mapping: display
                .connection
                .get_keyboard_mapping(first, count)
                .map_err(native)?
                .reply()
                .map_err(native)?,
            modifiers: display
                .connection
                .get_modifier_mapping()
                .map_err(native)?
                .reply()
                .map_err(native)?,
        })
    }

    /// Whether the next stroke reaches exactly this window and means what was
    /// planned: nothing else is held and the keyboard is still mapped the same.
    fn check_ready(&self, display: &Display, window: &Window) -> Result<()> {
        let current = display.window(u32::try_from(window.window_id).map_err(native)?)?;
        if current.process_identity != window.process_identity
            || !current.foreground
            || !current.bounds.near(window.bounds, 0.0)
        {
            return Err(err(
                "foreground_mismatch",
                "Keyboard target lost exact foreground window ownership",
            ));
        }
        display.unobscured(&current)?;
        let focus = display
            .connection
            .get_input_focus()
            .map_err(native)?
            .reply()
            .map_err(native)?;
        if u64::from(focus.focus) != window.window_id {
            return Err(err(
                "focus_required",
                "Native keyboard recipient is not the attached X11 window",
            ));
        }
        let keys = display
            .connection
            .query_keymap()
            .map_err(native)?
            .reply()
            .map_err(native)?;
        let pointer = display
            .connection
            .query_pointer(display.root)
            .map_err(native)?
            .reply()
            .map_err(native)?;
        if keys.keys.iter().any(|v| *v != 0) || u16::from(pointer.mask) != 0 {
            return Err(err(
                "keyboard_busy",
                "User input or modifiers are held; physical keyboard input is refused",
            ));
        }
        let fresh = Self::read(display)?;
        if fresh.count != self.count
            || fresh.mapping.keysyms_per_keycode != self.mapping.keysyms_per_keycode
            || fresh.mapping.keysyms != self.mapping.keysyms
            || fresh.modifiers.keycodes != self.modifiers.keycodes
        {
            return Err(err(
                "keyboard_mapping_changed",
                "Keyboard mapping changed before typing",
            ));
        }
        Ok(())
    }
}

/// Presses and releases one stroke. Every failure is uncertain: part of it may
/// have been delivered.
fn send_stroke(display: &Display, stroke: &crate::keyboard::Stroke) -> Result<()> {
    let mut pressed = Vec::new();
    let mut cookies = Vec::new();
    let mut failure = None;
    for code in stroke
        .modifiers
        .iter()
        .copied()
        .chain(std::iter::once(stroke.code))
    {
        pressed.push(code);
        match display
            .connection
            .xtest_fake_input(2, code, 0, display.root, 0, 0, 0)
        {
            Ok(cookie) => cookies.push(cookie),
            Err(e) => {
                failure = Some(native(e));
                break;
            }
        }
    }
    // Queue releases before waiting for any server acknowledgement. A
    // stalled response must not leave our modifier pressed while we wait.
    for code in pressed.into_iter().rev() {
        match display
            .connection
            .xtest_fake_input(3, code, 0, display.root, 0, 0, 0)
        {
            Ok(cookie) => cookies.push(cookie),
            Err(e) => failure = Some(native(e)),
        }
    }
    if let Err(e) = display.connection.flush() {
        failure = Some(native(e));
    }
    for cookie in cookies {
        if let Err(e) = cookie.check() {
            failure = Some(native(e));
        }
    }
    match failure {
        Some(e) => Err(e.uncertain()),
        None => Ok(()),
    }
}

async fn keyboard_chord(
    display: &Display,
    connection: &AccessibilityConnection,
    window: &Window,
    object: &ObjectRefOwned,
    node: &Node,
    action: &Action,
    expected_input: &InputStamp,
) -> Result<()> {
    let key = chord_key(action.key.as_deref())?;
    let held = action.modifiers.as_deref().unwrap_or_default();
    let keyboard = KeyboardMap::read(display)?;
    let stroke = crate::keyboard::plan_chord(
        keyboard.first,
        keyboard.mapping.keysyms_per_keycode,
        &keyboard.mapping.keysyms,
        &keyboard.modifiers.keycodes,
        held,
        key,
    )?;
    let focused = object
        .as_accessible_proxy(connection.connection())
        .await
        .map_err(native)?
        .get_state()
        .await
        .map_err(native)?
        .contains(State::Focused);
    chord_recipient(node, focused)?;
    keyboard.check_ready(display, window)?;
    display.check_input(expected_input)?;
    send_stroke(display, &stroke)
}

async fn keyboard_text(
    display: &Display,
    connection: &AccessibilityConnection,
    window: &Window,
    object: &ObjectRefOwned,
    node: &Node,
    action: &Action,
    expected_input: &InputStamp,
) -> Result<()> {
    display.check_input(expected_input)?;
    let keyboard = KeyboardMap::read(display)?;
    let text = action
        .text
        .as_deref()
        .ok_or_else(|| err("invalid_action", "Text required"))?;
    // Build the complete sequence before focus or any physical input. A single
    // unsupported character rejects the entire operation without partial typing.
    let strokes = crate::keyboard::plan(
        keyboard.first,
        keyboard.mapping.keysyms_per_keycode,
        &keyboard.mapping.keysyms,
        &keyboard.modifiers.keycodes,
        text,
        matches!(action.kind, ActionKind::SetValue),
    )?;
    let bounds = node
        .bounds
        .ok_or_else(|| err("geometry_unavailable", "Editable target has no bounds"))?;
    let x = i16::try_from((bounds.x + bounds.width / 2.0).round() as i64).map_err(native)?;
    let y = i16::try_from((bounds.y + bounds.height / 2.0).round() as i64).map_err(native)?;
    display.exact_pointer_recipient(window, x, y)?;
    let proxy = object
        .as_accessible_proxy(connection.connection())
        .await
        .map_err(native)?;
    let target_component = component(connection, object).await?;
    if !target_component.grab_focus().await.map_err(native)? {
        return Err(err("focus_required", "Editable target refused focus"));
    }
    let mut delivered = false;
    for stroke in strokes {
        let guard = async {
            keyboard.check_ready(display, window)?;
            let state = proxy.get_state().await.map_err(native)?;
            if !extents(connection, object).await?.near(bounds, 0.0)
                || ![
                    State::Focused,
                    State::Editable,
                    State::Enabled,
                    State::Sensitive,
                ]
                .into_iter()
                .all(|required| state.contains(required))
            {
                return Err(err(
                    "focus_required",
                    "Exact editable target is no longer focused",
                ));
            }
            Ok(())
        }
        .await;
        if let Err(e) = guard {
            return Err(if delivered { e.uncertain() } else { e });
        }
        send_stroke(display, &stroke)?;
        delivered = true;
    }
    Ok(())
}
#[allow(clippy::too_many_arguments)]
async fn act_visual(
    display: &Display,
    connection: &AccessibilityConnection,
    window: &Window,
    visual: &VisualMatch,
    anchor: &VisualAnchor,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
    mode: SessionMode,
    dispatching: &Cell<bool>,
) -> Result<Receipt> {
    display.check_input(expected_input)?;
    let fresh = display.window(u32::try_from(window.window_id).map_err(native)?)?;
    if fresh.process_identity != window.process_identity
        || !fresh.bounds.near(window.bounds, 0.0)
        || fresh.scale != window.scale
    {
        return Err(err(
            "window_changed",
            "Visual window identity or geometry changed",
        ));
    }
    if mode != SessionMode::DryRun && !fresh.foreground {
        return Err(err(
            "foreground_mismatch",
            "Visual action requires the foreground window",
        ));
    }
    let (nodes, _, complete) = tree(display, connection, &fresh).await?;
    if !complete {
        return Err(err(
            "tree_incomplete",
            "Visual action requires a complete observation",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let capture = display.capture(&fresh)?;
    let (x, y) = revalidate_visual(&fresh, &capture, expected_nodes, anchor, visual, action)?;
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action));
    }
    let mut derived = action.clone();
    derived.x = Some(x);
    derived.y = Some(y);
    let dispatched_at_ms = now_ms();
    // Input may reach the application from here on.
    dispatching.set(true);
    let dispatch_started = Instant::now();
    display.check_input(expected_input)?;
    display.pointer(&fresh, visual.screen_bounds, &derived, || {
        let after = display.window(u32::try_from(window.window_id).map_err(native)?)?;
        if after.process_identity != fresh.process_identity || !after.foreground {
            return Err(err(
                "foreground_mismatch",
                "Visual target lost foreground ownership after pointer movement",
            ));
        }
        revalidate_visual(
            &after,
            &display.capture(&after)?,
            expected_nodes,
            anchor,
            visual,
            action,
        )
        .map(|_| ())
    })?;
    let post_stamp = display.snapshot_input().map_err(DesktopError::uncertain)?;
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: false,
        // Coordinate-addressed clicks refuse every input change, so a receipt
        // from this path never reports pointer motion.
        pointer_motion: false,
        input_stamp: Some(post_stamp),
        script_result: None,
        timings: ReceiptTimings::dispatched(dispatch_started),
        readback: None,
    })
}

/// Like [`block_on_bounded`] for an action, which sets the flag before its first
/// input. From then on a timeout leaves the outcome unknown and says so: it is
/// never reported as nothing sent.
fn block_on_dispatch<T>(
    rt: &tokio::runtime::Runtime,
    deadline: Instant,
    action: impl AsyncFnOnce(&Cell<bool>) -> Result<T>,
) -> Result<T> {
    let dispatching = Cell::new(false);
    block_on_bounded(rt, deadline, action(&dispatching)).map_err(|e| {
        if dispatching.get() && e.code == "accessibility_timeout" {
            e.uncertain()
        } else {
            e
        }
    })
}

fn block_on_bounded<T, F: Future<Output = Result<T>>>(
    rt: &tokio::runtime::Runtime,
    deadline: Instant,
    fut: F,
) -> Result<T> {
    let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
        return Err(err(
            "accessibility_timeout",
            "AT-SPI operation deadline exceeded",
        ));
    };
    rt.block_on(async {
        tokio::time::timeout(remaining, fut).await.map_err(|_| {
            err(
                "accessibility_timeout",
                "AT-SPI operation deadline exceeded",
            )
        })?
    })
}

/// Live X11 + AT-SPI adapter for `desktop_core::capture_flow`.
struct LinuxSource<'a> {
    display: &'a Display,
    connection: &'a AccessibilityConnection,
    rt: &'a tokio::runtime::Runtime,
    window_id: u32,
    deadline: Instant,
}

impl CaptureSource for LinuxSource<'_> {
    fn window(&mut self) -> Result<Window> {
        self.display.window(self.window_id)
    }

    fn tree(&mut self, window: &Window) -> Result<TreeRead> {
        let fresh = self.display.window(self.window_id)?;
        if fresh.process_identity != window.process_identity {
            return Err(err(
                "process_changed",
                "Application process identity changed",
            ));
        }
        let (nodes, _, complete) = block_on_bounded(
            self.rt,
            self.deadline,
            tree(self.display, self.connection, &fresh),
        )?;
        Ok(TreeRead {
            nodes,
            complete,
            foreground: fresh.foreground,
        })
    }

    fn image(&mut self, window: &Window) -> Result<(Window, Screenshot)> {
        let screenshot = self.display.capture(window)?;
        let captured = self.display.window(self.window_id)?;
        Ok((captured, screenshot))
    }

    fn now_ms(&self) -> u64 {
        now_ms()
    }

    fn pause_ms(&mut self, ms: u64) {
        std::thread::sleep(Duration::from_millis(ms));
    }
}

fn execute_probe(rt: &tokio::runtime::Runtime, deadline: Instant) -> Result<Value> {
    let session = SessionKind::detect();
    let a11y = block_on_bounded(rt, deadline, async {
        atspi::connection::read_session_accessibility()
            .await
            .map_err(native)
    });
    let screen_reader = block_on_bounded(rt, deadline, screen_reader_enabled());

    if session == SessionKind::Wayland {
        let portal = block_on_bounded(rt, deadline, async { Ok(probe_portal().await) })
            .unwrap_or(PortalAvailability::NONE);
        return Ok(json!({
            "protocol_version": 1,
            "action_readback": true,
            "sensitive_action_hint": true,
            "platform": "linux",
            "architecture": std::env::consts::ARCH,
            "session": session.as_str(),
            "wayland_portal": wayland::probe_json(portal, pipewire_available()),
            "external_input": {
                "implementation": "unavailable",
                "continuous": false,
                "qualification": "not_tested"
            },
            "screen_capture": {
                "backend": "xdg_desktop_portal_screencast",
                "scope": "private_window",
                "state": "unavailable"
            },
            "accessibility": {
                "backend": "atspi",
                "state": match a11y { Ok(true) => "enabled", Ok(false) => "disabled", Err(_) => "unavailable" },
                "screen_reader_enabled": screen_reader.as_ref().ok(),
                "accesskit_activation": match screen_reader { Ok(true) => "enabled", Ok(false) => "inactive", Err(_) => "unavailable" }
            },
            "qualification": "not_tested"
        }));
    }

    let display = Display::new(SessionMode::Drive);
    let external_input = match &display {
        Ok(d) => json!({
            "implementation": "bounded_x11_sync_counter",
            "device_idle_counters": d.input_guard.has_device_counters(),
            "continuous": false,
            "stored_data": "counters_only",
            "qualification": "not_tested"
        }),
        Err(_) => json!({
            "implementation": "unavailable",
            "continuous": false,
            "qualification": "not_tested"
        }),
    };
    Ok(json!({
        "protocol_version": 1,
        "action_readback": true,
        "sensitive_action_hint": true,
        "platform": "linux",
        "architecture": std::env::consts::ARCH,
        "session": session.as_str(),
        "external_input": external_input,
        "screen_capture": {
            "backend": "x11_get_image",
            "scope": "unoccluded_window",
            "state": if display.is_ok() { "available" } else { "unavailable" },
            "pre_encode_password_masking": true
        },
        "ocr": {
            "backend": "tesseract",
            "state": if crate::ocr::TesseractOcrEngine::is_available() { "available" } else { "unavailable" }
        },
        "accessibility": {
            "backend": "atspi",
            "state": match a11y { Ok(true) => "enabled", Ok(false) => "disabled", Err(_) => "unavailable" },
            "screen_reader_enabled": screen_reader.as_ref().ok(),
            "accesskit_activation": match screen_reader { Ok(true) => "enabled", Ok(false) => "inactive", Err(_) => "unavailable" }
        },
        "qualification": "not_tested"
    }))
}

pub fn execute(request: WorkerRequest) -> Result<Value> {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .map_err(native)?;
    let started = Instant::now();
    let deadline = started + WORKER_TIMEOUT;

    if request.op == "probe" {
        return execute_probe(&rt, deadline);
    }

    let display = Display::new(request.mode)?;
    let a11y_enabled = block_on_bounded(&rt, deadline, async {
        atspi::connection::read_session_accessibility()
            .await
            .map_err(native)
    })?;
    if !a11y_enabled {
        return Err(err(
            "accessibility_disabled",
            "AT-SPI accessibility is not enabled in this desktop session",
        ));
    }
    let connection = block_on_bounded(&rt, deadline, async {
        AccessibilityConnection::new().await.map_err(native)
    })?;

    match request.op.as_str() {
        "attach" => {
            let payload = request
                .attach
                .ok_or_else(|| err("invalid_request", "Attach required"))?;
            let window = display.attach(&payload)?;
            let mut window = if payload.focus {
                block_on_bounded(&rt, deadline, focus_window(&display, &window))?
            } else {
                window
            };
            block_on_bounded(&rt, deadline, root(&display, &connection, &window))?;
            let window_id = u32::try_from(window.window_id).map_err(native)?;
            let mut source = LinuxSource {
                display: &display,
                connection: &connection,
                rt: &rt,
                window_id,
                deadline,
            };
            let settled = settle_attach(&mut source, &window, ATTACH_SETTLE, payload.focus)?;
            window.foreground = settled.foreground;
            serde_json::to_value(window).map_err(native)
        }
        "focus" => {
            let window = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            serde_json::to_value(block_on_bounded(
                &rt,
                deadline,
                focus_window(&display, &window),
            )?)
            .map_err(native)
        }
        "observe" => {
            let input_stamp = display.snapshot_input()?;
            let mut pointer_motion = false;
            if let Some(expected) = request.expected_input.as_ref() {
                pointer_motion =
                    input_guard::classify(expected, &input_stamp)? == Interference::PointerMotion;
            }
            let expected = request
                .window
                .as_ref()
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let window_id = u32::try_from(expected.window_id).map_err(native)?;
            let mut source = LinuxSource {
                display: &display,
                connection: &connection,
                rt: &rt,
                window_id,
                deadline,
            };
            let mut observation = observe_requested(
                &mut source,
                &crate::ocr::TesseractOcrEngine::default(),
                &request,
            )?;
            pointer_motion |=
                display.check_semantic_input(&input_stamp)? == Interference::PointerMotion;
            observation.input_stamp = Some(input_stamp);
            observation.pointer_motion = pointer_motion;
            serde_json::to_value(observation).map_err(native)
        }
        "act" => {
            let expected_input = request.expected_input.ok_or_else(|| {
                err(
                    "input_guard_missing",
                    "X11 external-input admission baseline required",
                )
            })?;
            let window = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let action = request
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
            request.mode.admit(&target)?;
            let mut receipt = match &target {
                ResolvedTarget::Semantic { node } => {
                    block_on_dispatch(&rt, deadline, async |dispatching| {
                        act(
                            &display,
                            &connection,
                            &window,
                            node,
                            &action,
                            &expected_state,
                            &expected_nodes,
                            &expected_input,
                            request.mode,
                            dispatching,
                        )
                        .await
                    })?
                }
                ResolvedTarget::Visual { visual } => {
                    block_on_dispatch(&rt, deadline, async |dispatching| {
                        act_visual(
                            &display,
                            &connection,
                            &window,
                            visual,
                            request
                                .visual_anchor
                                .as_ref()
                                .ok_or_else(|| err("invalid_request", "Visual anchor required"))?,
                            &action,
                            &expected_state,
                            &expected_nodes,
                            &expected_input,
                            request.mode,
                            dispatching,
                        )
                        .await
                    })?
                }
            };
            let mut source = LinuxSource {
                display: &display,
                connection: &connection,
                rt: &rt,
                window_id: u32::try_from(window.window_id).map_err(native)?,
                // One walk more than the readback waits; the action is sent, so
                // its receipt must not wait for a provider that hangs.
                deadline: deadline
                    .min(Instant::now() + Duration::from_millis(2 * READBACK_WINDOW_MS)),
            };
            read_back(
                &mut source,
                &window,
                &expected_nodes,
                &target,
                &action,
                elapsed_ms(started),
                &mut receipt,
            );
            serde_json::to_value(receipt).map_err(native)
        }
        _ => Err(err("unknown_operation", "Unknown native helper operation")),
    }
}
async fn focus_window(display: &Display, window: &Window) -> Result<Window> {
    let id = u32::try_from(window.window_id).map_err(native)?;
    let fresh = display.window(id)?;
    if fresh.process_identity != window.process_identity {
        return Err(err(
            "process_changed",
            "Application process identity changed",
        ));
    }
    let event =
        ClientMessageEvent::new(32, id, display.atom("_NET_ACTIVE_WINDOW")?, [2, 0, 0, 0, 0]);
    display
        .connection
        .send_event(
            false,
            display.root,
            EventMask::SUBSTRUCTURE_REDIRECT | EventMask::SUBSTRUCTURE_NOTIFY,
            event,
        )
        .map_err(native)?
        .check()
        .map_err(native)?;
    display.connection.flush().map_err(native)?;
    for _ in 0..50 {
        let focused = display.window(id)?;
        if focused.foreground {
            return Ok(focused);
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    Err(err(
        "foreground_denied",
        "Window manager declined exact window activation",
    ))
}

#[cfg(test)]
fn test_runtime() -> tokio::runtime::Runtime {
    tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .unwrap()
}

#[cfg(test)]
#[test]
fn only_a_timeout_before_dispatch_is_reported_as_nothing_sent() {
    let run = |sent: bool| {
        let deadline = Instant::now() + Duration::from_millis(5);
        block_on_dispatch(&test_runtime(), deadline, async |dispatching| {
            dispatching.set(sent);
            std::future::pending::<Result<()>>().await
        })
        .unwrap_err()
    };
    let before = run(false);
    assert_eq!(before.code, "accessibility_timeout");
    assert_eq!(before.delivery, err("x", "x").delivery);
    let after = run(true);
    assert_eq!(after.code, "accessibility_timeout");
    assert_eq!(after.delivery, err("x", "x").uncertain().delivery);
}

#[cfg(test)]
#[test]
fn an_application_that_hangs_after_dispatch_costs_only_the_readback() {
    struct Hung(tokio::runtime::Runtime, Window);
    impl CaptureSource for Hung {
        fn window(&mut self) -> Result<Window> {
            Ok(self.1.clone())
        }
        fn tree(&mut self, _: &Window) -> Result<TreeRead> {
            block_on_bounded(
                &self.0,
                Instant::now() + Duration::from_millis(5),
                std::future::pending(),
            )
        }
        fn image(&mut self, _: &Window) -> Result<(Window, Screenshot)> {
            panic!("a readback takes no image")
        }
        fn now_ms(&self) -> u64 {
            now_ms()
        }
        fn pause_ms(&mut self, ms: u64) {
            std::thread::sleep(Duration::from_millis(ms));
        }
    }
    let action: Action = serde_json::from_value(json!({
        "action_id":"a","observation_id":"o","target_id":"t","kind":"press","effect":"read"
    }))
    .unwrap();
    let window = Window {
        pid: 1,
        window_id: 2,
        title: "hung".into(),
        process_identity: "fixture".into(),
        bounds: Bounds {
            x: 0.0,
            y: 0.0,
            width: 10.0,
            height: 10.0,
        },
        foreground: true,
        scale: 1.0,
    };
    let mut receipt = Receipt {
        delivery: Delivery::Sent,
        ..Receipt::dry_run(&action)
    };
    read_back(
        &mut Hung(test_runtime(), window.clone()),
        &window,
        &[],
        &ResolvedTarget::Semantic {
            node: Node::default(),
        },
        &action,
        0,
        &mut receipt,
    );
    assert_eq!(receipt.delivery, Delivery::Sent);
    let readback = receipt.readback.unwrap();
    assert!(!receipt.verified && !readback.observed && !readback.changed);
}

#[cfg(test)]
#[test]
fn unnamed_root_requires_unique_native_window_and_exact_window_role_and_geometry() {
    let window = Window {
        pid: 1,
        window_id: 2,
        title: "selected".into(),
        process_identity: "fixture".into(),
        bounds: Bounds {
            x: 5.0,
            y: 56.0,
            width: 953.0,
            height: 758.0,
        },
        foreground: true,
        scale: 1.0,
    };
    assert!(root_matches(&window, Role::Frame, "", window.bounds, 1));
    assert!(root_matches(
        &window,
        Role::Window,
        "selected",
        window.bounds,
        2
    ));
    assert!(!root_matches(&window, Role::Frame, "", window.bounds, 2));
    assert!(!root_matches(
        &window,
        Role::Frame,
        "other",
        window.bounds,
        1
    ));
    assert!(!root_matches(
        &window,
        Role::Button,
        "selected",
        window.bounds,
        1
    ));
    let mut moved = window.bounds;
    moved.x += 1.0;
    assert!(!root_matches(&window, Role::Frame, "selected", moved, 1));
    let mut untitled = window;
    untitled.title.clear();
    assert!(!root_matches(
        &untitled,
        Role::Frame,
        "",
        untitled.bounds,
        2
    ));
}

#[cfg(test)]
#[test]
fn linux_attach_settle_and_observe_bracketed_enforce_stability_contract() {
    use std::collections::VecDeque;

    struct ScriptedSource {
        window: Window,
        trees: VecDeque<TreeRead>,
        last: Option<TreeRead>,
        clock: u64,
        walks: usize,
        images: usize,
    }
    impl CaptureSource for ScriptedSource {
        fn window(&mut self) -> Result<Window> {
            Ok(self.window.clone())
        }
        fn tree(&mut self, _window: &Window) -> Result<TreeRead> {
            self.walks += 1;
            if let Some(next) = self.trees.pop_front() {
                self.last = Some(next);
            }
            Ok(self.last.clone().expect("scripted tree"))
        }
        fn image(&mut self, _window: &Window) -> Result<(Window, Screenshot)> {
            self.images += 1;
            Ok((
                self.window.clone(),
                Screenshot {
                    mime_type: "image/png".into(),
                    base64: "AAAA".into(),
                    width: 953,
                    height: 758,
                    delta_rect: None,
                },
            ))
        }
        fn now_ms(&self) -> u64 {
            self.clock
        }
        fn pause_ms(&mut self, ms: u64) {
            self.clock += ms;
        }
    }

    let make_tree = |count: usize| TreeRead {
        nodes: (0..count)
            .map(|i| Node {
                id: format!("n{i}"),
                role: "button".into(),
                name: format!("Item {i}"),
                value: None,
                identifier: None,
                parent: None,
                bounds: None,
                enabled: true,
                editable: false,
                actions: vec!["press".into()],
                handle: NodeHandle::os_path(vec![i as u32]),
                ..Node::default()
            })
            .collect(),
        complete: true,
        foreground: true,
    };
    let window = Window {
        pid: 42,
        window_id: 99,
        title: "Jarvis Bank".into(),
        process_identity: "42:100:/usr/bin/jarvis-bank".into(),
        bounds: Bounds {
            x: 0.0,
            y: 0.0,
            width: 953.0,
            height: 758.0,
        },
        foreground: true,
        scale: 1.0,
    };

    // settle_attach waits for a growing tree to stabilize without capturing images.
    let mut attach_src = ScriptedSource {
        window: window.clone(),
        trees: VecDeque::from([make_tree(1), make_tree(2), make_tree(2)]),
        last: None,
        clock: 1_000,
        walks: 0,
        images: 0,
    };
    let settled = settle_attach(&mut attach_src, &window, ATTACH_SETTLE, true).unwrap();
    assert_eq!(settled.nodes.len(), 2);
    assert_eq!(attach_src.walks, 4);
    assert_eq!(attach_src.images, 0);

    // observe_bracketed brackets one image between two equal trees and refuses drift.
    let mut ok_src = ScriptedSource {
        window: window.clone(),
        trees: VecDeque::from([make_tree(2), make_tree(2)]),
        last: None,
        clock: 2_000,
        walks: 0,
        images: 0,
    };
    let obs = desktop_core::observe_bracketed(&mut ok_src, &window.process_identity).unwrap();
    assert_eq!(obs.nodes.len(), 2);
    assert_eq!(ok_src.images, 1);

    let mut drift_src = ScriptedSource {
        window: window.clone(),
        trees: VecDeque::from([make_tree(1), make_tree(2)]),
        last: None,
        clock: 3_000,
        walks: 0,
        images: 0,
    };
    let err =
        desktop_core::observe_bracketed(&mut drift_src, &window.process_identity).unwrap_err();
    assert_eq!(err.code, "observation_inconsistent");
}

#[cfg(test)]
#[test]
#[ignore = "requires MANVI_LINUX_DIAGNOSTIC_PID for one owned synthetic X11 window"]
fn diagnostic_selected_window_roots() {
    let pid: u32 = std::env::var("MANVI_LINUX_DIAGNOSTIC_PID")
        .expect("explicit synthetic window PID required")
        .parse()
        .expect("PID must be numeric");
    tokio::runtime::Builder::new_current_thread().enable_time().build().unwrap().block_on(async {
        tokio::time::timeout(Duration::from_secs(10), async {
            let display = Display::new(SessionMode::Drive).unwrap();
            let window = display.attach(&Attach { pid, window_id: None, focus: false, ..Attach::default() }).unwrap();
            println!("selected_x11_window={}", serde_json::to_string(&window).unwrap());
            let connection = AccessibilityConnection::new().await.unwrap();
            let registry = connection.root_accessible_on_registry().await.unwrap();
            let apps = registry.get_children().await.unwrap();
            assert!(apps.len() <= MAX_NODES);
            let bus = zbus::fdo::DBusProxy::new(connection.connection()).await.unwrap();
            let mut matched_apps = 0;
            for app in apps {
                let Some(name) = app.name() else { continue; };
                let owner = bus.get_connection_unix_process_id(name.clone().into()).await.unwrap();
                if owner != pid { continue; }
                matched_apps += 1;
                let proxy = app.as_accessible_proxy(connection.connection()).await.unwrap();
                let children = proxy.get_children().await.unwrap();
                assert!(children.len() <= MAX_NODES);
                println!("selected_atspi_application={}",json!({"pid":owner,"bus":name.to_string(),"path":app.path().to_string(),"children":children.len()}));
                for child in children {
                    let accessible = child.as_accessible_proxy(connection.connection()).await.unwrap();
                    let name = accessible.name().await;
                    let role = accessible.get_role().await;
                    let bounds = extents(&connection,&child).await;
                    println!("selected_atspi_child={}",json!({"path":child.path().to_string(),"name":format!("{name:?}"),"role":format!("{role:?}"),"bounds":format!("{bounds:?}")}));
                }
            }
            println!("selected_atspi_app_count={matched_apps}");
            let resolved = root(&display,&connection,&window).await;
            println!("selected_root_result={resolved:?}");
            assert!(resolved.is_ok(),"selected synthetic X11 window must bind one exact AT-SPI root");
            let visible = display.unobscured(&window);
            println!("selected_visibility_result={visible:?}");
            assert!(visible.is_ok(), "selected synthetic window capture must be unobscured");
        }).await.expect("selected window diagnosis exceeded ten seconds");
    });
}
