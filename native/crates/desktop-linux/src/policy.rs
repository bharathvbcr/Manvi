//! Pure Linux session detection, AT-SPI privacy, Wayland portal error-mapping,
//! and window occlusion policy helpers. Compiled on all platforms so unit tests
//! verify invariants everywhere.
use desktop_core::{Bounds, DesktopError, Result, err};

/// Detected Linux desktop display session kind.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SessionKind {
    X11,
    Wayland,
}

/// Detects whether the current Linux session is X11 or Wayland from standard
/// desktop environment variables.
pub fn detect_session_kind(
    xdg_session_type: Option<&str>,
    wayland_display: Option<&str>,
    x11_display: Option<&str>,
) -> SessionKind {
    if let Some(session_type) = xdg_session_type {
        let trimmed = session_type.trim();
        if trimmed.eq_ignore_ascii_case("wayland") {
            return SessionKind::Wayland;
        }
        if trimmed.eq_ignore_ascii_case("x11") {
            return SessionKind::X11;
        }
    }
    let has_wayland = wayland_display.is_some_and(|v| !v.trim().is_empty());
    let has_x11 = x11_display.is_some_and(|v| !v.trim().is_empty());
    if has_wayland && !has_x11 {
        SessionKind::Wayland
    } else {
        SessionKind::X11
    }
}

/// Detects the current session kind from process environment variables.
pub fn current_session_kind() -> SessionKind {
    let xdg = std::env::var("XDG_SESSION_TYPE").ok();
    let wayland = std::env::var("WAYLAND_DISPLAY").ok();
    let x11 = std::env::var("DISPLAY").ok();
    detect_session_kind(xdg.as_deref(), wayland.as_deref(), x11.as_deref())
}

/// Returns `true` only when reading AT-SPI `Text::GetText` is permitted.
/// `Role::PasswordText` elements ALWAYS return `false` so password values are
/// never read into native memory or serialized.
pub fn should_read_linux_value(is_password_text: bool, has_text_interface: bool) -> bool {
    has_text_interface && !is_password_text
}

/// Portal subsystem being negotiated on Wayland.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PortalOperation {
    ScreenCast,
    RemoteDesktop,
}

/// Maps an `org.freedesktop.portal.Request::Response` status code to a
/// fail-closed `DesktopError`.
///
/// Per the XDG Desktop Portal specification:
/// - `0`: Success
/// - `1`: User cancelled the interaction (permission denied)
/// - `2`: Interaction ended in some other way (portal denied / failed)
pub fn map_portal_response(op: PortalOperation, response_code: u32) -> Result<()> {
    match response_code {
        0 => Ok(()),
        1 => Err(match op {
            PortalOperation::ScreenCast => err(
                "capture_permission",
                "Wayland ScreenCast portal permission was denied or cancelled by the user",
            ),
            PortalOperation::RemoteDesktop => err(
                "input_permission",
                "Wayland RemoteDesktop portal permission was denied or cancelled by the user",
            ),
        }),
        code => Err(err(
            "portal_denied",
            format!("XDG Desktop Portal rejected {op:?} request (response={code})"),
        )),
    }
}

/// Constructs an explicit fail-closed error when an XDG Desktop Portal service
/// or interface is unavailable on Wayland.
pub fn portal_unavailable(op: PortalOperation, detail: impl std::fmt::Display) -> DesktopError {
    err(
        "portal_unavailable",
        format!("Wayland {op:?} XDG Desktop Portal is unavailable: {detail}"),
    )
}

/// Returns `true` if two non-empty rectangles overlap with positive area.
pub fn rects_overlap(a: Bounds, b: Bounds) -> bool {
    a.valid()
        && b.valid()
        && a.x < b.x + b.width
        && b.x < a.x + a.width
        && a.y < b.y + b.height
        && b.y < a.y + a.height
}

/// Rejects capture or physical input when any visible window above the target
/// overlaps its bounds.
pub fn check_window_occlusion(target: Bounds, above_windows: &[Bounds]) -> Result<()> {
    for above in above_windows {
        if rects_overlap(target, *above) {
            return Err(err(
                "window_occluded",
                "Cannot prove an unobscured window while another window overlaps it",
            ));
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn session_detection_handles_wayland_and_x11_explicitly() {
        assert_eq!(
            detect_session_kind(Some("wayland"), None, Some(":0")),
            SessionKind::Wayland
        );
        assert_eq!(
            detect_session_kind(Some("x11"), Some("wayland-0"), Some(":0")),
            SessionKind::X11
        );
        assert_eq!(
            detect_session_kind(None, Some("wayland-0"), None),
            SessionKind::Wayland
        );
        assert_eq!(
            detect_session_kind(None, Some("wayland-0"), Some(":0")),
            SessionKind::X11
        );
        assert_eq!(detect_session_kind(None, None, None), SessionKind::X11);
    }

    #[test]
    fn password_text_role_always_suppresses_value_read() {
        assert!(!should_read_linux_value(true, true));
        assert!(!should_read_linux_value(true, false));
        assert!(!should_read_linux_value(false, false));
        assert!(should_read_linux_value(false, true));
    }

    #[test]
    fn portal_response_codes_fail_closed_with_explicit_error_codes() {
        assert!(map_portal_response(PortalOperation::ScreenCast, 0).is_ok());
        assert!(map_portal_response(PortalOperation::RemoteDesktop, 0).is_ok());
        assert_eq!(
            map_portal_response(PortalOperation::ScreenCast, 1)
                .unwrap_err()
                .code,
            "capture_permission"
        );
        assert_eq!(
            map_portal_response(PortalOperation::RemoteDesktop, 1)
                .unwrap_err()
                .code,
            "input_permission"
        );
        assert_eq!(
            map_portal_response(PortalOperation::ScreenCast, 2)
                .unwrap_err()
                .code,
            "portal_denied"
        );
        assert_eq!(
            portal_unavailable(
                PortalOperation::RemoteDesktop,
                "org.freedesktop.portal.Desktop not found"
            )
            .code,
            "portal_unavailable"
        );
    }

    #[test]
    fn window_occlusion_rejects_overlapping_window_above_target() {
        let target = Bounds {
            x: 10.0,
            y: 20.0,
            width: 300.0,
            height: 200.0,
        };
        let aside = Bounds {
            x: 400.0,
            y: 20.0,
            width: 200.0,
            height: 200.0,
        };
        let covering = Bounds {
            x: 100.0,
            y: 50.0,
            width: 100.0,
            height: 100.0,
        };
        assert!(check_window_occlusion(target, &[aside]).is_ok());
        assert_eq!(
            check_window_occlusion(target, &[aside, covering])
                .unwrap_err()
                .code,
            "window_occluded"
        );
    }
}
