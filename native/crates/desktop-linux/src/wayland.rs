//! Wayland backend using XDG Desktop Portal (`ScreenCast` + `RemoteDesktop`)
//! paired with AT-SPI. Fails closed with explicit error codes whenever a portal
//! service, permission grant, or capture stream is unavailable or denied.
use crate::policy::{PortalOperation, map_portal_response, portal_unavailable};
use atspi::{
    AccessibilityConnection, CoordType, ObjectRefOwned, Role, State,
    proxy::{accessible::ObjectRefExt, component::ComponentProxy},
    zbus::{
        self,
        proxy::CacheProperties,
        zvariant::{OwnedObjectPath, OwnedValue, Value as ZValue},
    },
};
use desktop_core::{Bounds, DesktopError, Result, Screenshot, Window, bounded_text, err};
use std::{
    collections::{HashMap, hash_map::DefaultHasher},
    hash::{Hash, Hasher},
    sync::atomic::{AtomicU64, Ordering},
};

const PORTAL_BUS_NAME: &str = "org.freedesktop.portal.Desktop";
const PORTAL_OBJECT_PATH: &str = "/org/freedesktop/portal/desktop";
const SCREENCAST_IFACE: &str = "org.freedesktop.portal.ScreenCast";
const REMOTE_DESKTOP_IFACE: &str = "org.freedesktop.portal.RemoteDesktop";
const PORTAL_REQUEST_IFACE: &str = "org.freedesktop.portal.Request";
const DBUS_PROPS_IFACE: &str = "org.freedesktop.DBus.Properties";

static TOKEN_COUNTER: AtomicU64 = AtomicU64::new(1);

fn next_handle_token(prefix: &str) -> String {
    let n = TOKEN_COUNTER.fetch_add(1, Ordering::Relaxed);
    format!("manvi_{prefix}_{}_{n}", std::process::id())
}

fn native(e: impl std::fmt::Display) -> DesktopError {
    err("native_api", e.to_string())
}

/// Deterministic synthetic window ID for an AT-SPI window on Wayland where no
/// X11 XID exists.
pub fn atspi_window_id(bus_name: &str, object_path: &str) -> u64 {
    let mut hasher = DefaultHasher::new();
    bus_name.hash(&mut hasher);
    object_path.hash(&mut hasher);
    let id = hasher.finish();
    if id == 0 { 1 } else { id }
}

/// Probe result describing XDG Desktop Portal availability on Wayland.
#[derive(Debug, Clone)]
pub struct PortalProbe {
    pub screencast_available: bool,
    pub remote_desktop_available: bool,
    pub detail: Option<String>,
}

/// Probes the session D-Bus for `org.freedesktop.portal.ScreenCast` and
/// `org.freedesktop.portal.RemoteDesktop` without prompting the user.
pub async fn probe_portals() -> PortalProbe {
    let session = match zbus::Connection::session().await {
        Ok(conn) => conn,
        Err(e) => {
            return PortalProbe {
                screencast_available: false,
                remote_desktop_available: false,
                detail: Some(format!("session D-Bus unavailable: {e}")),
            };
        }
    };
    let sc = portal_interface_version(&session, SCREENCAST_IFACE)
        .await
        .is_ok();
    let rd = portal_interface_version(&session, REMOTE_DESKTOP_IFACE)
        .await
        .is_ok();
    let detail = if sc && rd {
        None
    } else {
        Some(format!(
            "portal availability: ScreenCast={sc}, RemoteDesktop={rd}"
        ))
    };
    PortalProbe {
        screencast_available: sc,
        remote_desktop_available: rd,
        detail,
    }
}

async fn portal_interface_version(session: &zbus::Connection, iface: &str) -> Result<u32> {
    let reply = session
        .call_method(
            Some(PORTAL_BUS_NAME),
            PORTAL_OBJECT_PATH,
            Some(DBUS_PROPS_IFACE),
            "Get",
            &(iface, "version"),
        )
        .await
        .map_err(|e| {
            let op = if iface == SCREENCAST_IFACE {
                PortalOperation::ScreenCast
            } else {
                PortalOperation::RemoteDesktop
            };
            portal_unavailable(op, e)
        })?;
    let val: OwnedValue = reply.body().deserialize().map_err(native)?;
    u32::try_from(val).map_err(native)
}

