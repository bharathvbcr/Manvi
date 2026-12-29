//! Pure macOS accessibility security and occlusion guards.
//!
//! Compiled on macOS and under `cfg(test)` on every host so password-never-read
//! and window occlusion invariants are verified in cross-platform CI.

use desktop_core::{Bounds, Result, check_unobscured};

/// Returns `true` when an AXUIElement role or subrole indicates a secure
/// password field whose `AXValue` must never be read.
pub(crate) fn is_secure_text_field(role: &str, subrole: Option<&str>) -> bool {
    role == "AXSecureTextField" || subrole == Some("AXSecureTextField")
}

/// Returns `true` when `AXValue` may be read for an element.
/// Password fields are unconditionally refused even if their role is a text field.
pub(crate) fn should_read_ax_value(role: &str, subrole: Option<&str>) -> bool {
    if is_secure_text_field(role, subrole) {
        return false;
    }
    matches!(role, "AXTextField" | "AXTextArea" | "AXStaticText")
}

/// Normalizes an Apple AX role string into the platform-neutral Manvi role.
pub(crate) fn normalized_role(role: &str) -> String {
    match role {
        "AXButton" => "button",
        "AXTextField" | "AXTextArea" | "AXSecureTextField" => "text_field",
        "AXStaticText" => "text",
        "AXWindow" => "window",
        "AXCheckBox" => "checkbox",
        "AXRadioButton" => "radio",
        "AXComboBox" => "combo_box",
        "AXScrollArea" => "scroll_area",
        "AXTable" => "table",
        "AXRow" => "row",
        _ => "group",
    }
    .into()
}

/// Fails closed with `window_occluded` if any on-screen layer-0 window stacked
/// above `target` overlaps `target`.
pub(crate) fn check_window_unobscured(target: Bounds, above_windows: &[Bounds]) -> Result<()> {
    check_unobscured(target, above_windows, "macOS")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn secure_text_field_never_reads_ax_value() {
        assert!(is_secure_text_field("AXSecureTextField", None));
        assert!(is_secure_text_field(
            "AXTextField",
            Some("AXSecureTextField")
        ));
        assert!(!should_read_ax_value("AXSecureTextField", None));
        assert!(!should_read_ax_value(
            "AXTextField",
            Some("AXSecureTextField")
        ));
        assert!(should_read_ax_value("AXTextField", None));
        assert!(should_read_ax_value("AXStaticText", None));
        assert!(!should_read_ax_value("AXButton", None));
        assert_eq!(normalized_role("AXSecureTextField"), "text_field");
    }

    #[test]
    fn occlusion_check_rejects_overlapping_window_above_target() {
        let target = Bounds {
            x: 100.0,
            y: 100.0,
            width: 400.0,
            height: 300.0,
        };
        let beside = Bounds {
            x: 600.0,
            y: 100.0,
            width: 200.0,
            height: 200.0,
        };
        let overlapping = Bounds {
            x: 450.0,
            y: 150.0,
            width: 200.0,
            height: 200.0,
        };
        assert!(check_window_unobscured(target, &[beside]).is_ok());
        let err = check_window_unobscured(target, &[beside, overlapping]).unwrap_err();
        assert_eq!(err.code, "window_occluded");
    }
}
