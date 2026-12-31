//! Wayland xdg-desktop-portal integration (ScreenCast, RemoteDesktop, GlobalShortcuts)
//! and fail-closed Private window source validation.
//!
//! This is the one portal client. Nothing opens a session yet: the helper has no
//! PipeWire stream reader, so `wayland::refuse` stops every Wayland operation
//! before a consent dialog could appear. `probe_portal` never prompts.
//!
//! Portable source-validation types and logic compile on all host OSes so unit
//! tests verify fail-closed behavior everywhere.

use desktop_core::{DesktopError, Result, err};

/// Portal source type bitmask / values defined by `org.freedesktop.portal.ScreenCast`.
pub const SOURCE_TYPE_MONITOR: u32 = 1;
pub const SOURCE_TYPE_WINDOW: u32 = 2;
pub const SOURCE_TYPE_VIRTUAL: u32 = 4;

/// Portal device type bitmask defined by `org.freedesktop.portal.RemoteDesktop`.
#[cfg(target_os = "linux")]
pub const DEVICE_TYPE_KEYBOARD: u32 = 1;
#[cfg(target_os = "linux")]
pub const DEVICE_TYPE_POINTER: u32 = 2;

/// Source type reported by `org.freedesktop.portal.ScreenCast` for a PipeWire stream.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StreamSourceType {
    Monitor,
    Window,
    Virtual,
    Unknown(u32),
}

impl StreamSourceType {
    pub fn from_portal_u32(raw: u32) -> Self {
        match raw {
            SOURCE_TYPE_MONITOR => Self::Monitor,
            SOURCE_TYPE_WINDOW => Self::Window,
            SOURCE_TYPE_VIRTUAL => Self::Virtual,
            other => Self::Unknown(other),
        }
    }
}

/// Metadata for a single PipeWire stream returned by `ScreenCast.Start`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PortalStream {
    pub node_id: u32,
    pub source_type: Option<StreamSourceType>,
    pub size: Option<(u32, u32)>,
}

/// Fail-closed validation of streams returned by `xdg-desktop-portal` when
/// Private window scope is requested.
///
/// Rejects:
/// - empty stream lists
/// - ambiguous multi-stream selections
/// - monitor streams (`SOURCE_TYPE_MONITOR`)
/// - virtual or unknown stream source types
/// - streams that omit `source_type` (unidentified source)
pub fn validate_private_source(streams: &[PortalStream]) -> Result<&PortalStream> {
    if streams.is_empty() {
        return Err(err(
            "portal_source_missing",
            "Portal returned no PipeWire stream; select the target window and retry",
        ));
    }
    if streams.len() != 1 {
        return Err(err(
            "portal_source_ambiguous",
            "Private window scope requires exactly one window stream",
        ));
    }
    let stream = &streams[0];
    match stream.source_type {
        Some(StreamSourceType::Window) => Ok(stream),
        Some(StreamSourceType::Monitor) => Err(err(
            "portal_monitor_rejected",
            "Private window scope rejected a full-monitor stream; select the target window instead",
        )),
        Some(StreamSourceType::Virtual) => Err(err(
            "portal_source_rejected",
            "Private window scope rejected a virtual display stream; select the target window instead",
        )),
        Some(StreamSourceType::Unknown(raw)) => Err(err(
            "portal_source_unidentified",
            format!(
                "Portal returned an unrecognized stream source_type ({raw}); failing closed for Private window scope"
            ),
        )),
        None => Err(err(
            "portal_source_unidentified",
            "Portal omitted stream source_type; failing closed for Private window scope",
        )),
    }
}

/// Maps XDG Desktop Portal `Request::Response` codes to deterministic errors.
pub fn map_portal_response(code: u32, operation: &str) -> Result<()> {
    match code {
        0 => Ok(()),
        1 => Err(err(
            "portal_cancelled",
            format!("User cancelled XDG Desktop Portal {operation}"),
        )),
        other => Err(err(
            "portal_denied",
            format!("XDG Desktop Portal {operation} failed with response code {other}"),
        )),
    }
}

/// Maps D-Bus transport and service errors from portal calls.
pub fn portal_error(e: impl std::fmt::Display) -> DesktopError {
    let message = e.to_string();
    if message.contains("AccessDenied") || message.contains("NotAllowed") {
        err("portal_denied", message)
    } else {
        err("portal_unavailable", message)
    }
}

