//! Pure macOS accessibility privacy and window occlusion policy helpers.
//! Compiled on all platforms so unit tests verify invariants everywhere.
use desktop_core::{Bounds, Result, err};

/// Attributes fetched in a single `AXUIElementCopyMultipleAttributeValues` IPC
/// batch. `AXValue` is deliberately excluded from this batch so password fields
/// (`AXSecureTextField`) are detected via `AXSubrole` before any value read.
pub const BATCHED_AX_ATTRIBUTES: &[&str] = &[
    "AXRole",
    "AXSubrole",
    "AXTitle",
    "AXDescription",
    "AXIdentifier",
    "AXPosition",
    "AXSize",
    "AXEnabled",
    "AXTitleUIElement",
];

/// Returns `true` only when reading `AXValue` is safe and meaningful.
/// Password fields (`AXSecureTextField` subrole or role) ALWAYS return `false`.
pub fn should_read_macos_value(role: &str, subrole: Option<&str>) -> bool {
    if role == "AXSecureTextField" || subrole == Some("AXSecureTextField") {
        return false;
    }
    matches!(role, "AXTextField" | "AXTextArea" | "AXStaticText")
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

/// Rejects physical input when any on-screen window above the target overlaps
/// the target bounds.
pub fn check_window_occlusion(target: Bounds, above_windows: &[Bounds]) -> Result<()> {
    for above in above_windows {
        if rects_overlap(target, *above) {
            return Err(err(
                "target_occluded",
                "Target is obscured by an overlapping window above it",
            ));
        }
    }
    Ok(())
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
        assert!(should_read_macos_value("AXTextField", None));
        assert!(should_read_macos_value(
            "AXTextField",
            Some("AXSearchField")
        ));
        assert!(should_read_macos_value("AXStaticText", None));
        assert!(!should_read_macos_value("AXButton", None));
    }

    #[test]
    fn window_occlusion_rejects_overlapping_window_above_target() {
        let target = Bounds {
            x: 100.0,
            y: 100.0,
            width: 80.0,
            height: 30.0,
        };
        let disjoint = Bounds {
            x: 300.0,
            y: 100.0,
            width: 80.0,
            height: 30.0,
        };
        let overlapping = Bounds {
            x: 120.0,
            y: 90.0,
            width: 50.0,
            height: 50.0,
        };
        assert!(check_window_occlusion(target, &[]).is_ok());
        assert!(check_window_occlusion(target, &[disjoint]).is_ok());
        assert_eq!(
            check_window_occlusion(target, &[disjoint, overlapping])
                .unwrap_err()
                .code,
            "target_occluded"
        );
    }
}
