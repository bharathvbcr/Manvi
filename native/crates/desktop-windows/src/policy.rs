//! Pure Windows UIA privacy, cache-request, and window occlusion policy helpers.
//! Compiled on all platforms so unit tests verify invariants everywhere.
use desktop_core::{Bounds, Result, err};

/// UIA property IDs included in the single `IUIAutomationCacheRequest` per walk.
/// `UIA_ValueValuePropertyId` (30045) is deliberately excluded so password field
/// values are never pre-fetched into native memory before `IsPassword` is checked.
pub const UIA_VALUE_VALUE_PROPERTY_ID: u32 = 30045;
pub const UIA_CONTROL_TYPE_PROPERTY_ID: u32 = 30003;
pub const UIA_BOUNDING_RECTANGLE_PROPERTY_ID: u32 = 30001;
pub const UIA_NAME_PROPERTY_ID: u32 = 30005;
pub const UIA_IS_ENABLED_PROPERTY_ID: u32 = 30010;
pub const UIA_AUTOMATION_ID_PROPERTY_ID: u32 = 30011;
pub const UIA_IS_PASSWORD_PROPERTY_ID: u32 = 30019;
pub const UIA_VALUE_IS_READ_ONLY_PROPERTY_ID: u32 = 30046;

pub const CACHED_UIA_PROPERTY_IDS: &[u32] = &[
    UIA_CONTROL_TYPE_PROPERTY_ID,
    UIA_BOUNDING_RECTANGLE_PROPERTY_ID,
    UIA_NAME_PROPERTY_ID,
    UIA_IS_ENABLED_PROPERTY_ID,
    UIA_AUTOMATION_ID_PROPERTY_ID,
    UIA_IS_PASSWORD_PROPERTY_ID,
    UIA_VALUE_IS_READ_ONLY_PROPERTY_ID,
];

/// Returns `true` only when reading `IUIAutomationValuePattern::CurrentValue`
/// is permitted. Password elements (`IsPassword == true`) ALWAYS return `false`.
pub fn should_read_windows_value(has_value_pattern: bool, is_password: bool) -> bool {
    has_value_pattern && !is_password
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

/// Rejects physical input when any visible top-level window above the target
/// HWND overlaps the target bounds.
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
    fn uia_cache_request_excludes_value_value_property_id() {
        assert!(!CACHED_UIA_PROPERTY_IDS.contains(&UIA_VALUE_VALUE_PROPERTY_ID));
        assert!(CACHED_UIA_PROPERTY_IDS.contains(&UIA_IS_PASSWORD_PROPERTY_ID));
        assert!(CACHED_UIA_PROPERTY_IDS.contains(&UIA_CONTROL_TYPE_PROPERTY_ID));
        assert!(CACHED_UIA_PROPERTY_IDS.contains(&UIA_NAME_PROPERTY_ID));
    }

    #[test]
    fn current_is_password_always_produces_none_value() {
        assert!(!should_read_windows_value(true, true));
        assert!(!should_read_windows_value(false, true));
        assert!(!should_read_windows_value(false, false));
        assert!(should_read_windows_value(true, false));
    }

    #[test]
    fn window_occlusion_rejects_overlapping_window_above_target() {
        let target = Bounds {
            x: 50.0,
            y: 50.0,
            width: 120.0,
            height: 40.0,
        };
        let aside = Bounds {
            x: 200.0,
            y: 50.0,
            width: 100.0,
            height: 100.0,
        };
        let covering = Bounds {
            x: 60.0,
            y: 60.0,
            width: 80.0,
            height: 80.0,
        };
        assert!(check_window_occlusion(target, &[]).is_ok());
        assert!(check_window_occlusion(target, &[aside]).is_ok());
        assert_eq!(
            check_window_occlusion(target, &[aside, covering])
                .unwrap_err()
                .code,
            "target_occluded"
        );
    }
}