/// Object path of the `Request` a portal creates for `handle_token`. The
/// `Response` signal can arrive before the method call returns, so the caller
/// subscribes to this path first.
pub fn request_path(unique_name: &str, handle_token: &str) -> String {
    let sender = unique_name.trim_start_matches(':').replace('.', "_");
    format!("/org/freedesktop/portal/desktop/request/{sender}/{handle_token}")
}

/// Keysym for one typed character: Latin-1 maps directly, control characters to
/// their named keys, everything else through the Unicode keysym range.
pub fn unicode_keysym(ch: char) -> Result<i32> {
    match ch {
        '\n' | '\r' => Ok(0xff0d),
        '\t' => Ok(0xff09),
        ' '..='~' | '\u{a0}'..='\u{ff}' => Ok(ch as i32),
        c if c.is_control() => Err(err(
            "invalid_action",
            "Unsupported control character for a Wayland keysym",
        )),
        c => Ok(0x0100_0000 | c as i32),
    }
}

/// Summary of xdg-desktop-portal interface availability on the session bus.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PortalAvailability {
    pub desktop_bus: bool,
    pub screencast: bool,
    pub remote_desktop: bool,
    pub global_shortcuts: bool,
}

impl PortalAvailability {
    pub const NONE: Self = Self {
        desktop_bus: false,
        screencast: false,
        remote_desktop: false,
        global_shortcuts: false,
    };

    pub fn ready(self) -> bool {
        self.desktop_bus && self.screencast && self.remote_desktop
    }
}

#[cfg(target_os = "linux")]
mod linux {
    use super::*;
    use atspi::zbus::{
        self,
        export::ordered_stream::OrderedStreamExt,
        zvariant::{OwnedFd, OwnedObjectPath, OwnedValue, Value},
    };
    use std::{
        collections::HashMap,
        os::fd::{AsRawFd, RawFd},
        sync::atomic::{AtomicU64, Ordering},
        time::Duration,
    };

    const PORTAL_DEST: &str = "org.freedesktop.portal.Desktop";
    const PORTAL_PATH: &str = "/org/freedesktop/portal/desktop";
    const REQUEST_IFACE: &str = "org.freedesktop.portal.Request";
    const SCREENCAST_IFACE: &str = "org.freedesktop.portal.ScreenCast";
    const REMOTE_DESKTOP_IFACE: &str = "org.freedesktop.portal.RemoteDesktop";
    const GLOBAL_SHORTCUTS_IFACE: &str = "org.freedesktop.portal.GlobalShortcuts";
    /// A request waits for the person at the consent dialog, but never past the
    /// helper's own deadline.
    const RESPONSE_TIMEOUT: Duration = Duration::from_secs(8);

    static TOKEN_SEQ: AtomicU64 = AtomicU64::new(1);

    type Options<'a> = HashMap<&'a str, Value<'a>>;

    fn next_token(prefix: &str) -> String {
        let seq = TOKEN_SEQ.fetch_add(1, Ordering::Relaxed);
        format!("manvi_{prefix}_{}_{seq}", std::process::id())
    }

