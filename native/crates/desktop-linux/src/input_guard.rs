//! Bounded Linux X11 external-input admission guard.
//!
//! Stores only coarse XSync idle-time counters, monotonic sample timestamps,
//! and held key/button counts — never keycodes, text, button identities, or
//! pointer coordinates. Mirrors `desktop-macos/src/input_guard.rs`.
use desktop_core::{DesktopError, InputStamp, Result, err};
#[cfg(target_os = "linux")]
use x11rb::{
    protocol::{
        sync::{self, ConnectionExt as SyncExt},
        xinput::{self, ConnectionExt as XInputExt, DeviceType},
        xproto::ConnectionExt as XProtoExt,
    },
    rust_connection::RustConnection,
};

/// Maximum clock/IPC jitter tolerated between `sampled_at_ms` and XSync
/// `IDLETIME` when no input event has occurred. Any backward jump in idle time
/// (`after < before`) is refused with zero tolerance.
const IDLE_JITTER_TOLERANCE_MS: u64 = 25;

/// Interference reports whether any X11 input counter moved since admission.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Interference {
    /// No input activity was observed since admission.
    None,
    /// Only pointer activity was observed (when the X server exposes
    /// distinct keyboard and pointer idle counters and no buttons/keys are held).
    PointerMotion,
}