/// Awaits one `org.freedesktop.portal.Request::Response` signal for the given
/// request handle path and maps non-zero portal response codes fail-closed.
async fn await_portal_response(
    session: &zbus::Connection,
    request_path: &OwnedObjectPath,
    op: PortalOperation,
) -> Result<HashMap<String, OwnedValue>> {
    let rule = zbus::MatchRule::builder()
        .msg_type(zbus::message::Type::Signal)
        .interface(PORTAL_REQUEST_IFACE)
        .map_err(native)?
        .member("Response")
        .map_err(native)?
        .path(request_path.as_ref())
        .map_err(native)?
        .build();
    let mut stream = zbus::MessageStream::for_match_rule(rule, session, Some(4))
        .await
        .map_err(|e| portal_unavailable(op, e))?;
    use std::task::Poll;
    let msg = std::future::poll_fn(|cx| {
        let pinned = std::pin::Pin::new(&mut stream);
        match futures_like_next(pinned, cx) {
            Poll::Ready(item) => Poll::Ready(item),
            Poll::Pending => Poll::Pending,
        }
    })
    .await
    .ok_or_else(|| portal_unavailable(op, "portal request stream closed before response"))?
    .map_err(|e| portal_unavailable(op, e))?;
    let (response_code, results): (u32, HashMap<String, OwnedValue>) =
        msg.body().deserialize().map_err(native)?;
    map_portal_response(op, response_code)?;
    Ok(results)
}

fn futures_like_next(
    stream: std::pin::Pin<&mut zbus::MessageStream>,
    cx: &mut std::task::Context<'_>,
) -> std::task::Poll<Option<std::result::Result<zbus::Message, zbus::Error>>> {
    zbus::export::futures_core::Stream::poll_next(stream, cx)
}

/// Client for XDG Desktop Portal `ScreenCast` and `RemoteDesktop` sessions on
/// Wayland. Every operation fails closed with an explicit error code when the
/// portal is unavailable or permission is denied.
pub struct WaylandPortal {
    session: zbus::Connection,
}

impl WaylandPortal {
    pub async fn connect() -> Result<Self> {
        let session = zbus::Connection::session().await.map_err(|e| {
            portal_unavailable(
                PortalOperation::ScreenCast,
                format!("cannot connect to session D-Bus: {e}"),
            )
        })?;
        Ok(Self { session })
    }

    /// Negotiates a `ScreenCast` portal session and verifies permission grant.
    /// Fails closed with `portal_unavailable`, `capture_permission`,
    /// `portal_denied`, or `portal_capture_unavailable`.
    pub async fn capture_window(&self, _window: &Window) -> Result<Screenshot> {
        let _ = portal_interface_version(&self.session, SCREENCAST_IFACE).await?;
        let token = next_handle_token("sc_create");
        let session_token = next_handle_token("sc_session");
        let mut options: HashMap<&str, ZValue<'_>> = HashMap::new();
        options.insert("handle_token", ZValue::from(token.as_str()));
        options.insert("session_handle_token", ZValue::from(session_token.as_str()));
        let reply = self
            .session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(SCREENCAST_IFACE),
                "CreateSession",
                &(options,),
            )
            .await
            .map_err(|e| portal_unavailable(PortalOperation::ScreenCast, e))?;
        let req_path: OwnedObjectPath = reply.body().deserialize().map_err(native)?;
        let results =
            await_portal_response(&self.session, &req_path, PortalOperation::ScreenCast).await?;
        let session_handle = results
            .get("session_handle")
            .and_then(|v| <&str>::try_from(v).ok())
            .ok_or_else(|| {
                err(
                    "portal_denied",
                    "ScreenCast portal did not return a session_handle",
                )
            })?;
        let session_obj = OwnedObjectPath::try_from(session_handle.to_owned()).map_err(native)?;

