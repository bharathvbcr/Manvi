//! Existing X11 keymap only. No clipboard, layout switch, or global remapping.
//!
//! Supports bounded multi-level keymap lookup (levels 0..4: unshifted, Shift,
//! ISO_Level3_Shift / Mode_switch, and Shift + Level3) with explicit fallback
//! diagnostics that never disclose the text being entered.
use desktop_core::{DesktopError, Result};

/// Bounded character cap for the XTest keyboard fallback path when AT-SPI
/// `EditableText` is unavailable.
pub(super) const MAX_XTEST_CHARS: usize = 1024;

#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) struct Stroke {
    pub code: u8,
    pub modifiers: Vec<u8>,
}

/// Maps a single Unicode scalar value to its X11 keysym.
fn char_to_keysym(c: char) -> u32 {
    if u32::from(c) <= 0xff {
        u32::from(c)
    } else {
        0x0100_0000 | u32::from(c)
    }
}

pub(super) fn plan(
    first: u8,
    per: u8,
    symbols: &[u32],
    modifiers: &[u8],
    text: &str,
    replace: bool,
) -> Result<Vec<Stroke>> {
    let fail = |reason: &str| DesktopError::new("keyboard_mapping_unavailable", reason);

    if per < 2
        || symbols.is_empty()
        || !symbols.len().is_multiple_of(usize::from(per))
        || modifiers.is_empty()
        || !modifiers.len().is_multiple_of(8)
    {
        return Err(fail("X11 keyboard or modifier mapping table is malformed"));
    }
    if text.chars().count() > MAX_XTEST_CHARS {
        return Err(fail(
            "Text exceeds bounded XTest fallback character limit (AT-SPI EditableText is unavailable)",
        ));
    }
    if text.chars().any(char::is_control) {
        return Err(fail(
            "Text contains control characters unsupported by XTest fallback",
        ));
    }

    let group = modifiers.len() / 8;
    let find_in_mod_group = |symbol: u32, modifier_group: Option<usize>| -> Option<u8> {
        symbols
            .chunks_exact(usize::from(per))
            .enumerate()
            .find_map(|(i, row)| {
                let code = u8::try_from(usize::from(first) + i).ok()?;
                if row[0] != symbol {
                    return None;
                }
                if let Some(index) = modifier_group
                    && !modifiers[index * group..(index + 1) * group].contains(&code)
                {
                    return None;
                }
                Some(code)
            })
    };

    let shift = find_in_mod_group(0xffe1, Some(0))
        .or_else(|| find_in_mod_group(0xffe2, Some(0)))
        .ok_or_else(|| fail("X11 keymap lacks required Shift modifier mapping"))?;
    let control = find_in_mod_group(0xffe3, Some(2))
        .or_else(|| find_in_mod_group(0xffe4, Some(2)))
        .ok_or_else(|| fail("X11 keymap lacks required Control modifier mapping"))?;
    // Optional Level3 / AltGr modifier (ISO_Level3_Shift = 0xfe03, Mode_switch = 0xff7e)
    // in any of Mod1..Mod5 (modifier groups 3..8).
    let level3 = (3..8).find_map(|grp| {
        find_in_mod_group(0xfe03, Some(grp)).or_else(|| find_in_mod_group(0xff7e, Some(grp)))
    });

    let mut result = Vec::new();
    if replace {
        result.push(Stroke {
            code: find_in_mod_group(u32::from('a'), None)
                .filter(|code| !modifiers.contains(code))
                .ok_or_else(|| fail("X11 keymap lacks unmapped 'a' key for select-all"))?,
            modifiers: vec![control],
        });
    }
    for c in text.chars() {
        let symbol = char_to_keysym(c);
        let stroke = symbols
            .chunks_exact(usize::from(per))
            .enumerate()
            .find_map(|(i, row)| {
                let code = u8::try_from(usize::from(first) + i).ok()?;
                if modifiers.contains(&code) {
                    return None;
                }
                if row[0] == symbol {
                    Some(Stroke {
                        code,
                        modifiers: Vec::new(),
                    })
                } else if row[1] == symbol {
                    Some(Stroke {
                        code,
                        modifiers: vec![shift],
                    })
                } else if per >= 3
                    && row[2] == symbol
                    && let Some(l3) = level3
                {
                    Some(Stroke {
                        code,
                        modifiers: vec![l3],
                    })
                } else if per >= 4
                    && row[3] == symbol
                    && let Some(l3) = level3
                {
                    Some(Stroke {
                        code,
                        modifiers: vec![l3, shift],
                    })
                } else {
                    None
                }
            })
            .ok_or_else(|| {
                fail(
                    "Text contains characters not present in active X11 keymap levels (AT-SPI EditableText is unavailable)",
                )
            })?;
        result.push(stroke);
    }
    // Replacing with empty text still has to delete the selection.
    if replace && text.is_empty() {
        result.push(Stroke {
            code: find_in_mod_group(0xff08, None)
                .ok_or_else(|| fail("X11 keymap lacks BackSpace mapping"))?,
            modifiers: Vec::new(),
        });
    }
    Ok(result)
}

