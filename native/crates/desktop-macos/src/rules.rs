//! Decisions the macOS backend makes from values it read, kept free of system
//! calls so that they are tested on every platform.

/// The scroll bar step and page actions for a scroll. Positive is down, as for the
/// wheel events of a foreground session.
pub(crate) fn scroll_actions(scroll_y: i32) -> (&'static str, &'static str) {
    if scroll_y > 0 {
        ("AXIncrement", "AXScrollDownByPage")
    } else {
        ("AXDecrement", "AXScrollUpByPage")
    }
}

/// The answer of a control to one Accessibility action.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Attempt {
    Done,
    /// The control has no such action, so nothing happened.
    Unsupported,
    /// The status it failed with. It may have moved all the same.
    Failed(i32),
}

/// Scrolls one container: `lines` steps of its scroll bar or, without a bar that
/// can be stepped, one page. Many scroll bars have no step action of their own.
pub(crate) fn scroll_container(
    lines: u32,
    step: Option<impl FnMut() -> Attempt>,
    page: impl FnOnce() -> Attempt,
) -> Attempt {
    let Some(mut step) = step else {
        return page();
    };
    for done in 0..lines {
        match step() {
            Attempt::Done => {}
            // A bar at its end refuses further steps, as a wheel would do
            // nothing more.
            _ if done > 0 => break,
            Attempt::Unsupported => return page(),
            failed => return failed,
        }
    }
    Attempt::Done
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
    fn positive_scrolls_down() {
        assert_eq!(scroll_actions(3), ("AXIncrement", "AXScrollDownByPage"));
        assert_eq!(scroll_actions(-3), ("AXDecrement", "AXScrollUpByPage"));
    }

    #[test]
    fn a_scroll_bar_without_steps_leaves_the_page_action() {
        use Attempt::{Done, Failed, Unsupported};
        // (answers of the bar, answer of the page action, outcome, pages)
        for (bar, page, outcome, pages) in [
            (Some(vec![Done, Done, Done]), Done, Done, 0),
            (Some(vec![Unsupported]), Done, Done, 1),
            (Some(vec![Unsupported]), Unsupported, Unsupported, 1),
            (None, Done, Done, 1),
            // At its end after one step: that is all there was to scroll.
            (Some(vec![Done, Failed(-25200)]), Done, Done, 0),
            // It may have moved, so a page on top could be one scroll too many.
            (Some(vec![Failed(-25200)]), Done, Failed(-25200), 0),
        ] {
            let mut paged = 0;
            let answers = bar.clone().map(|answers| {
                let mut answers = answers.into_iter();
                move || answers.next().unwrap()
            });
            let seen = scroll_container(3, answers, || {
                paged += 1;
                page
            });
            assert_eq!((seen, paged), (outcome, pages), "{bar:?}");
        }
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