        // Select window source (types = 2 => WINDOW).
        let sel_token = next_handle_token("sc_select");
        let mut sel_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        sel_opts.insert("handle_token", ZValue::from(sel_token.as_str()));
        sel_opts.insert("types", ZValue::from(2u32));
        sel_opts.insert("multiple", ZValue::from(false));
        let sel_reply = self
            .session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(SCREENCAST_IFACE),
                "SelectSources",
                &(&session_obj, sel_opts),
            )
            .await
            .map_err(|e| portal_unavailable(PortalOperation::ScreenCast, e))?;
        let sel_req: OwnedObjectPath = sel_reply.body().deserialize().map_err(native)?;
        let _ = await_portal_response(&self.session, &sel_req, PortalOperation::ScreenCast).await?;

        // Start screencast stream.
        let start_token = next_handle_token("sc_start");
        let mut start_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        start_opts.insert("handle_token", ZValue::from(start_token.as_str()));
        let start_reply = self
            .session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(SCREENCAST_IFACE),
                "Start",
                &(&session_obj, "", start_opts),
            )
            .await
            .map_err(|e| portal_unavailable(PortalOperation::ScreenCast, e))?;
        let start_req: OwnedObjectPath = start_reply.body().deserialize().map_err(native)?;
        let start_results =
            await_portal_response(&self.session, &start_req, PortalOperation::ScreenCast).await?;
        if !start_results.contains_key("streams") {
            return Err(err(
                "portal_denied",
                "ScreenCast portal granted no PipeWire video streams",
            ));
        }
        // Fail closed: PipeWire stream frame extraction requires a live PipeWire
        // client runtime not bundled into the zero-heavy-runtime desktop binary.
        Err(err(
            "portal_capture_unavailable",
            "Wayland ScreenCast portal stream negotiated, but PipeWire frame capture is unavailable in this environment",
        ))
    }

    /// Negotiates a `RemoteDesktop` portal session and verifies input grant,
    /// then dispatches a pointer click or scroll via D-Bus.
    pub async fn dispatch_pointer(
        &self,
        window: &Window,
        x: f64,
        y: f64,
        click: bool,
        scroll_y: i32,
    ) -> Result<()> {
        let _ = portal_interface_version(&self.session, REMOTE_DESKTOP_IFACE).await?;
        let token = next_handle_token("rd_create");
        let session_token = next_handle_token("rd_session");
        let mut options: HashMap<&str, ZValue<'_>> = HashMap::new();
        options.insert("handle_token", ZValue::from(token.as_str()));
        options.insert("session_handle_token", ZValue::from(session_token.as_str()));
        let reply = self
            .session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(REMOTE_DESKTOP_IFACE),
                "CreateSession",
                &(options,),
            )
            .await
            .map_err(|e| portal_unavailable(PortalOperation::RemoteDesktop, e))?;
        let req_path: OwnedObjectPath = reply.body().deserialize().map_err(native)?;
        let results =
            await_portal_response(&self.session, &req_path, PortalOperation::RemoteDesktop).await?;
        let session_handle = results
            .get("session_handle")
            .and_then(|v| <&str>::try_from(v).ok())
            .ok_or_else(|| {
                err(
                    "portal_denied",
                    "RemoteDesktop portal did not return a session_handle",
                )
            })?;
        let session_obj = OwnedObjectPath::try_from(session_handle.to_owned()).map_err(native)?;

        // Select keyboard + pointer devices (types = 3 => KEYBOARD | POINTER).
        let dev_token = next_handle_token("rd_devices");
        let mut dev_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        dev_opts.insert("handle_token", ZValue::from(dev_token.as_str()));
        dev_opts.insert("types", ZValue::from(3u32));
        let dev_reply = self
            .session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(REMOTE_DESKTOP_IFACE),
                "SelectDevices",
                &(&session_obj, dev_opts),
            )
            .await
            .map_err(|e| portal_unavailable(PortalOperation::RemoteDesktop, e))?;
        let dev_req: OwnedObjectPath = dev_reply.body().deserialize().map_err(native)?;
        let _ =
            await_portal_response(&self.session, &dev_req, PortalOperation::RemoteDesktop).await?;

        // Start remote desktop session.
        let start_token = next_handle_token("rd_start");
        let mut start_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        start_opts.insert("handle_token", ZValue::from(start_token.as_str()));
        let start_reply = self
            .session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(REMOTE_DESKTOP_IFACE),
                "Start",
                &(&session_obj, "", start_opts),
            )
            .await
            .map_err(|e| portal_unavailable(PortalOperation::RemoteDesktop, e))?;
        let start_req: OwnedObjectPath = start_reply.body().deserialize().map_err(native)?;
        let _ = await_portal_response(&self.session, &start_req, PortalOperation::RemoteDesktop)
            .await?;

        let empty_opts: HashMap<&str, ZValue<'_>> = HashMap::new();
        let rel_x = (x - window.bounds.x).max(0.0);
        let rel_y = (y - window.bounds.y).max(0.0);
        self.session
            .call_method(
                Some(PORTAL_BUS_NAME),
                PORTAL_OBJECT_PATH,
                Some(REMOTE_DESKTOP_IFACE),
                "NotifyPointerMotionAbsolute",
                &(&session_obj, &empty_opts, 0u32, rel_x, rel_y),
            )
            .await
            .map_err(|e| native(e).uncertain())?;

        if click {
            // BTN_LEFT = 0x110 (272)
            for state in [1u32, 0u32] {
                self.session
                    .call_method(
                        Some(PORTAL_BUS_NAME),
                        PORTAL_OBJECT_PATH,
                        Some(REMOTE_DESKTOP_IFACE),
                        "NotifyPointerButton",
                        &(&session_obj, &empty_opts, 272i32, state),
                    )
                    .await
                    .map_err(|e| native(e).uncertain())?;
            }
        } else {
            // Axis 0 = vertical scroll
            self.session
                .call_method(
                    Some(PORTAL_BUS_NAME),
                    PORTAL_OBJECT_PATH,
                    Some(REMOTE_DESKTOP_IFACE),
                    "NotifyPointerAxisDiscrete",
                    &(&session_obj, &empty_opts, 0u32, scroll_y),
                )
                .await
                .map_err(|e| native(e).uncertain())?;
        }
        Ok(())
    }
}

