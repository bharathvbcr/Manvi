//! Wayland xdg-desktop-portal integration (ScreenCast, RemoteDesktop, GlobalShortcuts)
//! and fail-closed Private window source validation.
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

/// Requested capture scope for the portal session.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PortalScope {
    /// Strict per-window capture; monitor or unidentified streams must fail closed.
    PrivateWindow,
}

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

/// Summary of xdg-desktop-portal interface availability on the session bus.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PortalAvailability {
    pub desktop_bus: bool,
    pub screencast: bool,
    pub remote_desktop: bool,
    pub global_shortcuts: bool,
}

impl PortalAvailability {
    pub fn ready(self) -> bool {
        self.desktop_bus && self.screencast && self.remote_desktop
    }
}

#[cfg(target_os = "linux")]
mod linux {
    use super::*;
    use atspi::zbus::{
        self,
        zvariant::{OwnedFd, OwnedObjectPath, OwnedValue, Value},
    };
    use std::collections::HashMap;
    use std::os::fd::RawFd;
    use std::sync::atomic::{AtomicU64, Ordering};

    const PORTAL_DEST: &str = "org.freedesktop.portal.Desktop";
    const PORTAL_PATH: &str = "/org/freedesktop/portal/desktop";
    const REQUEST_IFACE: &str = "org.freedesktop.portal.Request";
    const SCREENCAST_IFACE: &str = "org.freedesktop.portal.ScreenCast";
    const REMOTE_DESKTOP_IFACE: &str = "org.freedesktop.portal.RemoteDesktop";
    const GLOBAL_SHORTCUTS_IFACE: &str = "org.freedesktop.portal.GlobalShortcuts";

    static TOKEN_SEQ: AtomicU64 = AtomicU64::new(1);

    fn portal_err(e: impl std::fmt::Display) -> DesktopError {
        err("portal_error", e.to_string())
    }

    fn next_token(prefix: &str) -> String {
        let seq = TOKEN_SEQ.fetch_add(1, Ordering::Relaxed);
        format!("manvi_{prefix}_{}_{seq}", std::process::id())
    }

