//! Pure macOS accessibility privacy policy helpers.
//! Compiled on all platforms so unit tests verify invariants everywhere.

/// Attributes fetched in a single `AXUIElementCopyMultipleAttributeValues` IPC
/// batch. `AXValue` is deliberately excluded from this batch so password fields
/// (`AXSecureTextField`) are detected via `AXSubrole` before any value read.
pub(crate) const BATCHED_AX_ATTRIBUTES: &[&str] = &[
    "AXRole",
    "AXSubrole",
    "AXTitle",
    "AXDescription",
    "AXIdentifier",
    "AXPosition",
    "AXSize",
    "AXEnabled",
    "AXTitleUIElement",
    "AXFocused",
];

/// Whether macOS calls this element a password field.
pub(crate) fn is_secure_text_field(role: &str, subrole: Option<&str>) -> bool {
    role == "AXSecureTextField" || subrole == Some("AXSecureTextField")
}

/// What the number in `AXValue` of a checkbox, radio button or switch means.
pub(crate) fn toggle_state(value: i32) -> Option<&'static str> {
    match value {
        0 => Some("off"),
        1 => Some("on"),
        2 => Some("mixed"),
        _ => None,
    }
}

/// Returns `true` only when reading `AXValue` is safe and meaningful.
/// Password fields (`AXSecureTextField` subrole or role) ALWAYS return `false`.
pub(crate) fn should_read_macos_value(role: &str, subrole: Option<&str>) -> bool {
    if is_secure_text_field(role, subrole) {
        return false;
    }
    matches!(role, "AXTextField" | "AXTextArea" | "AXStaticText")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn batched_attributes_never_prefetch_ax_value() {
        assert!(!BATCHED_AX_ATTRIBUTES.contains(&"AXValue"));
        assert!(BATCHED_AX_ATTRIBUTES.contains(&"AXSubrole"));
        assert!(BATCHED_AX_ATTRIBUTES.contains(&"AXRole"));
    }

    #[test]
    fn toggle_states_are_named() {
        assert_eq!(
            [0, 1, 2, -1].map(toggle_state),
            [Some("off"), Some("on"), Some("mixed"), None]
        );
    }

    #[test]
    fn secure_text_field_never_reads_value() {
        assert!(!should_read_macos_value(
            "AXTextField",
            Some("AXSecureTextField")
        ));
        assert!(!should_read_macos_value(
            "AXTextArea",
            Some("AXSecureTextField")
        ));
        assert!(!should_read_macos_value("AXSecureTextField", None));
        assert!(is_secure_text_field(
            "AXTextField",
            Some("AXSecureTextField")
        ));
        assert!(!is_secure_text_field("AXTextField", Some("AXSearchField")));
        assert!(should_read_macos_value("AXTextField", None));
        assert!(should_read_macos_value(
            "AXTextField",
            Some("AXSearchField")
        ));
        assert!(should_read_macos_value("AXStaticText", None));
        assert!(!should_read_macos_value("AXButton", None));
    }
}
