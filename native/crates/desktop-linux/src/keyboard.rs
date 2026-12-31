//! Existing X11 keymap only. No clipboard, layout switch, or global remapping.
use desktop_core::{DesktopError, Result};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) struct Stroke {
    pub code: u8,
    pub modifier: Option<u8>,
}

pub(super) fn plan(
    first: u8,
    per: u8,
    symbols: &[u32],
    modifiers: &[u8],
    text: &str,
    replace: bool,
) -> Result<Vec<Stroke>> {
    let fail = || {
        DesktopError::new(
            "keyboard_mapping_unavailable",
            "Text cannot be represented safely by the current X11 keyboard mapping",
        )
    };
    if per < 2
        || symbols.is_empty()
        || !symbols.len().is_multiple_of(usize::from(per))
        || modifiers.is_empty()
        || !modifiers.len().is_multiple_of(8)
        || text.chars().count() > 256
        || text.chars().any(char::is_control)
    {
        return Err(fail());
    }
    let group = modifiers.len() / 8;
    let find = |symbol: u32, modifier_group: Option<usize>| -> Option<u8> {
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
    let shift = find(0xffe1, Some(0))
        .or_else(|| find(0xffe2, Some(0)))
        .ok_or_else(fail)?;
    let control = find(0xffe3, Some(2))
        .or_else(|| find(0xffe4, Some(2)))
        .ok_or_else(fail)?;
    let mut result = Vec::new();
    if replace {
        result.push(Stroke {
            code: find(u32::from('a'), None)
                .filter(|code| !modifiers.contains(code))
                .ok_or_else(fail)?,
            modifier: Some(control),
        });
    }
    for c in text.chars() {
        let symbol = if u32::from(c) <= 0xff {
            u32::from(c)
        } else {
            0x01000000 | u32::from(c)
        };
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
                        modifier: None,
                    })
                } else if row[1] == symbol {
                    Some(Stroke {
                        code,
                        modifier: Some(shift),
                    })
                } else {
                    None
                }
            })
            .ok_or_else(fail)?;
        result.push(stroke);
    }
    // Replacing with empty text still has to delete the selection.
    if replace && text.is_empty() {
        result.push(Stroke {
            code: find(0xff08, None).ok_or_else(fail)?,
            modifier: None,
        });
    }
    Ok(result)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) struct ChordPlan {
    pub modifiers: Vec<u8>,
    pub key: u8,
}

fn key_token_to_keysym(token: &str) -> Option<u32> {
    if token.len() == 1 {
        let b = token.as_bytes()[0];
        if b.is_ascii_lowercase()
            || b.is_ascii_digit()
            || matches!(
                b,
                b'+' | b'-' | b'=' | b'[' | b']' | b'\\' | b';' | b'\'' | b',' | b'.' | b'/' | b'`'
            )
        {
            return Some(u32::from(b));
        }
        return None;
    }
    match token {
        "enter" => Some(0xff0d),
        "tab" => Some(0xff09),
        "escape" => Some(0xff1b),
        "space" => Some(0x0020),
        "backspace" => Some(0xff08),
        "delete" => Some(0xffff),
        "up" => Some(0xff52),
        "down" => Some(0xff54),
        "left" => Some(0xff51),
        "right" => Some(0xff53),
        "home" => Some(0xff50),
        "end" => Some(0xff57),
        "page_up" => Some(0xff55),
        "page_down" => Some(0xff56),
        "f1" => Some(0xffbe),
        "f2" => Some(0xffbf),
        "f3" => Some(0xffc0),
        "f4" => Some(0xffc1),
        "f5" => Some(0xffc2),
        "f6" => Some(0xffc3),
        "f7" => Some(0xffc4),
        "f8" => Some(0xffc5),
        "f9" => Some(0xffc6),
        "f10" => Some(0xffc7),
        "f11" => Some(0xffc8),
        "f12" => Some(0xffc9),
        _ => None,
    }
}

pub(super) fn plan_chord(
    first: u8,
    per: u8,
    symbols: &[u32],
    modifiers: &[u8],
    chord_modifiers: &[String],
    key_token: &str,
) -> Result<ChordPlan> {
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
    let find_mod = |syms: &[u32], modifier_group: Option<usize>| -> Option<u8> {
        for &sym in syms {
            if let Some(code) =
                symbols
                    .chunks_exact(usize::from(per))
                    .enumerate()
                    .find_map(|(i, row)| {
                        let code = u8::try_from(usize::from(first) + i).ok()?;
                        if row[0] != sym {
                            return None;
                        }
                        if let Some(index) = modifier_group
                            && !modifiers[index * group..(index + 1) * group].contains(&code)
                        {
                            return None;
                        }
                        Some(code)
                    })
            {
                return Some(code);
            }
        }
        None
    };
    let mut mod_codes = Vec::with_capacity(chord_modifiers.len());
    for m in chord_modifiers {
        let code =
            match m.as_str() {
                "shift" => find_mod(&[0xffe1, 0xffe2], Some(0)),
                "ctrl" => find_mod(&[0xffe3, 0xffe4], Some(2)),
                "alt" => find_mod(&[0xffe9, 0xffea], Some(3))
                    .or_else(|| find_mod(&[0xffe9, 0xffea], None)),
                "meta" => find_mod(&[0xffeb, 0xffec], Some(6))
                    .or_else(|| find_mod(&[0xffeb, 0xffec], None)),
                _ => None,
            }
            .ok_or_else(fail)?;
        mod_codes.push(code);
    }
    let keysym = key_token_to_keysym(key_token).ok_or_else(fail)?;
    let mut needs_shift = false;
    let key_code = symbols
        .chunks_exact(usize::from(per))
        .enumerate()
        .find_map(|(i, row)| {
            let code = u8::try_from(usize::from(first) + i).ok()?;
            if modifiers.contains(&code) {
                return None;
            }
            if row[0] == keysym {
                Some((code, false))
            } else if row[1] == keysym {
                Some((code, true))
            } else {
                None
            }
        })
        .ok_or_else(fail)?;
    if key_code.1 {
        needs_shift = true;
    }
    if needs_shift && !chord_modifiers.iter().any(|m| m == "shift") {
        let shift = find_mod(&[0xffe1, 0xffe2], Some(0)).ok_or_else(fail)?;
        if !mod_codes.contains(&shift) {
            mod_codes.push(shift);
        }
    }
    Ok(ChordPlan {
        modifiers: mod_codes,
        key: key_code.0,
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
                    modifier: Some(9)
                },
                Stroke {
                    code: 10,
                    modifier: Some(8)
                },
                Stroke {
                    code: 11,
                    modifier: None
                }
            ]
        );
        for text in ["a\n", "💳", "\0"] {
            assert!(plan(8, 2, &map, &modifiers, text, true).is_err());
        }
        assert!(plan(8, 2, &map, &[0; 8], "a", true).is_err());
        assert!(plan(8, 2, &map, &modifiers, &"a".repeat(257), true).is_err());
        assert_eq!(plan(8, 2, &map, &modifiers, "", true).unwrap().len(), 2);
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
            ChordPlan {
                modifiers: vec![9, 8],
                key: 12,
            }
        );
        let zoom_in = plan_chord(8, 2, &map, &modifiers, &["ctrl".into()], "+").unwrap();
        assert_eq!(
            zoom_in,
            ChordPlan {
                modifiers: vec![9, 8],
                key: 14,
            }
        );
        assert!(plan_chord(8, 2, &map, &modifiers, &["ctrl".into()], "unknown").is_err());
        assert!(plan_chord(8, 2, &map, &modifiers, &["bogus".into()], "f").is_err());
    }
}
