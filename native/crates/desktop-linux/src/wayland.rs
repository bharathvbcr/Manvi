//! Wayland is refused, and says why.
//!
//! A window's pixels are only available from the portal's PipeWire stream, and
//! this helper has no reader for it. The portal's Screenshot interface returns
//! the whole desktop, and AT-SPI reports window-relative coordinates here, so a
//! crop could show another application as the attached window's evidence.
//! Refusing comes before any consent dialog: a grant would buy nothing.
use crate::portal::PortalAvailability;
use desktop_core::{DesktopError, err};
use serde_json::{Value, json};

pub(crate) fn refuse() -> DesktopError {
    err(
        "unsupported_session",
        "Wayland session cannot be captured or driven: window pixels need an XDG Desktop Portal PipeWire stream reader, which this build does not have",
    )
}

pub(crate) fn probe_json(portal: PortalAvailability, pipewire: bool) -> Value {
    let state = |available: bool| {
        if available {
            "available"
        } else {
            "unavailable"
        }
    };
    json!({
        "backend": "xdg_desktop_portal",
        "screen_cast": state(portal.screencast),
        "remote_desktop": state(portal.remote_desktop),
        "global_shortcuts": state(portal.global_shortcuts),
        "pipewire": state(pipewire),
        "stream_reader": "unavailable",
        "grant_state": "no_grant",
        "unattended_input": "refused_without_grant",
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn wayland_fails_closed_even_when_every_portal_is_present() {
        let failure = refuse();
        assert_eq!(failure.code, "unsupported_session");
        assert!(failure.message.contains("Portal"), "{}", failure.message);
        let probe = probe_json(
            PortalAvailability {
                desktop_bus: true,
                screencast: true,
                remote_desktop: true,
                global_shortcuts: true,
            },
            true,
        );
        assert_eq!(probe["screen_cast"], "available");
        assert_eq!(probe["stream_reader"], "unavailable");
        assert_eq!(probe["grant_state"], "no_grant");
        assert_eq!(probe["unattended_input"], "refused_without_grant");
    }
}
