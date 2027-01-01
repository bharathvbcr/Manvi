//! Key chords: one key with modifiers, named by lowercase tokens that mean the
//! same in the Go client (`ValidateKeyChord` in manvi/workflow/spec.go).
use crate::{DesktopError, Node, Result, err};

/// Whether `token` is a canonical modifier.
pub fn is_valid_modifier_token(token: &str) -> bool {
    matches!(token, "ctrl" | "alt" | "shift" | "meta")
}

/// Whether `token` is a canonical key: one printable ASCII character that needs
/// no name, or a named key.
pub fn is_valid_key_token(token: &str) -> bool {
    if let [b] = token.as_bytes() {
        return b.is_ascii_lowercase() || b.is_ascii_digit() || b"+-=[]\\;',./`".contains(b);
    }
    matches!(
        token,
        "enter"
            | "tab"
            | "escape"
            | "space"
            | "backspace"
            | "delete"
            | "up"
            | "down"
            | "left"
            | "right"
            | "home"
            | "end"
            | "page_up"
            | "page_down"
            | "f1"
            | "f2"
            | "f3"
            | "f4"
            | "f5"
            | "f6"
            | "f7"
            | "f8"
            | "f9"
            | "f10"
            | "f11"
            | "f12"
    )
}

pub(crate) fn validate(modifiers: &[String], key: Option<&str>) -> Result<()> {
    let invalid = |message| Err(err("invalid_action", message));
    if !key.is_some_and(is_valid_key_token) {
        return invalid("Key chord requires a normalized key token");
    }
    for (i, modifier) in modifiers.iter().enumerate() {
        if !is_valid_modifier_token(modifier) {
            return invalid("Key chord modifier token is not valid or normalized");
        }
        if modifiers[..i].contains(modifier) {
            return invalid("Key chord modifiers must not repeat");
        }
    }
    Ok(())
}

/// Refuses chords that the window system takes for itself: they reach another
/// window, the shell or the login session, and never the attached window.
pub fn check_chord_scope(modifiers: &[String], key: &str) -> Result<()> {
    let held = |name: &str| modifiers.iter().any(|m| m == name);
    if leaves_window(cfg!(target_os = "macos"), held, key) {
        return Err(err(
            "chord_reserved",
            "The window system takes this chord before the attached window",
        ));
    }
    Ok(())
}

fn leaves_window(macos: bool, held: impl Fn(&str) -> bool, key: &str) -> bool {
    let (ctrl, alt, meta) = (held("ctrl"), held("alt"), held("meta"));
    let function = key.len() > 1 && key.starts_with('f');
    if macos {
        // Switching applications and spaces, Spotlight, force quit, log out,
        // lock and screen capture.
        return (meta && matches!(key, "tab" | "space"))
            || (meta && alt && key == "escape")
            || (meta && key == "q" && (ctrl || held("shift")))
            || (meta && held("shift") && matches!(key, "3" | "4" | "5"))
            || (ctrl && matches!(key, "up" | "down" | "left" | "right"));
    }
    meta || (alt && matches!(key, "tab" | "escape" | "space"))
        || (ctrl && key == "escape")
        || (ctrl && alt && (function || matches!(key, "delete" | "backspace")))
}

/// Keys go to whatever has the focus. A chord may be addressed to the window as
/// a whole, or to the control that has the focus, and to nothing else.
pub fn chord_recipient(node: &Node, focused: bool) -> Result<()> {
    if node.parent.is_some() && !focused {
        return Err(err(
            "focus_required",
            "A key chord needs the window itself or the focused control as its target",
        ));
    }
    Ok(())
}

/// The mistake of a chord dispatched without its key, which validation refuses.
pub fn chord_key(key: Option<&str>) -> Result<&str> {
    key.ok_or_else(|| {
        DesktopError::new(
            "invalid_action",
            "Key chord requires a normalized key token",
        )
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn chords_that_leave_the_window_are_refused() {
        let leaves = |macos: bool, chord: &str| {
            let mut parts: Vec<&str> = chord.split(' ').collect();
            let key = parts.pop().unwrap();
            leaves_window(macos, |m| parts.contains(&m), key)
        };
        for chord in [
            "meta r",
            "meta l",
            "alt tab",
            "alt escape",
            "alt space",
            "ctrl escape",
            "ctrl shift escape",
            "ctrl alt delete",
            "ctrl alt f2",
        ] {
            assert!(leaves(false, chord), "{chord}");
        }
        for chord in [
            "ctrl f",
            "ctrl shift tab",
            "ctrl z",
            "alt f4",
            "f5",
            "escape",
            "alt f",
        ] {
            assert!(!leaves(false, chord), "{chord}");
        }
        for chord in [
            "meta tab",
            "meta space",
            "meta alt escape",
            "ctrl meta q",
            "ctrl left",
        ] {
            assert!(leaves(true, chord), "{chord}");
        }
        for chord in ["meta f", "meta z", "meta shift z", "ctrl tab", "meta left"] {
            assert!(!leaves(true, chord), "{chord}");
        }
    }

    #[test]
    fn a_chord_reaches_the_window_or_the_focused_control() {
        let window = Node::default();
        let control = Node {
            parent: Some("window".into()),
            ..Node::default()
        };
        chord_recipient(&window, false).unwrap();
        chord_recipient(&control, true).unwrap();
        assert_eq!(
            chord_recipient(&control, false).unwrap_err().code,
            "focus_required"
        );
    }
}
