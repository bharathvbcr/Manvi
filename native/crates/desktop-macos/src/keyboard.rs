//! The key that types a character. The input library falls back to key code 0
//! for a character its layout lacks, which would press "a", or "q" on a French
//! keyboard, with the modifiers of the chord.
use objc2_core_foundation::{CFData, CFRetained, CFString, CFType};
use std::ptr::NonNull;

/// `kUCKeyActionDisplay`: the character that a key cap shows.
const KEY_ACTION_DISPLAY: u16 = 3;
/// `kUCKeyTranslateNoDeadKeysMask`.
const NO_DEAD_KEYS: u32 = 1;
/// Shift in the high byte of a classic event's modifiers.
const SHIFT: u32 = 0x0200 >> 8;

#[link(name = "Carbon", kind = "framework")]
unsafe extern "C" {
    static kTISPropertyUnicodeKeyLayoutData: &'static CFString;
    fn TISCopyCurrentASCIICapableKeyboardLayoutInputSource() -> *mut CFType;
    fn TISGetInputSourceProperty(source: *const CFType, key: &CFString) -> *const CFData;
    fn LMGetKbdType() -> u8;
    #[allow(clippy::too_many_arguments)]
    fn UCKeyTranslate(
        layout: *const u8,
        key_code: u16,
        action: u16,
        modifiers: u32,
        keyboard_type: u32,
        options: u32,
        dead_keys: *mut u32,
        capacity: usize,
        length: *mut usize,
        text: *mut u16,
    ) -> i32;
}

/// The key code of an ASCII character and whether it takes shift. The layout is
/// the one macOS itself uses for shortcuts when the current one is not Latin.
pub(crate) fn keycode(character: u8) -> Option<(u16, bool)> {
    // The source owns the layout data, so it is held until the search ends.
    let source = unsafe {
        CFRetained::from_raw(NonNull::new(
            TISCopyCurrentASCIICapableKeyboardLayoutInputSource(),
        )?)
    };
    let data = unsafe {
        TISGetInputSourceProperty(
            CFRetained::as_ptr(&source).as_ptr(),
            kTISPropertyUnicodeKeyLayoutData,
        )
        .as_ref()?
    };
    let layout = data.byte_ptr();
    let keyboard = u32::from(unsafe { LMGetKbdType() });
    [(0, false), (SHIFT, true)]
        .into_iter()
        .find_map(|(modifiers, shifted)| {
            (0..128u16)
                .find(|code| {
                    let (mut dead, mut length, mut text) = (0, 0, [0u16; 4]);
                    let status = unsafe {
                        UCKeyTranslate(
                            layout,
                            *code,
                            KEY_ACTION_DISPLAY,
                            modifiers,
                            keyboard,
                            NO_DEAD_KEYS,
                            &mut dead,
                            text.len(),
                            &mut length,
                            text.as_mut_ptr(),
                        )
                    };
                    status == 0 && length == 1 && text[0] == u16::from(character)
                })
                .map(|code| (code, shifted))
        })
}

#[cfg(test)]
#[test]
fn every_character_token_has_a_key_and_an_unknown_one_has_none() {
    for c in b"abcxyz0189+-=[]" {
        assert!(keycode(*c).is_some(), "{}", char::from(*c));
    }
    assert!(keycode(0x01).is_none());
}
