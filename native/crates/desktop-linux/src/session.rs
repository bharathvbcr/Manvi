//! Linux display-session detection and XDG Desktop Portal backend seam.
//!
//! Replaces the unconditional Wayland fail-closed check in `Display::new` with
//! explicit session-type capability detection and a `PortalBackend` seam for
//! XDG Desktop Portal `ScreenCast` and `RemoteDesktop`. Wayland sessions
//! continue failing closed for unattended input/capture until a verified portal
//! session grant is active.
use desktop_core::{Result, err};
use serde_json::{Value, json};

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum SessionKind {
    X11,
    Wayland,
    Unknown(String),
}

impl SessionKind {
    pub(crate) fn detect() -> Self {
        Self::from_env(
            std::env::var("XDG_SESSION_TYPE").ok().as_deref(),
            std::env::var("WAYLAND_DISPLAY").ok().as_deref(),
            std::env::var("DISPLAY").ok().as_deref(),
        )
    }

    pub(crate) fn from_env(
        xdg_session_type: Option<&str>,
        wayland_display: Option<&str>,
        x11_display: Option<&str>,
    ) -> Self {
        if let Some(raw) = xdg_session_type {
            let trimmed = raw.trim().to_ascii_lowercase();
            if trimmed == "x11" {
                return Self::X11;
            }
            if trimmed == "wayland" {
                return Self::Wayland;
            }
            if !trimmed.is_empty() {
                return Self::Unknown(trimmed);
            }
        }
        if wayland_display.is_some_and(|v| !v.trim().is_empty()) {
            return Self::Wayland;
        }
        if x11_display.is_some_and(|v| !v.trim().is_empty()) {
            return Self::X11;
        }
        Self::Unknown("unset".into())
    }

    pub(crate) fn as_str(&self) -> &str {
        match self {
            Self::X11 => "x11",
            Self::Wayland => "wayland",
            Self::Unknown(other) => other.as_str(),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PortalGrantState {
    /// No verified XDG Desktop Portal ScreenCast/RemoteDesktop grant is active.
    NoGrant,
    /// A verified portal session grant is active.
    #[allow(dead_code)]
    Active,
}

impl PortalGrantState {
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::NoGrant => "no_grant",
            Self::Active => "active",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct PortalCapabilities {
    pub(crate) screen_cast: bool,
    pub(crate) remote_desktop: bool,
    pub(crate) grant_state: PortalGrantState,
}

impl PortalCapabilities {
    pub(crate) fn to_probe_json(&self) -> Value {
        json!({
            "backend": "xdg_desktop_portal",
            "screen_cast": if self.screen_cast { "available" } else { "unavailable" },
            "remote_desktop": if self.remote_desktop { "available" } else { "unavailable" },
            "grant_state": self.grant_state.as_str(),
            "unattended_input": if self.grant_state == PortalGrantState::Active {
                "granted"
            } else {
                "refused_without_grant"
            },
        })
    }
}

/// Explicit backend seam for XDG Desktop Portal ScreenCast and RemoteDesktop.
///
/// Wayland sessions MUST fail closed for unattended capture and input until a
/// verified portal session grant is active.
pub(crate) trait PortalBackend: Send + Sync {
    fn capabilities(&self) -> PortalCapabilities;
    fn verify_grant(&self) -> Result<()> {
        let caps = self.capabilities();
        if caps.grant_state != PortalGrantState::Active {
            return Err(err(
                "unsupported_session",
                "Wayland session requires an active verified XDG Desktop Portal ScreenCast and RemoteDesktop grant; unattended input is refused",
            ));
        }
        Ok(())
    }
}

/// Default portal seam implementation that reports capability status and fails
/// closed because no verified unattended portal session grant is held.
#[derive(Debug, Clone)]
pub(crate) struct XdgDesktopPortal {
    capabilities: PortalCapabilities,
}

impl XdgDesktopPortal {
    pub(crate) fn detect() -> Self {
        // Without an active interactive portal handshake, no verified grant
        // exists. Capability flags remain conservative until portal D-Bus
        // introspection is performed.
        Self {
            capabilities: PortalCapabilities {
                screen_cast: false,
                remote_desktop: false,
                grant_state: PortalGrantState::NoGrant,
            },
        }
    }

    #[cfg(target_os = "linux")]
    pub(crate) async fn probe_dbus() -> Self {
        use atspi::zbus;
        let mut caps = PortalCapabilities {
            screen_cast: false,
            remote_desktop: false,
            grant_state: PortalGrantState::NoGrant,
        };
        if let Ok(conn) = zbus::Connection::session().await
            && let Ok(proxy) = zbus::fdo::DBusProxy::new(&conn).await
            && let Ok(has_owner) = proxy
                .name_has_owner(
                    "org.freedesktop.portal.Desktop"
                        .try_into()
                        .expect("valid D-Bus name"),
                )
                .await
            && has_owner
            && let Ok(introspect) = zbus::fdo::IntrospectableProxy::builder(&conn)
                .destination("org.freedesktop.portal.Desktop")
                .and_then(|b| b.path("/org/freedesktop/portal/desktop"))
                .map(|b| b.build())
            && let Ok(introspect) = introspect.await
            && let Ok(xml) = introspect.introspect().await
        {
            caps.screen_cast = xml.contains("org.freedesktop.portal.ScreenCast");
            caps.remote_desktop = xml.contains("org.freedesktop.portal.RemoteDesktop");
        }
        Self { capabilities: caps }
    }
}

impl PortalBackend for XdgDesktopPortal {
    fn capabilities(&self) -> PortalCapabilities {
        self.capabilities.clone()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn session_detection_handles_xdg_and_display_fallbacks() {
        assert_eq!(
            SessionKind::from_env(Some("x11"), None, Some(":0")),
            SessionKind::X11
        );
        assert_eq!(
            SessionKind::from_env(Some("wayland"), Some("wayland-0"), Some(":0")),
            SessionKind::Wayland
        );
        assert_eq!(
            SessionKind::from_env(None, Some("wayland-0"), None),
            SessionKind::Wayland
        );
        assert_eq!(
            SessionKind::from_env(None, None, Some(":99")),
            SessionKind::X11
        );
        assert_eq!(
            SessionKind::from_env(Some("tty"), None, None),
            SessionKind::Unknown("tty".into())
        );
    }

    #[test]
    fn wayland_portal_fails_closed_without_verified_grant() {
        let portal = XdgDesktopPortal::detect();
        assert_eq!(portal.capabilities().grant_state, PortalGrantState::NoGrant);
        let err = portal.verify_grant().unwrap_err();
        assert_eq!(err.code, "unsupported_session");
        assert!(err.message.contains("Portal"), "{}", err.message);
        let probe = portal.capabilities().to_probe_json();
        assert_eq!(probe["grant_state"], "no_grant");
        assert_eq!(probe["unattended_input"], "refused_without_grant");
    }
}