/// Discovers top-level AT-SPI windows belonging to `pid` for Wayland sessions
/// (where X11 `_NET_CLIENT_LIST_STACKING` is unavailable).
pub async fn discover_atspi_windows(
    connection: &AccessibilityConnection,
    pid: u32,
    process_id_fn: fn(u32) -> Result<String>,
) -> Result<Vec<(Window, ObjectRefOwned)>> {
    let registry = connection
        .root_accessible_on_registry()
        .await
        .map_err(native)?;
    let apps = registry.get_children().await.map_err(native)?;
    let bus = zbus::fdo::DBusProxy::new(connection.connection())
        .await
        .map_err(native)?;
    let mut found = Vec::new();
    for app in apps {
        let Some(name) = app.name() else {
            continue;
        };
        let owner = match bus
            .get_connection_unix_process_id(name.clone().into())
            .await
        {
            Ok(owner) => owner,
            Err(_) => continue,
        };
        if owner != pid {
            continue;
        }
        let proxy = app
            .as_accessible_proxy(connection.connection())
            .await
            .map_err(native)?;
        for child in proxy.get_children().await.map_err(native)? {
            let Some(child_bus) = child.name() else {
                continue;
            };
            let accessible = child
                .as_accessible_proxy(connection.connection())
                .await
                .map_err(native)?;
            let role = accessible.get_role().await.map_err(native)?;
            if !matches!(role, Role::Frame | Role::Window) {
                continue;
            }
            let state = accessible.get_state().await.map_err(native)?;
            if !state.contains(State::Showing) {
                continue;
            }
            let comp = ComponentProxy::builder(connection.connection())
                .destination(child_bus.clone())
                .map_err(native)?
                .path(child.path())
                .map_err(native)?
                .cache_properties(CacheProperties::No)
                .build()
                .await
                .map_err(native)?;
            let (x, y, w, h) = comp.get_extents(CoordType::Screen).await.map_err(native)?;
            let title = bounded_text(accessible.name().await.map_err(native)?)?;
            let window = Window {
                pid,
                window_id: atspi_window_id(child_bus.as_str(), child.path().as_str()),
                title,
                process_identity: process_id_fn(pid)?,
                bounds: Bounds {
                    x: f64::from(x),
                    y: f64::from(y),
                    width: f64::from(w),
                    height: f64::from(h),
                },
                foreground: state.contains(State::Active),
                scale: 1.0,
            };
            found.push((window, child));
        }
    }
    Ok(found)
}
