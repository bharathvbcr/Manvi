//! Cached Windows UI Automation (11 core properties + 3 dialog properties)
//! with strict `ValuePattern.Value` cache exclusion and password-field guard.
//!
//! Portable property policy and password exclusion logic compile on all host
//! OSes so unit tests verify password protection everywhere.

/// UIA Property IDs cached in the single `IUIAutomationCacheRequest`.
///
/// Explicitly **excludes** `UIA_ValueValuePropertyId` (30045) so password or
/// sensitive field values are never bulk-cached across the UIA tree.
pub const UIA_CONTROL_TYPE_PROPERTY_ID: i32 = 30003;
pub const UIA_BOUNDING_RECTANGLE_PROPERTY_ID: i32 = 30001;
pub const UIA_NAME_PROPERTY_ID: i32 = 30005;
pub const UIA_AUTOMATION_ID_PROPERTY_ID: i32 = 30011;
pub const UIA_CLASS_NAME_PROPERTY_ID: i32 = 30012;
pub const UIA_IS_ENABLED_PROPERTY_ID: i32 = 30010;
pub const UIA_IS_OFFSCREEN_PROPERTY_ID: i32 = 30022;
pub const UIA_IS_PASSWORD_PROPERTY_ID: i32 = 30019;
pub const UIA_HAS_KEYBOARD_FOCUS_PROPERTY_ID: i32 = 30008;
pub const UIA_IS_KEYBOARD_FOCUSABLE_PROPERTY_ID: i32 = 30009;
pub const UIA_VALUE_IS_READ_ONLY_PROPERTY_ID: i32 = 30046;

/// Dialog-detection UIA Property IDs cached alongside the 11 core properties.
pub const UIA_IS_DIALOG_PROPERTY_ID: i32 = 30174;
pub const UIA_WINDOW_IS_MODAL_PROPERTY_ID: i32 = 30077;
pub const UIA_WINDOW_IS_TOPMOST_PROPERTY_ID: i32 = 30078;

/// Uncached property ID that MUST NEVER be added to the cache request.
pub const UIA_VALUE_VALUE_PROPERTY_ID: i32 = 30045;

/// The 11 core UIA properties requested in a single `IUIAutomationCacheRequest`.
pub const CORE_CACHED_PROPERTIES: [i32; 11] = [
    UIA_CONTROL_TYPE_PROPERTY_ID,
    UIA_BOUNDING_RECTANGLE_PROPERTY_ID,
    UIA_NAME_PROPERTY_ID,
    UIA_AUTOMATION_ID_PROPERTY_ID,
    UIA_CLASS_NAME_PROPERTY_ID,
    UIA_IS_ENABLED_PROPERTY_ID,
    UIA_IS_OFFSCREEN_PROPERTY_ID,
    UIA_IS_PASSWORD_PROPERTY_ID,
    UIA_HAS_KEYBOARD_FOCUS_PROPERTY_ID,
    UIA_IS_KEYBOARD_FOCUSABLE_PROPERTY_ID,
    UIA_VALUE_IS_READ_ONLY_PROPERTY_ID,
];

/// The 3 dialog UIA properties requested in the same `IUIAutomationCacheRequest`.
pub const DIALOG_CACHED_PROPERTIES: [i32; 3] = [
    UIA_IS_DIALOG_PROPERTY_ID,
    UIA_WINDOW_IS_MODAL_PROPERTY_ID,
    UIA_WINDOW_IS_TOPMOST_PROPERTY_ID,
];

/// Returns `true` only when it is safe to perform an uncached `ValuePattern.Value`
/// read on a UIA element.
///
/// Always returns `false` if the element itself is a password field OR any
/// ancestor in the UIA tree is a password field, guaranteeing password values
/// are never cached or emitted.
pub fn reads_value(is_password: bool, ancestor_is_password: bool, has_value_pattern: bool) -> bool {
    !is_password && !ancestor_is_password && has_value_pattern
}

/// Returns `true` when the cached dialog properties indicate a dialog/modal surface.
pub fn is_dialog(is_dialog_prop: bool, is_modal: bool, is_topmost: bool) -> bool {
    is_dialog_prop || is_modal || is_topmost
}

#[cfg(target_os = "windows")]
mod win {
    use super::*;
    use desktop_core::{DesktopError, Result, err};
    use windows::Win32::UI::Accessibility::{
        IUIAutomation, IUIAutomationCacheRequest, TreeScope, TreeScope_Children, TreeScope_Element,
        UIA_InvokePatternId, UIA_PROPERTY_ID, UIA_ValuePatternId,
    };

    fn native(e: windows::core::Error) -> DesktopError {
        err("native_api", e.to_string())
    }

    /// Creates a single `IUIAutomationCacheRequest` for the 11 core properties
    /// and 3 dialog properties while keeping `ValuePattern.Value` strictly
    /// uncached.
    pub fn build_cache_request(client: &IUIAutomation) -> Result<IUIAutomationCacheRequest> {
        unsafe {
            let cache = client.CreateCacheRequest().map_err(native)?;
            for prop_id in CORE_CACHED_PROPERTIES
                .iter()
                .chain(DIALOG_CACHED_PROPERTIES.iter())
            {
                debug_assert_ne!(*prop_id, UIA_VALUE_VALUE_PROPERTY_ID);
                cache
                    .AddProperty(UIA_PROPERTY_ID(*prop_id))
                    .map_err(native)?;
            }
            cache.AddPattern(UIA_InvokePatternId).map_err(native)?;
            cache.AddPattern(UIA_ValuePatternId).map_err(native)?;
            cache
                .SetTreeScope(TreeScope(TreeScope_Element.0 | TreeScope_Children.0))
                .map_err(native)?;
            Ok(cache)
        }
    }
}

#[cfg(target_os = "windows")]
pub use win::build_cache_request;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cache_request_lists_11_core_and_3_dialog_properties_without_value_property() {
        assert_eq!(CORE_CACHED_PROPERTIES.len(), 11);
        assert_eq!(DIALOG_CACHED_PROPERTIES.len(), 3);
        assert!(!CORE_CACHED_PROPERTIES.contains(&UIA_VALUE_VALUE_PROPERTY_ID));
        assert!(!DIALOG_CACHED_PROPERTIES.contains(&UIA_VALUE_VALUE_PROPERTY_ID));
        assert!(CORE_CACHED_PROPERTIES.contains(&UIA_IS_PASSWORD_PROPERTY_ID));
    }

    #[test]
    fn reads_value_excludes_password_fields_and_password_descendants() {
        assert!(reads_value(false, false, true));
        assert!(!reads_value(false, false, false));
        // Direct password field must never read ValuePattern.Value.
        assert!(!reads_value(true, false, true));
        // Any descendant under a password field must never read ValuePattern.Value.
        assert!(!reads_value(false, true, true));
        assert!(!reads_value(true, true, true));
    }

    #[test]
    fn is_dialog_detects_dialog_modal_or_topmost_surfaces() {
        assert!(!is_dialog(false, false, false));
        assert!(is_dialog(true, false, false));
        assert!(is_dialog(false, true, false));
        assert!(is_dialog(false, false, true));
    }
}
