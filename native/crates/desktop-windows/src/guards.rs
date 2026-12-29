//! Pure Windows UI Automation security and occlusion guards.
//!
//! Compiled on Windows and under `cfg(test)` on every host so password-never-read
//! and Z-order occlusion invariants are verified in cross-platform CI.

use desktop_core::{Bounds, Result, check_unobscured};

/// Returns `true` when `IUIAutomationValuePattern::CurrentValue` may be read.
/// Password fields (`IsPassword == true`) are unconditionally refused.
pub(crate) fn should_read_uia_value(has_value_pattern: bool, is_password: bool) -> bool {
    has_value_pattern && !is_password
}

/// Fails closed with `window_occluded` if any visible window stacked above
/// `target` in Z-order overlaps `target`.
pub(crate) fn check_window_unobscured(target: Bounds, above_windows: &[Bounds]) -> Result<()> {
    check_unobscured(target, above_windows, "Windows")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn password_uia_control_never_reads_value() {
        assert!(!should_read_uia_value(true, true));
        assert!(!should_read_uia_value(false, true));
        assert!(!should_read_uia_value(false, false));
        assert!(should_read_uia_value(true, false));
    }

    #[test]
    fn z_order_occlusion_rejects_overlapping_window_above_target() {
        let target = Bounds {
            x: 0.0,
            y: 0.0,
            width: 500.0,
            height: 400.0,
        };
        let non_overlapping = Bounds {
            x: 600.0,
            y: 0.0,
            width: 300.0,
            height: 300.0,
        };
        let overlapping = Bounds {
            x: 200.0,
            y: 200.0,
            width: 100.0,
            height: 100.0,
        };
        assert!(check_window_unobscured(target, &[non_overlapping]).is_ok());
        let err = check_window_unobscured(target, &[non_overlapping, overlapping]).unwrap_err();
        assert_eq!(err.code, "window_occluded");
    }
}