    /// Probes `org.freedesktop.portal.Desktop` for ScreenCast, RemoteDesktop,
    /// and GlobalShortcuts interfaces without opening an interactive prompt.
    pub async fn probe_portal() -> PortalAvailability {
        let Ok(conn) = zbus::Connection::session().await else {
            return PortalAvailability {
                desktop_bus: false,
                screencast: false,
                remote_desktop: false,
                global_shortcuts: false,
            };
        };
        let has_iface = |iface: &'static str| {
            let conn = conn.clone();
            async move {
                let proxy = zbus::Proxy::new(&conn, PORTAL_DEST, PORTAL_PATH, iface)
                    .await
                    .ok()?;
                proxy.get_property::<u32>("version").await.ok()
            }
        };
        let screencast = has_iface(SCREENCAST_IFACE).await.is_some();
        let remote_desktop = has_iface(REMOTE_DESKTOP_IFACE).await.is_some();
        let global_shortcuts = has_iface(GLOBAL_SHORTCUTS_IFACE).await.is_some();
        PortalAvailability {
            desktop_bus: screencast || remote_desktop || global_shortcuts,
            screencast,
            remote_desktop,
            global_shortcuts,
        }
    }

    /// Active combined `RemoteDesktop` + `ScreenCast` + `GlobalShortcuts` portal session.
    pub struct PortalSession {
        conn: zbus::Connection,
        session_handle: OwnedObjectPath,
        stream: PortalStream,
        pipewire_fd: OwnedFd,
        shortcuts_bound: bool,
    }

    impl PortalSession {
        /// Opens a unified portal session driving `RemoteDesktop`, `ScreenCast`,
        /// and (when available) `GlobalShortcuts`, enforcing fail-closed Private
        /// window source validation before returning.
        pub async fn start_private_window(
            scope: PortalScope,
            restore_token: Option<&str>,
        ) -> Result<Self> {
            let _ = scope;
            let conn = zbus::Connection::session().await.map_err(portal_err)?;

            let remote = zbus::Proxy::new(&conn, PORTAL_DEST, PORTAL_PATH, REMOTE_DESKTOP_IFACE)
                .await
                .map_err(portal_err)?;
            let screencast = zbus::Proxy::new(&conn, PORTAL_DEST, PORTAL_PATH, SCREENCAST_IFACE)
                .await
                .map_err(portal_err)?;

            // 1. CreateSession on RemoteDesktop (unified session shared with ScreenCast).
            let session_token = next_token("session");
            let mut create_opts: HashMap<&str, Value<'_>> = HashMap::new();
            create_opts.insert("handle_token", Value::from(next_token("create")));
            create_opts.insert("session_handle_token", Value::from(session_token.as_str()));
            let req_path: OwnedObjectPath = remote
                .call("CreateSession", &(create_opts,))
                .await
                .map_err(portal_err)?;
            let results = await_portal_response(&conn, &req_path).await?;
            let session_handle_str =
                extract_string(&results, "session_handle").ok_or_else(|| {
                    err(
                        "portal_error",
                        "Portal CreateSession omitted session_handle",
                    )
                })?;
            let session_handle =
                OwnedObjectPath::try_from(session_handle_str).map_err(portal_err)?;

            // 2. SelectDevices on RemoteDesktop (keyboard + pointer).
            let mut dev_opts: HashMap<&str, Value<'_>> = HashMap::new();
            dev_opts.insert("handle_token", Value::from(next_token("devices")));
            dev_opts.insert(
                "types",
                Value::from(DEVICE_TYPE_KEYBOARD | DEVICE_TYPE_POINTER),
            );
            dev_opts.insert("persist_mode", Value::from(2u32));
            if let Some(token) = restore_token {
                dev_opts.insert("restore_token", Value::from(token));
            }
            let req_path: OwnedObjectPath = remote
                .call("SelectDevices", &(session_handle.as_ref(), dev_opts))
                .await
                .map_err(portal_err)?;
            let _ = await_portal_response(&conn, &req_path).await?;

            // 3. SelectSources on ScreenCast restricted strictly to WINDOW sources.
            let mut src_opts: HashMap<&str, Value<'_>> = HashMap::new();
            src_opts.insert("handle_token", Value::from(next_token("sources")));
            src_opts.insert("types", Value::from(SOURCE_TYPE_WINDOW));
            src_opts.insert("multiple", Value::from(false));
            src_opts.insert("cursor_mode", Value::from(2u32)); // Embedded cursor
            src_opts.insert("persist_mode", Value::from(2u32));
            if let Some(token) = restore_token {
                src_opts.insert("restore_token", Value::from(token));
            }
            let req_path: OwnedObjectPath = screencast
                .call("SelectSources", &(session_handle.as_ref(), src_opts))
                .await
                .map_err(portal_err)?;
            let _ = await_portal_response(&conn, &req_path).await?;

            // 4. Optional GlobalShortcuts binding on the same session bus when available.
            let shortcuts_bound = bind_global_shortcuts(&conn).await;

            // 5. Start the combined RemoteDesktop + ScreenCast session.
            let mut start_opts: HashMap<&str, Value<'_>> = HashMap::new();
            start_opts.insert("handle_token", Value::from(next_token("start")));
            let req_path: OwnedObjectPath = remote
                .call("Start", &(session_handle.as_ref(), "", start_opts))
                .await
                .map_err(portal_err)?;
            let start_results = await_portal_response(&conn, &req_path).await?;

            // 6. Fail-closed validation of returned streams before opening PipeWire.
            let streams = parse_portal_streams(&start_results)?;
            let validated = validate_private_source(&streams)?.clone();

            // 7. OpenPipeWireRemote only after Private window source validation passes.
            let empty_opts: HashMap<&str, Value<'_>> = HashMap::new();
            let pipewire_fd: OwnedFd = screencast
                .call("OpenPipeWireRemote", &(session_handle.as_ref(), empty_opts))
                .await
                .map_err(portal_err)?;

            Ok(Self {
                conn,
                session_handle,
                stream: validated,
                pipewire_fd,
                shortcuts_bound,
            })
        }

        pub fn stream(&self) -> &PortalStream {
            &self.stream
        }

        pub fn pipewire_raw_fd(&self) -> RawFd {
            use std::os::fd::AsRawFd;
            self.pipewire_fd.as_raw_fd()
        }

        pub fn shortcuts_bound(&self) -> bool {
            self.shortcuts_bound
        }

        pub async fn notify_pointer_motion_absolute(&self, x: f64, y: f64) -> Result<()> {
            let remote =
                zbus::Proxy::new(&self.conn, PORTAL_DEST, PORTAL_PATH, REMOTE_DESKTOP_IFACE)
                    .await
                    .map_err(portal_err)?;
            let opts: HashMap<&str, Value<'_>> = HashMap::new();
            remote
                .call::<_, _, ()>(
                    "NotifyPointerMotionAbsolute",
                    &(
                        self.session_handle.as_ref(),
                        opts,
                        self.stream.node_id,
                        x,
                        y,
                    ),
                )
                .await
                .map_err(|e| portal_err(e).uncertain())
        }

        pub async fn notify_pointer_button(&self, button: i32, state: u32) -> Result<()> {
            let remote =
                zbus::Proxy::new(&self.conn, PORTAL_DEST, PORTAL_PATH, REMOTE_DESKTOP_IFACE)
                    .await
                    .map_err(portal_err)?;
            let opts: HashMap<&str, Value<'_>> = HashMap::new();
            remote
                .call::<_, _, ()>(
                    "NotifyPointerButton",
                    &(self.session_handle.as_ref(), opts, button, state),
                )
                .await
                .map_err(|e| portal_err(e).uncertain())
        }

        pub async fn notify_pointer_axis_discrete(&self, axis: u32, steps: i32) -> Result<()> {
            let remote =
                zbus::Proxy::new(&self.conn, PORTAL_DEST, PORTAL_PATH, REMOTE_DESKTOP_IFACE)
                    .await
                    .map_err(portal_err)?;
            let opts: HashMap<&str, Value<'_>> = HashMap::new();
            remote
                .call::<_, _, ()>(
                    "NotifyPointerAxisDiscrete",
                    &(self.session_handle.as_ref(), opts, axis, steps),
                )
                .await
                .map_err(|e| portal_err(e).uncertain())
        }

        pub async fn notify_keyboard_keysym(&self, keysym: i32, state: u32) -> Result<()> {
            let remote =
                zbus::Proxy::new(&self.conn, PORTAL_DEST, PORTAL_PATH, REMOTE_DESKTOP_IFACE)
                    .await
                    .map_err(portal_err)?;
            let opts: HashMap<&str, Value<'_>> = HashMap::new();
            remote
                .call::<_, _, ()>(
                    "NotifyKeyboardKeysym",
                    &(self.session_handle.as_ref(), opts, keysym, state),
                )
                .await
                .map_err(|e| portal_err(e).uncertain())
        }
    }

    async fn bind_global_shortcuts(conn: &zbus::Connection) -> bool {
        let Ok(shortcuts) =
            zbus::Proxy::new(conn, PORTAL_DEST, PORTAL_PATH, GLOBAL_SHORTCUTS_IFACE).await
        else {
            return false;
        };
        let mut opts: HashMap<&str, Value<'_>> = HashMap::new();
        opts.insert("handle_token", Value::from(next_token("gs_create")));
        opts.insert(
            "session_handle_token",
            Value::from(next_token("gs_session")),
        );
        let Ok(req_path) = shortcuts
            .call::<_, _, OwnedObjectPath>("CreateSession", &(opts,))
            .await
        else {
            return false;
        };
        let Ok(results) = await_portal_response(conn, &req_path).await else {
            return false;
        };
        let Some(handle_str) = extract_string(&results, "session_handle") else {
            return false;
        };
        let Ok(handle) = OwnedObjectPath::try_from(handle_str) else {
            return false;
        };
        let mut pause_props: HashMap<&str, Value<'_>> = HashMap::new();
        pause_props.insert("description", Value::from("Pause Manvi desktop automation"));
        pause_props.insert("preferred_trigger", Value::from("<Control><Alt>Escape"));
        let shortcut_list = vec![("manvi_pause", pause_props)];
        let mut bind_opts: HashMap<&str, Value<'_>> = HashMap::new();
        bind_opts.insert("handle_token", Value::from(next_token("gs_bind")));
        let Ok(bind_req) = shortcuts
            .call::<_, _, OwnedObjectPath>(
                "BindShortcuts",
                &(handle.as_ref(), shortcut_list, "", bind_opts),
            )
            .await
        else {
            return false;
        };
        await_portal_response(conn, &bind_req).await.is_ok()
    }

    async fn await_portal_response(
        conn: &zbus::Connection,
        request_path: &OwnedObjectPath,
    ) -> Result<HashMap<String, OwnedValue>> {
        let proxy = zbus::Proxy::new(conn, PORTAL_DEST, request_path.as_ref(), REQUEST_IFACE)
            .await
            .map_err(portal_err)?;
        let mut stream = proxy.receive_signal("Response").await.map_err(portal_err)?;
        use atspi::zbus::export::ordered_stream::OrderedStreamExt;
        let msg = stream.next().await.ok_or_else(|| {
            err(
                "portal_cancelled",
                "Portal request stream closed before response",
            )
        })?;
        let (code, results): (u32, HashMap<String, OwnedValue>) =
            msg.body().deserialize().map_err(portal_err)?;
        if code != 0 {
            return Err(err(
                if code == 1 {
                    "portal_cancelled"
                } else {
                    "portal_failed"
                },
                format!("Portal request returned response code {code}"),
            ));
        }
        Ok(results)
    }

    fn extract_string(map: &HashMap<String, OwnedValue>, key: &str) -> Option<String> {
        map.get(key).and_then(|v| v.downcast_ref::<String>().ok())
    }

    fn parse_portal_streams(results: &HashMap<String, OwnedValue>) -> Result<Vec<PortalStream>> {
        let Some(raw_streams) = results.get("streams") else {
            return Ok(Vec::new());
        };
        let entries: Vec<(u32, HashMap<String, OwnedValue>)> =
            raw_streams.clone().try_into().map_err(portal_err)?;
        let mut out = Vec::with_capacity(entries.len());
        for (node_id, props) in entries {
            let source_type = props
                .get("source_type")
                .and_then(|v| v.downcast_ref::<u32>().ok())
                .map(StreamSourceType::from_portal_u32);
            let size = props
                .get("size")
                .and_then(|v| <(i32, i32)>::try_from(v.clone()).ok())
                .and_then(|(w, h)| {
                    if w > 0 && h > 0 {
                        Some((w as u32, h as u32))
                    } else {
                        None
                    }
                });
            out.push(PortalStream {
                node_id,
                source_type,
                size,
            });
        }
        Ok(out)
    }
}

#[cfg(target_os = "linux")]
pub use linux::{PortalSession, probe_portal};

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
}