fn refused(kinds: &[&'static str]) -> DesktopError {
    let mut seen: Vec<&str> = Vec::new();
    for k in kinds {
        if !seen.contains(k) {
            seen.push(k);
        }
    }
    seen.sort_unstable();
    let mut message =
        String::from("X11 input state changed since admission; automation requires reconciliation");
    if !seen.is_empty() {
        message.push_str(" (");
        message.push_str(&seen.join(", "));
        message.push(')');
    }
    DesktopError::new("external_interaction", message)
}

/// Returns true when `after_idle` indicates an input reset relative to
/// `before_idle` over an elapsed interval `elapsed_ms`.
fn idle_reset(before_idle: u64, after_idle: u64, elapsed_ms: u64) -> bool {
    if after_idle < before_idle {
        return true;
    }
    let expected = before_idle.saturating_add(elapsed_ms);
    after_idle.saturating_add(IDLE_JITTER_TOLERANCE_MS) < expected
}

/// Strict comparison: any X11 input reset or held key/button change is refused.
/// Used before coordinate-addressed physical input (`Click`, `Scroll`, visual
/// actions, and XTest text fallback).
pub(crate) fn compare(expected: &InputStamp, actual: &InputStamp) -> Result<()> {
    let (
        InputStamp::LinuxX11 {
            idle_time_ms: before_idle,
            sampled_at_ms: before_at,
            keyboard_idle_ms: before_kbd,
            pointer_idle_ms: before_ptr,
            active_counts: before_active,
        },
        InputStamp::LinuxX11 {
            idle_time_ms: after_idle,
            sampled_at_ms: after_at,
            keyboard_idle_ms: after_kbd,
            pointer_idle_ms: after_ptr,
            active_counts: after_active,
        },
    ) = (expected, actual)
    else {
        return Err(err(
            "input_guard_mismatch",
            "Incompatible input stamp variant for Linux X11 guard",
        ));
    };

    let elapsed = after_at.saturating_sub(*before_at);
    let mut changed: Vec<&'static str> = Vec::new();

    if after_active[0] != 0 || after_active[0] != before_active[0] {
        changed.push("keyboard");
    }
    if after_active[1] != 0 || after_active[1] != before_active[1] {
        changed.push("pointer_button");
    }
    if let (Some(b), Some(a)) = (*before_kbd, *after_kbd)
        && idle_reset(b, a, elapsed)
    {
        changed.push("keyboard");
    }
    if let (Some(b), Some(a)) = (*before_ptr, *after_ptr)
        && idle_reset(b, a, elapsed)
    {
        changed.push("pointer");
    }
    if idle_reset(*before_idle, *after_idle, elapsed) && changed.is_empty() {
        changed.push("input_activity");
    }

    if !changed.is_empty() {
        return Err(refused(&changed));
    }
    Ok(())
}

/// Semantic comparison used around accessibility observation and element-addressed
/// AT-SPI actions (`Press`, `EditableText`). Refuses keyboard, button, and
/// unclassified input resets; reports isolated pointer-only idle resets as
/// `Interference::PointerMotion` only when distinct per-device idle counters
/// prove keyboard idle did not reset and no buttons/keys are held.
///
/// The pointer's counter does not say what the pointer did: a click or scroll
/// that ended between two samples is reported as motion too. The check of the
/// window and accessibility tree that follows is what catches its effect.
pub(crate) fn classify(expected: &InputStamp, actual: &InputStamp) -> Result<Interference> {
    let (
        InputStamp::LinuxX11 {
            idle_time_ms: before_idle,
            sampled_at_ms: before_at,
            keyboard_idle_ms: before_kbd,
            pointer_idle_ms: before_ptr,
            active_counts: before_active,
        },
        InputStamp::LinuxX11 {
            idle_time_ms: after_idle,
            sampled_at_ms: after_at,
            keyboard_idle_ms: after_kbd,
            pointer_idle_ms: after_ptr,
            active_counts: after_active,
        },
    ) = (expected, actual)
    else {
        return Err(err(
            "input_guard_mismatch",
            "Incompatible input stamp variant for Linux X11 guard",
        ));
    };

    let elapsed = after_at.saturating_sub(*before_at);
    let mut refusing: Vec<&'static str> = Vec::new();
    let mut pointer_only = false;

    if after_active[0] != 0 || after_active[0] != before_active[0] {
        refusing.push("keyboard");
    }
    if after_active[1] != 0 || after_active[1] != before_active[1] {
        refusing.push("pointer_button");
    }
    let kbd_reset =
        matches!((*before_kbd, *after_kbd), (Some(b), Some(a)) if idle_reset(b, a, elapsed));
    let ptr_reset =
        matches!((*before_ptr, *after_ptr), (Some(b), Some(a)) if idle_reset(b, a, elapsed));
    if kbd_reset {
        refusing.push("keyboard");
    }
    if ptr_reset {
        if before_kbd.is_some() && after_kbd.is_some() && !kbd_reset {
            pointer_only = true;
        } else {
            refusing.push("pointer");
        }
    }
    if idle_reset(*before_idle, *after_idle, elapsed) && refusing.is_empty() && !pointer_only {
        refusing.push("input_activity");
    }

    if !refusing.is_empty() {
        return Err(refused(&refusing));
    }
    Ok(if pointer_only {
        Interference::PointerMotion
    } else {
        Interference::None
    })
}

/// Counts the pointer buttons and held modifiers (Shift, Control, Mod1, Mod4) in
/// an X11 pointer mask. CapsLock, NumLock (Mod2), the other modifiers and the
/// keyboard group stay set while nobody touches the keyboard, so they are not
/// input; a key that is held for one of them is still counted in the keymap.
fn held_count(mask: u16) -> u32 {
    const SHIFT_CONTROL_MOD1_MOD4: u16 = 0x004d;
    const BUTTONS_1_TO_5: u16 = 0x1f00;
    (mask & (SHIFT_CONTROL_MOD1_MOD4 | BUTTONS_1_TO_5)).count_ones()
}

#[cfg(target_os = "linux")]
fn int64_to_u64(v: sync::Int64) -> u64 {
    let signed = (i64::from(v.hi) << 32) | i64::from(v.lo);
    signed.max(0) as u64
}

#[cfg(target_os = "linux")]
fn monotonic_ms() -> u64 {
    // Use Linux /proc/uptime or SystemTime-independent monotonic clock via
    // X11-independent coarse monotonic read; fallback to desktop_core::now_ms.
    if let Ok(uptime) = std::fs::read_to_string("/proc/uptime")
        && let Some(secs_str) = uptime.split_whitespace().next()
        && let Ok(secs) = secs_str.parse::<f64>()
        && secs.is_finite()
        && secs >= 0.0
    {
        return (secs * 1000.0) as u64;
    }
    desktop_core::now_ms()
}

/// Discovers XSync `IDLETIME` and optional per-device `DEVICEIDLETIME` counters
/// for the master keyboard and master pointer without retaining any input data.
#[cfg(target_os = "linux")]
pub(crate) struct X11InputGuard {
    idle_counter: sync::Counter,
    keyboard_idle_counter: Option<sync::Counter>,
    pointer_idle_counter: Option<sync::Counter>,
}

#[cfg(target_os = "linux")]
impl X11InputGuard {
    pub(crate) fn new(connection: &RustConnection) -> Result<Self> {
        let native = |e: &dyn std::fmt::Display| err("input_guard_unavailable", e.to_string());
        connection
            .sync_initialize(3, 1)
            .map_err(|e| native(&e))?
            .reply()
            .map_err(|e| native(&e))?;
        let counters = connection
            .sync_list_system_counters()
            .map_err(|e| native(&e))?
            .reply()
            .map_err(|e| native(&e))?
            .counters;

        let mut idle_counter = None;
        let mut device_counters: Vec<(u16, sync::Counter)> = Vec::new();
        for c in counters {
            let name = String::from_utf8_lossy(&c.name);
            if name == "IDLETIME" {
                idle_counter = Some(c.counter);
            } else if let Some(rest) = name.strip_prefix("DEVICEIDLETIME ")
                && let Ok(dev_id) = rest.trim().parse::<u16>()
            {
                device_counters.push((dev_id, c.counter));
            }
        }

        let idle_counter = idle_counter.ok_or_else(|| {
            err(
                "input_guard_unavailable",
                "X11 XSync IDLETIME counter is unavailable",
            )
        })?;

        let (mut keyboard_idle_counter, mut pointer_idle_counter) = (None, None);
        if !device_counters.is_empty()
            && connection
                .xinput_xi_query_version(2, 0)
                .ok()
                .and_then(|c| c.reply().ok())
                .is_some()
            && let Ok(cookie) = connection.xinput_xi_query_device(xinput::Device::ALL_MASTER)
            && let Ok(reply) = cookie.reply()
        {
            for info in reply.infos {
                if let Some(&(_, counter)) =
                    device_counters.iter().find(|(id, _)| *id == info.deviceid)
                {
                    match info.type_ {
                        DeviceType::MASTER_KEYBOARD if keyboard_idle_counter.is_none() => {
                            keyboard_idle_counter = Some(counter);
                        }
                        DeviceType::MASTER_POINTER if pointer_idle_counter.is_none() => {
                            pointer_idle_counter = Some(counter);
                        }
                        _ => {}
                    }
                }
            }
        }

        Ok(Self {
            idle_counter,
            keyboard_idle_counter,
            pointer_idle_counter,
        })
    }

    pub(crate) fn has_device_counters(&self) -> bool {
        self.keyboard_idle_counter.is_some() && self.pointer_idle_counter.is_some()
    }

    pub(crate) fn snapshot(&self, connection: &RustConnection, root: u32) -> Result<InputStamp> {
        let native = |e: &dyn std::fmt::Display| err("input_guard_unavailable", e.to_string());
        let sampled_at_ms = monotonic_ms();
        let idle = connection
            .sync_query_counter(self.idle_counter)
            .map_err(|e| native(&e))?
            .reply()
            .map_err(|e| native(&e))?;
        let keyboard_idle_ms = match self.keyboard_idle_counter {
            Some(c) => Some(int64_to_u64(
                connection
                    .sync_query_counter(c)
                    .map_err(|e| native(&e))?
                    .reply()
                    .map_err(|e| native(&e))?
                    .counter_value,
            )),
            None => None,
        };
        let pointer_idle_ms = match self.pointer_idle_counter {
            Some(c) => Some(int64_to_u64(
                connection
                    .sync_query_counter(c)
                    .map_err(|e| native(&e))?
                    .reply()
                    .map_err(|e| native(&e))?
                    .counter_value,
            )),
            None => None,
        };

        // Count only how many keys/buttons are currently held; never store
        // keycodes, button identities, or pointer coordinates.
        let keymap = connection
            .query_keymap()
            .map_err(|e| native(&e))?
            .reply()
            .map_err(|e| native(&e))?;
        let held_keys: u32 = keymap.keys.iter().map(|b| b.count_ones()).sum();

        let pointer = connection
            .query_pointer(root)
            .map_err(|e| native(&e))?
            .reply()
            .map_err(|e| native(&e))?;

        Ok(InputStamp::LinuxX11 {
            idle_time_ms: int64_to_u64(idle.counter_value),
            sampled_at_ms,
            keyboard_idle_ms,
            pointer_idle_ms,
            active_counts: [held_keys, held_count(pointer.mask.into())],
        })
    }

    pub(crate) fn check(
        &self,
        connection: &RustConnection,
        root: u32,
        expected: &InputStamp,
    ) -> Result<()> {
        let actual = self.snapshot(connection, root)?;
        compare(expected, &actual)
    }

    pub(crate) fn check_semantic(
        &self,
        connection: &RustConnection,
        root: u32,
        expected: &InputStamp,
    ) -> Result<Interference> {
        let actual = self.snapshot(connection, root)?;
        classify(expected, &actual)
    }
}

#[cfg(test)]
mod tests {
    use super::{Interference, classify, compare, held_count};
    use desktop_core::{Delivery, InputStamp};

    fn stamp(
        idle_time_ms: u64,
        sampled_at_ms: u64,
        keyboard_idle_ms: Option<u64>,
        pointer_idle_ms: Option<u64>,
        active_counts: [u32; 2],
    ) -> InputStamp {
        InputStamp::LinuxX11 {
            idle_time_ms,
            sampled_at_ms,
            keyboard_idle_ms,
            pointer_idle_ms,
            active_counts,
        }
    }

    #[test]
    fn unchanged_idle_progression_passes_compare_and_classify() {
        let before = stamp(1_000, 10_000, Some(1_000), Some(1_200), [0, 0]);
        let after = stamp(1_200, 10_200, Some(1_200), Some(1_400), [0, 0]);
        compare(&before, &after).unwrap();
        assert_eq!(classify(&before, &after).unwrap(), Interference::None);
    }

    #[test]
    fn idle_reset_is_refused_as_external_interaction_not_sent_without_leaking_values() {
        let before = stamp(5_432, 20_000, Some(5_432), Some(5_432), [0, 0]);
        let after = stamp(12, 20_200, Some(12), Some(5_632), [0, 0]);
        let err = compare(&before, &after).unwrap_err();
        assert_eq!(err.code, "external_interaction");
        assert_eq!(err.delivery, Delivery::NotSent);
        assert!(err.message.contains("keyboard"), "{}", err.message);
        assert!(!err.message.contains("5432"), "{}", err.message);
        assert!(!err.message.contains("20000"), "{}", err.message);
    }

    #[test]
    fn held_keys_and_buttons_are_refused_with_coarse_categories() {
        let before = stamp(1_000, 10_000, None, None, [0, 0]);
        let kbd = stamp(1_050, 10_050, None, None, [1, 0]);
        let err = classify(&before, &kbd).unwrap_err();
        assert_eq!(err.code, "external_interaction");
        assert_eq!(err.delivery, Delivery::NotSent);
        assert!(err.message.contains("keyboard"), "{}", err.message);

        let btn = stamp(1_050, 10_050, None, None, [0, 2]);
        let err = classify(&before, &btn).unwrap_err();
        assert_eq!(err.code, "external_interaction");
        assert!(err.message.contains("pointer_button"), "{}", err.message);
    }

    #[test]
    fn locks_and_keyboard_group_are_not_held_input() {
        // CapsLock, NumLock, Mod3, Mod5, XKB group 2.
        for mask in [0x0002, 0x0010, 0x0020, 0x0080, 0x2000, 0x20b2] {
            assert_eq!(held_count(mask), 0, "mask {mask:#06x}");
        }
        // Shift, Control, Mod1, Mod4, Button1, Button5; then with both locks on.
        for mask in [0x0001, 0x0004, 0x0008, 0x0040, 0x0100, 0x1000] {
            assert_eq!(held_count(mask), 1, "mask {mask:#06x}");
            assert_eq!(held_count(mask | 0x0012), 1, "mask {mask:#06x} with locks");
        }
    }

    #[test]
    fn isolated_pointer_reset_is_tolerated_only_in_semantic_classify() {
        let before = stamp(1_000, 10_000, Some(1_000), Some(1_000), [0, 0]);
        let moved = stamp(5, 10_150, Some(1_150), Some(5), [0, 0]);
        assert_eq!(
            classify(&before, &moved).unwrap(),
            Interference::PointerMotion
        );
        let strict = compare(&before, &moved).unwrap_err();
        assert_eq!(strict.code, "external_interaction");
        assert!(strict.message.contains("pointer"), "{}", strict.message);
    }

    #[test]
    fn incompatible_input_stamp_variant_is_refused() {
        let mac = InputStamp::MacosHid { counters: [0; 15] };
        let linux = stamp(100, 1_000, None, None, [0, 0]);
        assert_eq!(
            compare(&mac, &linux).unwrap_err().code,
            "input_guard_mismatch"
        );
        assert_eq!(
            classify(&linux, &mac).unwrap_err().code,
            "input_guard_mismatch"
        );
    }

    /// The live tests press keys on one display, so they take turns.
    #[cfg(target_os = "linux")]
    static LIVE_DISPLAY: std::sync::Mutex<()> = std::sync::Mutex::new(());

    #[cfg(target_os = "linux")]
    #[test]
    fn live_x11_lock_left_on_is_not_refused() {
        use x11rb::connection::Connection;
        use x11rb::protocol::xproto::{
            ConnectionExt as XProtoExt, KEY_PRESS_EVENT, KEY_RELEASE_EVENT, KeyButMask,
        };
        use x11rb::protocol::xtest::ConnectionExt as XTestExt;

        if std::env::var_os("DISPLAY").is_none() {
            return;
        }
        let _turn = LIVE_DISPLAY.lock().unwrap_or_else(|e| e.into_inner());
        let Ok((conn, screen_num)) = x11rb::rust_connection::RustConnection::connect(None) else {
            return;
        };
        let root = conn.setup().roots[screen_num].root;
        let guard = super::X11InputGuard::new(&conn).expect("initialize X11InputGuard");
        let mask = || u16::from(conn.query_pointer(root).unwrap().reply().unwrap().mask);
        let map = conn.get_modifier_mapping().unwrap().reply().unwrap();
        let per_modifier = map.keycodes.len() / 8;
        // Rows of the modifier map: CapsLock is the second, NumLock the fifth.
        for (row, bit) in [(1, KeyButMask::LOCK), (4, KeyButMask::MOD2)] {
            let codes = &map.keycodes[row * per_modifier..(row + 1) * per_modifier];
            let Some(&code) = codes.iter().find(|c| **c != 0) else {
                continue;
            };
            let tap = || {
                for event in [KEY_PRESS_EVENT, KEY_RELEASE_EVENT] {
                    conn.xtest_fake_input(event, code, 0, root, 0, 0, 0)
                        .unwrap()
                        .check()
                        .unwrap();
                }
            };
            let was_on = mask() & u16::from(bit) != 0;
            if !was_on {
                tap();
            }
            let on = mask() & u16::from(bit) != 0;
            std::thread::sleep(std::time::Duration::from_millis(40));
            let before = guard.snapshot(&conn, root).unwrap();
            std::thread::sleep(std::time::Duration::from_millis(40));
            let semantic = guard.check_semantic(&conn, root, &before);
            let strict = guard.check(&conn, root, &before);
            if !was_on {
                tap();
            }
            assert!(on, "tapping keycode {code} did not turn {bit:?} on");
            assert_eq!(semantic.unwrap(), Interference::None, "{bit:?}");
            strict.unwrap();
        }
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn live_x11_injected_key_triggers_external_interaction_refusal() {
        use x11rb::connection::Connection;
        use x11rb::protocol::xproto::{KEY_PRESS_EVENT, KEY_RELEASE_EVENT};
        use x11rb::protocol::xtest::ConnectionExt as XTestExt;

        if std::env::var_os("DISPLAY").is_none() {
            return;
        }
        let _turn = LIVE_DISPLAY.lock().unwrap_or_else(|e| e.into_inner());
        let (conn, screen_num) = match x11rb::rust_connection::RustConnection::connect(None) {
            Ok(pair) => pair,
            Err(_) => return,
        };
        let root = conn.setup().roots[screen_num].root;
        let guard = super::X11InputGuard::new(&conn).expect("initialize X11InputGuard");

        // Let idle time advance slightly above the jitter slack before taking baseline.
        std::thread::sleep(std::time::Duration::from_millis(40));
        let before = guard.snapshot(&conn, root).expect("baseline snapshot");
        std::thread::sleep(std::time::Duration::from_millis(40));
        // Unchanged idle progression must pass.
        guard
            .check(&conn, root, &before)
            .expect("idle progression should pass");

        // Inject a synthetic Shift key press + release via XTest to reset XSync IDLETIME.
        let keycode = conn.setup().min_keycode;
        conn.xtest_fake_input(KEY_PRESS_EVENT, keycode, 0, root, 0, 0, 0)
            .expect("xtest key press")
            .check()
            .expect("xtest key press check");
        conn.xtest_fake_input(KEY_RELEASE_EVENT, keycode, 0, root, 0, 0, 0)
            .expect("xtest key release")
            .check()
            .expect("xtest key release check");
        conn.flush().expect("flush");

        let err = guard
            .check(&conn, root, &before)
            .expect_err("injected input must be refused");
        assert_eq!(err.code, "external_interaction");
        assert_eq!(err.delivery, Delivery::NotSent);
    }
}