fn key_token_to_keysym(token: &str) -> Option<u32> {
    if let [b] = token.as_bytes() {
        return Some(u32::from(*b));
    }
    Some(match token {
        "enter" => 0xff0d,
        "tab" => 0xff09,
        "escape" => 0xff1b,
        "space" => 0x0020,
        "backspace" => 0xff08,
        "delete" => 0xffff,
        "up" => 0xff52,
        "down" => 0xff54,
        "left" => 0xff51,
        "right" => 0xff53,
        "home" => 0xff50,
        "end" => 0xff57,
        "page_up" => 0xff55,
        "page_down" => 0xff56,
        "f1" => 0xffbe,
        "f2" => 0xffbf,
        "f3" => 0xffc0,
        "f4" => 0xffc1,
        "f5" => 0xffc2,
        "f6" => 0xffc3,
        "f7" => 0xffc4,
        "f8" => 0xffc5,
        "f9" => 0xffc6,
        "f10" => 0xffc7,
        "f11" => 0xffc8,
        "f12" => 0xffc9,
        _ => return None,
    })
}

/// One stroke for a chord of validated tokens.
pub(super) fn plan_chord(
    first: u8,
    per: u8,
    symbols: &[u32],
    modifiers: &[u8],
    chord_modifiers: &[String],
    key_token: &str,
) -> Result<Stroke> {
    let fail = || {
        DesktopError::new(
            "keyboard_mapping_unavailable",
            "Key chord cannot be represented safely by the current X11 keyboard mapping",
        )
    };
    if per < 2
        || symbols.is_empty()
        || !symbols.len().is_multiple_of(usize::from(per))
        || modifiers.is_empty()
        || !modifiers.len().is_multiple_of(8)
    {
        return Err(fail());
    }
    let group = modifiers.len() / 8;
    let rows = || {
        symbols
            .chunks_exact(usize::from(per))
            .enumerate()
            .filter_map(|(i, row)| Some((u8::try_from(usize::from(first) + i).ok()?, row)))
    };
    // A key only acts as a modifier while the server maps it to one.
    let find_mod = |wanted: [u32; 2], groups: std::ops::Range<usize>| {
        wanted.into_iter().find_map(|symbol| {
            rows().find_map(|(code, row)| {
                (row[0] == symbol
                    && modifiers[groups.start * group..groups.end * group].contains(&code))
                .then_some(code)
            })
        })
    };
    let shift = || find_mod([0xffe1, 0xffe2], 0..1).ok_or_else(fail);
    let mut held = Vec::with_capacity(chord_modifiers.len() + 1);
    for name in chord_modifiers {
        held.push(match name.as_str() {
            "shift" => shift()?,
            "ctrl" => find_mod([0xffe3, 0xffe4], 2..3).ok_or_else(fail)?,
            "alt" => find_mod([0xffe9, 0xffea], 3..8).ok_or_else(fail)?,
            "meta" => find_mod([0xffeb, 0xffec], 3..8).ok_or_else(fail)?,
            _ => return Err(fail()),
        });
    }
    let keysym = key_token_to_keysym(key_token).ok_or_else(fail)?;
    let at_level = |level: usize| {
        rows().find_map(|(code, row)| {
            (row[level] == keysym && !modifiers.contains(&code)).then_some(code)
        })
    };
    // A key that needs no shift is preferred wherever it is on the keyboard.
    let code = match at_level(0) {
        Some(code) => code,
        None => {
            let code = at_level(1).ok_or_else(fail)?;
            let shift = shift()?;
            if !held.contains(&shift) {
                held.push(shift);
            }
            code
        }
    };
    Ok(Stroke {
        code,
        modifiers: held,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refuses_unmapped_text_before_dispatch_and_uses_only_existing_modifiers() {
        let map = [
            0xffe1, 0xffe1, 0xffe3, 0xffe3, 97, 65, 49, 33, 0xff08, 0xff08,
        ];
        let modifiers = [8, 0, 9, 0, 0, 0, 0, 0];
        assert_eq!(
            plan(8, 2, &map, &modifiers, "A1", true).unwrap(),
            vec![
                Stroke {
                    code: 10,
                    modifiers: vec![9],
                },
                Stroke {
                    code: 10,
                    modifiers: vec![8],
                },
                Stroke {
                    code: 11,
                    modifiers: vec![],
                },
            ]
        );
        for text in ["a\n", "💳", "\0"] {
            let err = plan(8, 2, &map, &modifiers, text, true).unwrap_err();
            assert_eq!(err.code, "keyboard_mapping_unavailable");
            assert!(!err.message.contains("💳"));
        }
        assert!(plan(8, 2, &map, &[0; 8], "a", true).is_err());
        // Over 256 chars now succeeds up to MAX_XTEST_CHARS; over MAX_XTEST_CHARS is refused.
        assert_eq!(
            plan(8, 2, &map, &modifiers, &"a".repeat(300), false)
                .unwrap()
                .len(),
            300
        );
        let too_long = plan(
            8,
            2,
            &map,
            &modifiers,
            &"a".repeat(MAX_XTEST_CHARS + 1),
            true,
        )
        .unwrap_err();
        assert!(too_long.message.contains("limit"), "{}", too_long.message);
        assert_eq!(plan(8, 2, &map, &modifiers, "", true).unwrap().len(), 2);
    }

    #[test]
    fn supports_four_level_keymap_with_iso_level3_shift() {
        // 4 keysyms per keycode:
        // code 8: Shift_L (0xffe1)
        // code 9: Control_L (0xffe3)
        // code 10: ISO_Level3_Shift (0xfe03) in Mod5 (group 7)
        // code 11: 'e' (0x65), 'E' (0x45), '€' (0x0100_20ac), 'É' (0xc9)
        let map = [
            0xffe1,
            0xffe1,
            0,
            0,
            0xffe3,
            0xffe3,
            0,
            0,
            0xfe03,
            0xfe03,
            0,
            0,
            u32::from('e'),
            u32::from('E'),
            0x0100_20ac,
            0x00c9,
        ];
        // 1 keycode per modifier group: Shift=8, Control=9, Mod5=10
        let modifiers = [8, 0, 9, 0, 0, 0, 0, 10];
        let strokes = plan(8, 4, &map, &modifiers, "eE€É", false).unwrap();
        assert_eq!(
            strokes,
            vec![
                Stroke {
                    code: 11,
                    modifiers: vec![],
                },
                Stroke {
                    code: 11,
                    modifiers: vec![8],
                },
                Stroke {
                    code: 11,
                    modifiers: vec![10],
                },
                Stroke {
                    code: 11,
                    modifiers: vec![10, 8],
                },
            ]
        );
    }

    #[test]
    fn plans_key_chord_with_modifiers_and_rejects_unmapped_tokens() {
        let map = [
            0xffe1,
            0xffe1, // code 8: Shift
            0xffe3,
            0xffe3, // code 9: Control
            0xffe9,
            0xffe9, // code 10: Alt
            0xffeb,
            0xffeb, // code 11: Super/Meta
            0xff09,
            0xff09, // code 12: Tab
            b'f' as u32,
            b'F' as u32, // code 13: f
            b'=' as u32,
            b'+' as u32, // code 14: = / +
        ];
        let modifiers = [8, 0, 9, 10, 0, 0, 11, 0];
        let chord = plan_chord(
            8,
            2,
            &map,
            &modifiers,
            &["ctrl".into(), "shift".into()],
            "tab",
        )
        .unwrap();
        assert_eq!(
            chord,
            Stroke {
                code: 12,
                modifiers: vec![9, 8],
            }
        );
        let zoom_in = plan_chord(8, 2, &map, &modifiers, &["ctrl".into()], "+").unwrap();
        assert_eq!(
            zoom_in,
            Stroke {
                code: 14,
                modifiers: vec![9, 8],
            }
        );
        assert!(plan_chord(8, 2, &map, &modifiers, &["ctrl".into()], "unknown").is_err());
        assert!(plan_chord(8, 2, &map, &modifiers, &["bogus".into()], "f").is_err());
        // An Alt key that the server maps to no modifier would type plain "f".
        let no_alt = [8, 0, 9, 0, 0, 0, 11, 0];
        assert!(plan_chord(8, 2, &map, &no_alt, &["alt".into()], "f").is_err());
    }
}
