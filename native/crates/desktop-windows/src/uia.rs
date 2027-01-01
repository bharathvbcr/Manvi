//! Cached Windows UI Automation (11 core properties)
//! with strict `ValuePattern.Value` cache exclusion and password-field guard.
//!
//! Portable property policy and password exclusion logic compile on all host
//! OSes so unit tests verify password protection everywhere.

/// UIA Property IDs cached in the single `IUIAutomationCacheRequest`.
///
/// Explicitly **excludes** `UIA_ValueValuePropertyId` (30045) so password or
/// sensitive field values are never bulk-cached across the UIA tree.
pub(crate) const UIA_CONTROL_TYPE_PROPERTY_ID: i32 = 30003;
pub(crate) const UIA_BOUNDING_RECTANGLE_PROPERTY_ID: i32 = 30001;
pub(crate) const UIA_NAME_PROPERTY_ID: i32 = 30005;
pub(crate) const UIA_AUTOMATION_ID_PROPERTY_ID: i32 = 30011;
pub(crate) const UIA_CLASS_NAME_PROPERTY_ID: i32 = 30012;
pub(crate) const UIA_IS_ENABLED_PROPERTY_ID: i32 = 30010;
pub(crate) const UIA_IS_OFFSCREEN_PROPERTY_ID: i32 = 30022;
pub(crate) const UIA_IS_PASSWORD_PROPERTY_ID: i32 = 30019;
pub(crate) const UIA_HAS_KEYBOARD_FOCUS_PROPERTY_ID: i32 = 30008;
pub(crate) const UIA_IS_KEYBOARD_FOCUSABLE_PROPERTY_ID: i32 = 30009;
pub(crate) const UIA_VALUE_IS_READ_ONLY_PROPERTY_ID: i32 = 30046;

/// Uncached property ID that MUST NEVER be added to the cache request.
pub(crate) const UIA_VALUE_VALUE_PROPERTY_ID: i32 = 30045;

/// The 11 core UIA properties requested in a single `IUIAutomationCacheRequest`.
pub(crate) const CORE_CACHED_PROPERTIES: [i32; 11] = [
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

/// Returns `true` only when it is safe to perform an uncached `ValuePattern.Value`
/// read on a UIA element.
///
/// Always returns `false` if the element itself is a password field OR any
/// ancestor in the UIA tree is a password field, guaranteeing password values
/// are never cached or emitted.
pub(crate) fn reads_value(
    is_password: bool,
    ancestor_is_password: bool,
    has_value_pattern: bool,
) -> bool {
    !is_password && !ancestor_is_password && has_value_pattern
}

#[cfg(target_os = "windows")]
mod win {
    use super::*;
    use desktop_core::{DesktopError, Result, err};
    use windows::Win32::UI::Accessibility::{
        IUIAutomation, IUIAutomationCacheRequest, TreeScope, TreeScope_Children, TreeScope_Element,
        UIA_InvokePatternId, UIA_PROPERTY_ID, UIA_TogglePatternId, UIA_ValuePatternId,
    };

    fn native(e: windows::core::Error) -> DesktopError {
        err("native_api", e.to_string())
    }

    /// Creates a single `IUIAutomationCacheRequest` for the 11 core properties
    /// while keeping `ValuePattern.Value` strictly
    /// uncached.
    pub(crate) fn build_cache_request(client: &IUIAutomation) -> Result<IUIAutomationCacheRequest> {
        unsafe {
            let cache = client.CreateCacheRequest().map_err(native)?;
            for prop_id in &CORE_CACHED_PROPERTIES {
                debug_assert_ne!(*prop_id, UIA_VALUE_VALUE_PROPERTY_ID);
                cache
                    .AddProperty(UIA_PROPERTY_ID(*prop_id))
                    .map_err(native)?;
            }
            cache.AddPattern(UIA_InvokePatternId).map_err(native)?;
            cache.AddPattern(UIA_ValuePatternId).map_err(native)?;
            cache.AddPattern(UIA_TogglePatternId).map_err(native)?;
            cache
                .SetTreeScope(TreeScope(TreeScope_Element.0 | TreeScope_Children.0))
                .map_err(native)?;
            Ok(cache)
        }
    }
}

#[cfg(target_os = "windows")]
pub(crate) use win::build_cache_request;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cache_request_lists_11_core_properties_without_value_property() {
        assert_eq!(CORE_CACHED_PROPERTIES.len(), 11);
        assert!(!CORE_CACHED_PROPERTIES.contains(&UIA_VALUE_VALUE_PROPERTY_ID));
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
}
