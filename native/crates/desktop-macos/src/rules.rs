//! Decisions the macOS backend makes from values it read, kept free of system
//! calls so that they are tested on every platform.

/// The state of a checkbox, radio button or switch from its `AXValue`. AppKit
/// reports a number, and 2 there is the mixed state of a three-state checkbox.
pub(crate) fn toggle_state(value: i64) -> Option<&'static str> {
    match value {
        0 => Some("off"),
        1 => Some("on"),
        2 => Some("mixed"),
        _ => None,
    }
}

/// The scroll bar step and page actions for a scroll. Positive is down, as for the
/// wheel events of a foreground session.
pub(crate) fn scroll_actions(scroll_y: i32) -> (&'static str, &'static str) {
    if scroll_y > 0 {
        ("AXIncrement", "AXScrollDownByPage")
    } else {
        ("AXDecrement", "AXScrollUpByPage")
    }
}

/// The virtual key that types a character on the current layout.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct CharacterKey {
    pub code: u16,
    /// Whether the layout types the character only with Shift held.
    pub shift: bool,
}

/// Keys of the numeric keypad. They type the same characters as the main keys, but
/// applications bind shortcuts to the main ones.
const KEYPAD: std::ops::RangeInclusive<u16> = 65..=92;

/// Finds the key for `character`, where `types` gives what a key code produces
/// without and with Shift. A key that needs no Shift is preferred.
pub(crate) fn character_key(
    character: char,
    types: impl Fn(u16, bool) -> Option<char>,
) -> Option<CharacterKey> {
    [false, true].into_iter().find_map(|shift| {
        (0..128)
            .filter(|code| !KEYPAD.contains(code))
            .find(|code| types(*code, shift) == Some(character))
            .map(|code| CharacterKey { code, shift })
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numeric_toggle_values_are_states() {
        assert_eq!(toggle_state(0), Some("off"));
        assert_eq!(toggle_state(1), Some("on"));
        assert_eq!(toggle_state(2), Some("mixed"));
        assert_eq!(toggle_state(3), None);
    }

    #[test]
    fn positive_scrolls_down() {
        assert_eq!(scroll_actions(3), ("AXIncrement", "AXScrollDownByPage"));
        assert_eq!(scroll_actions(-3), ("AXDecrement", "AXScrollUpByPage"));
    }

    #[test]
    fn a_character_the_layout_types_with_shift_asks_for_shift() {
        // German: 7 is on key 26 and / is Shift+7; the keypad has / of its own.
        let german = |code, shift| match (code, shift) {
            (0, false) => Some('a'),
            (0, true) => Some('A'),
            (26, false) | (89, _) => Some('7'),
            (26, true) | (75, _) => Some('/'),
            _ => None,
        };
        let key = |code, shift| Some(CharacterKey { code, shift });
        assert_eq!(character_key('a', german), key(0, false));
        assert_eq!(character_key('7', german), key(26, false));
        assert_eq!(character_key('/', german), key(26, true));
        assert_eq!(character_key('[', german), None);
    }
}