    async fn proxy(conn: &zbus::Connection, iface: &'static str) -> Result<zbus::Proxy<'static>> {
        zbus::Proxy::new(conn, PORTAL_DEST, PORTAL_PATH, iface)
            .await
            .map_err(portal_error)
    }

    /// Probes the portal for ScreenCast, RemoteDesktop, and GlobalShortcuts
    /// without opening an interactive prompt.
    pub async fn probe_portal() -> PortalAvailability {
        let mut found = PortalAvailability::NONE;
        let Ok(conn) = zbus::Connection::session().await else {
            return found;
        };
        for (iface, slot) in [
            (SCREENCAST_IFACE, &mut found.screencast),
            (REMOTE_DESKTOP_IFACE, &mut found.remote_desktop),
            (GLOBAL_SHORTCUTS_IFACE, &mut found.global_shortcuts),
        ] {
            if let Ok(proxy) = proxy(&conn, iface).await {
                *slot = proxy.get_property::<u32>("version").await.is_ok();
            }
        }
        found.desktop_bus = found.screencast || found.remote_desktop || found.global_shortcuts;
        found
    }

    /// Runs one portal request: subscribe to its `Response`, call `method`, wait.
    async fn request<B>(
        conn: &zbus::Connection,
        iface: &'static str,
        method: &str,
        body: impl FnOnce(Options<'static>) -> B,
    ) -> Result<HashMap<String, OwnedValue>>
    where
        B: atspi::zbus::export::serde::Serialize + zbus::zvariant::DynamicType,
    {
        let token = next_token("request");
        let sender = conn
            .unique_name()
            .ok_or_else(|| err("portal_unavailable", "Session bus gave no unique name"))?;
        let path = OwnedObjectPath::try_from(request_path(sender.as_str(), &token))
            .map_err(portal_error)?;
        let pending = zbus::Proxy::new(conn, PORTAL_DEST, path.clone(), REQUEST_IFACE)
            .await
            .map_err(portal_error)?;
        let mut responses = pending
            .receive_signal("Response")
            .await
            .map_err(portal_error)?;
        let mut options = Options::new();
        options.insert("handle_token", Value::from(token));
        let actual: OwnedObjectPath = proxy(conn, iface)
            .await?
            .call(method, &body(options))
            .await
            .map_err(portal_error)?;
        if actual != path {
            return Err(err(
                "portal_unavailable",
                "XDG Desktop Portal ignored the request handle token",
            ));
        }
        let message = tokio::time::timeout(RESPONSE_TIMEOUT, responses.next())
            .await
            .map_err(|_| {
                err(
                    "portal_unavailable",
                    format!("Timed out waiting for XDG Desktop Portal {method}"),
                )
            })?
            .ok_or_else(|| {
                err(
                    "portal_unavailable",
                    format!("XDG Desktop Portal {method} closed without response"),
                )
            })?;
        let (code, results): (u32, HashMap<String, OwnedValue>) =
            message.body().deserialize().map_err(portal_error)?;
        map_portal_response(code, method)?;
        Ok(results)
    }

    /// Active combined `RemoteDesktop` + `ScreenCast` portal session, bound to
    /// one validated window stream.
    pub struct PortalSession {
        conn: zbus::Connection,
        session_handle: OwnedObjectPath,
        stream: PortalStream,
        pipewire_fd: OwnedFd,
    }

    impl PortalSession {
        /// Opens a session limited to one window, enforcing fail-closed source
        /// validation before the PipeWire remote is opened.
        pub async fn start_private_window(restore_token: Option<&str>) -> Result<Self> {
            let conn = zbus::Connection::session().await.map_err(portal_error)?;
            let created = request(&conn, REMOTE_DESKTOP_IFACE, "CreateSession", |mut o| {
                o.insert("session_handle_token", Value::from(next_token("session")));
                (o,)
            })
            .await?;
            let handle = created
                .get("session_handle")
                .and_then(|v| v.downcast_ref::<String>().ok())
                .ok_or_else(|| {
                    err(
                        "portal_unavailable",
                        "Portal CreateSession omitted session_handle",
                    )
                })?;
            let session_handle = OwnedObjectPath::try_from(handle).map_err(portal_error)?;

            let restore = restore_token.map(str::to_owned);
            request(&conn, REMOTE_DESKTOP_IFACE, "SelectDevices", |mut o| {
                o.insert(
                    "types",
                    Value::from(DEVICE_TYPE_KEYBOARD | DEVICE_TYPE_POINTER),
                );
                o.insert("persist_mode", Value::from(2u32));
                if let Some(token) = restore {
                    o.insert("restore_token", Value::from(token));
                }
                (session_handle.clone(), o)
            })
            .await?;
            // Persistence belongs to SelectDevices: ScreenCast refuses
            // persist_mode on a session RemoteDesktop created.
            request(&conn, SCREENCAST_IFACE, "SelectSources", |mut o| {
                o.insert("types", Value::from(SOURCE_TYPE_WINDOW));
                o.insert("multiple", Value::from(false));
                o.insert("cursor_mode", Value::from(1u32));
                (session_handle.clone(), o)
            })
            .await?;
            let started = request(&conn, REMOTE_DESKTOP_IFACE, "Start", |o| {
                (session_handle.clone(), "", o)
            })
            .await?;
            let stream = validate_private_source(&parse_portal_streams(&started)?)?.clone();
            let pipewire_fd: OwnedFd = proxy(&conn, SCREENCAST_IFACE)
                .await?
                .call(
                    "OpenPipeWireRemote",
                    &(session_handle.as_ref(), Options::new()),
                )
                .await
                .map_err(portal_error)?;
            Ok(Self {
                conn,
                session_handle,
                stream,
                pipewire_fd,
            })
        }

        pub fn stream(&self) -> &PortalStream {
            &self.stream
        }

        pub fn pipewire_raw_fd(&self) -> RawFd {
            self.pipewire_fd.as_raw_fd()
        }

        async fn notify<B>(&self, method: &str, body: &B) -> Result<()>
        where
            B: atspi::zbus::export::serde::Serialize + zbus::zvariant::DynamicType,
        {
            proxy(&self.conn, REMOTE_DESKTOP_IFACE)
                .await?
                .call::<_, _, ()>(method, body)
                .await
                .map_err(|e| portal_error(e).uncertain())
        }

        /// `x` and `y` are relative to the window stream, not to the desktop.
        pub async fn notify_pointer_motion_absolute(&self, x: f64, y: f64) -> Result<()> {
            let session = self.session_handle.as_ref();
            self.notify(
                "NotifyPointerMotionAbsolute",
                &(session, Options::new(), self.stream.node_id, x, y),
            )
            .await
        }

        pub async fn notify_pointer_button(&self, button: i32, state: u32) -> Result<()> {
            let session = self.session_handle.as_ref();
            self.notify(
                "NotifyPointerButton",
                &(session, Options::new(), button, state),
            )
            .await
        }

        pub async fn notify_pointer_axis_discrete(&self, axis: u32, steps: i32) -> Result<()> {
            let session = self.session_handle.as_ref();
            self.notify(
                "NotifyPointerAxisDiscrete",
                &(session, Options::new(), axis, steps),
            )
            .await
        }

        pub async fn notify_keyboard_keysym(&self, keysym: i32, state: u32) -> Result<()> {
            let session = self.session_handle.as_ref();
            self.notify(
                "NotifyKeyboardKeysym",
                &(session, Options::new(), keysym, state),
            )
            .await
        }
    }

    /// Registers the pause shortcut in its own GlobalShortcuts session. Returns
    /// false when the desktop has no such portal or the person declines.
    pub async fn bind_pause_shortcut(conn: &zbus::Connection) -> bool {
        let bind = async {
            let created = request(conn, GLOBAL_SHORTCUTS_IFACE, "CreateSession", |mut o| {
                o.insert("session_handle_token", Value::from(next_token("shortcuts")));
                (o,)
            })
            .await?;
            let handle = created
                .get("session_handle")
                .and_then(|v| v.downcast_ref::<String>().ok())
                .ok_or_else(|| err("portal_unavailable", "Portal omitted session_handle"))?;
            let handle = OwnedObjectPath::try_from(handle).map_err(portal_error)?;
            request(conn, GLOBAL_SHORTCUTS_IFACE, "BindShortcuts", |o| {
                let mut pause = Options::new();
                pause.insert("description", Value::from("Pause Manvi desktop automation"));
                pause.insert("preferred_trigger", Value::from("<Control><Alt>Escape"));
                (handle, vec![("manvi_pause", pause)], "", o)
            })
            .await
        };
        bind.await.is_ok()
    }

    fn parse_portal_streams(results: &HashMap<String, OwnedValue>) -> Result<Vec<PortalStream>> {
        let Some(raw_streams) = results.get("streams") else {
            return Ok(Vec::new());
        };
        let entries: Vec<(u32, HashMap<String, OwnedValue>)> =
            raw_streams.clone().try_into().map_err(portal_error)?;
        Ok(entries
            .into_iter()
            .map(|(node_id, props)| PortalStream {
                node_id,
                source_type: props
                    .get("source_type")
                    .and_then(|v| v.downcast_ref::<u32>().ok())
                    .map(StreamSourceType::from_portal_u32),
                size: props
                    .get("size")
                    .and_then(|v| <(i32, i32)>::try_from(v.clone()).ok())
                    .and_then(|(w, h)| Some((u32::try_from(w).ok()?, u32::try_from(h).ok()?)))
                    .filter(|(w, h)| *w > 0 && *h > 0),
            })
            .collect())
    }
}

#[cfg(target_os = "linux")]
pub use linux::{PortalSession, bind_pause_shortcut, probe_portal};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validate_private_source_accepts_single_window_stream() {
        let streams = [PortalStream {
            node_id: 42,
            source_type: Some(StreamSourceType::Window),
            size: Some((1280, 720)),
        }];
        let accepted = validate_private_source(&streams).expect("window stream must pass");
        assert_eq!(accepted.node_id, 42);
        assert_eq!(accepted.source_type, Some(StreamSourceType::Window));
    }

    #[test]
    fn validate_private_source_fails_closed_on_monitor_stream() {
        let streams = [PortalStream {
            node_id: 7,
            source_type: Some(StreamSourceType::Monitor),
            size: Some((1920, 1080)),
        }];
        let err = validate_private_source(&streams).unwrap_err();
        assert_eq!(err.code, "portal_monitor_rejected");
        assert!(err.message.contains("target window"));
    }

    #[test]
    fn validate_private_source_fails_closed_on_missing_source_type() {
        let streams = [PortalStream {
            node_id: 9,
            source_type: None,
            size: Some((800, 600)),
        }];
        let err = validate_private_source(&streams).unwrap_err();
        assert_eq!(err.code, "portal_source_unidentified");
    }

    #[test]
    fn validate_private_source_fails_closed_on_virtual_unknown_empty_or_multiple() {
        assert_eq!(
            validate_private_source(&[]).unwrap_err().code,
            "portal_source_missing"
        );
        let virtual_stream = [PortalStream {
            node_id: 10,
            source_type: Some(StreamSourceType::Virtual),
            size: None,
        }];
        assert_eq!(
            validate_private_source(&virtual_stream).unwrap_err().code,
            "portal_source_rejected"
        );
        let unknown_stream = [PortalStream {
            node_id: 11,
            source_type: Some(StreamSourceType::from_portal_u32(99)),
            size: None,
        }];
        assert_eq!(
            validate_private_source(&unknown_stream).unwrap_err().code,
            "portal_source_unidentified"
        );
        let multi = [
            PortalStream {
                node_id: 1,
                source_type: Some(StreamSourceType::Window),
                size: None,
            },
            PortalStream {
                node_id: 2,
                source_type: Some(StreamSourceType::Window),
                size: None,
            },
        ];
        assert_eq!(
            validate_private_source(&multi).unwrap_err().code,
            "portal_source_ambiguous"
        );
    }

    #[test]
    fn portal_response_codes_map_deterministically() {
        assert!(map_portal_response(0, "Start").is_ok());
        assert_eq!(
            map_portal_response(1, "Start").unwrap_err().code,
            "portal_cancelled"
        );
        for code in [2, 99] {
            assert_eq!(
                map_portal_response(code, "Start").unwrap_err().code,
                "portal_denied"
            );
        }
        assert_eq!(
            portal_error("org.freedesktop.DBus.Error.AccessDenied: no").code,
            "portal_denied"
        );
        assert_eq!(portal_error("ServiceUnknown").code, "portal_unavailable");
    }

    #[test]
    fn request_path_is_known_before_the_call_returns() {
        assert_eq!(
            request_path(":1.42", "manvi_request_7_1"),
            "/org/freedesktop/portal/desktop/request/1_42/manvi_request_7_1"
        );
    }

    #[test]
    fn typed_characters_map_to_real_keysyms() {
        assert_eq!(unicode_keysym('a').unwrap(), 0x61);
        assert_eq!(unicode_keysym('\u{e9}').unwrap(), 0xe9);
        assert_eq!(unicode_keysym('\n').unwrap(), 0xff0d);
        assert_eq!(unicode_keysym('\t').unwrap(), 0xff09);
        assert_eq!(unicode_keysym('\u{20ac}').unwrap(), 0x0100_20ac);
        assert_eq!(unicode_keysym('\u{7}').unwrap_err().code, "invalid_action");
    }
}
