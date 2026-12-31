//! What each key types on the current keyboard layout, from Text Input Services.
use desktop_core::{Result, err};
use objc2_core_foundation::{CFData, CFRetained, CFString, CFType};
use std::ptr::NonNull;

#[link(name = "Carbon", kind = "framework")]
unsafe extern "C" {
    static kTISPropertyUnicodeKeyLayoutData: NonNull<CFString>;
    fn TISCopyCurrentKeyboardLayoutInputSource() -> *mut CFType;
    fn TISGetInputSourceProperty(source: *const CFType, key: NonNull<CFString>) -> *const CFData;
    fn LMGetKbdType() -> u8;
    fn UCKeyTranslate(
        layout: *const u8,
        key_code: u16,
        action: u16,
        modifiers: u32,
        keyboard_type: u32,
        options: u32,
        dead_key_state: *mut u32,
        max_length: usize,
        length: *mut usize,
        text: *mut u16,
    ) -> i32;
}

/// The layout in use when it was read. Main thread only, as Text Input Services is.
pub(crate) struct KeyboardLayout {
    // Owns the memory `data` points into.
    _source: CFRetained<CFType>,
    data: *const u8,
    keyboard: u32,
}

impl KeyboardLayout {
    pub(crate) fn current() -> Result<Self> {
        let unavailable = || {
            err(
                "keyboard_mapping_unavailable",
                "The current keyboard layout cannot be read",
            )
        };
        // Copy returns a +1 reference, or null without a layout.
        let source = NonNull::new(unsafe { TISCopyCurrentKeyboardLayoutInputSource() })
            .map(|source| unsafe { CFRetained::from_raw(source) })
            .ok_or_else(unavailable)?;
        let layout =
            unsafe { TISGetInputSourceProperty(&*source, kTISPropertyUnicodeKeyLayoutData) };
        // The property is borrowed from the source, which outlives this use.
        let data = unsafe { layout.as_ref() }
            .map(CFData::byte_ptr)
            .filter(|data| !data.is_null())
            .ok_or_else(unavailable)?;
        Ok(Self {
            _source: source,
            data,
            keyboard: u32::from(unsafe { LMGetKbdType() }),
        })
    }

    /// The single character `code` types, with or without Shift.
    pub(crate) fn types(&self, code: u16, shift: bool) -> Option<char> {
        const DISPLAY: u16 = 3; // kUCKeyActionDisplay
        const NO_DEAD_KEYS: u32 = 1; // kUCKeyTranslateNoDeadKeysMask
        const SHIFT: u32 = 2; // shiftKey >> 8
        let mut dead_keys = 0;
        let mut length = 0;
        let mut text = [0u16; 4];
        let status = unsafe {
            UCKeyTranslate(
                self.data,
                code,
                DISPLAY,
                if shift { SHIFT } else { 0 },
                self.keyboard,
                NO_DEAD_KEYS,
                &mut dead_keys,
                text.len(),
                &mut length,
                text.as_mut_ptr(),
            )
        };
        if status != 0 {
            return None;
        }
        let mut characters = char::decode_utf16(text.get(..length)?.iter().copied());
        let character = characters.next()?.ok()?;
        characters.next().is_none().then_some(character)
    }
}
