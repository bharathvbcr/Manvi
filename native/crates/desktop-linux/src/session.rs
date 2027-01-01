//! Linux display-session detection.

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
}
