//! Platform-neutral bounded post-action accessibility readback.
//!
//! After an action is dispatched, the native worker polls OS accessibility
//! state within a bounded window ([`READBACK_WINDOW_MS`], 800 ms) without
//! capturing a full screenshot. Raw values for OS-secure password fields or
//! `PrivacyPolicy`-sensitive actions (`action.sensitive == true`) are never
//! read or returned across the IPC boundary.
use crate::{Action, ActionKind, Node, Result, is_false, state_difference, state_fingerprint};
use serde::{Deserialize, Serialize};

/// Bounded window for post-action accessibility readback (matches Freefall's
/// 800 ms post-action readback window).
pub const READBACK_WINDOW_MS: u64 = 800;

/// Poll interval inside the bounded post-action readback window.
pub const READBACK_POLL_INTERVAL_MS: u64 = 50;

/// Structured post-action accessibility readback summary attached to a
/// [`crate::Receipt`].
#[derive(Debug, Clone, Serialize, Deserialize, Default, PartialEq, Eq)]
pub struct ActionReadback {
    pub observed: bool,
    pub changed: bool,
    #[serde(default, skip_serializing_if = "is_zero_u64")]
    pub waited_ms: u64,
    #[serde(default, skip_serializing_if = "is_false")]
    pub target_present: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub target_role: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub target_name: String,
    /// Post-action value of the target node. Strictly `None` whenever
    /// `target_secure` is true or `action.sensitive` is true.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target_value: Option<String>,
    /// Pre-action value of the target node. Strictly `None` whenever
    /// `target_secure` is true or `action.sensitive` is true.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub previous_value: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub toggle_state: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub previous_toggle_state: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub focused: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub target_secure: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value_skipped_reason: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub active_menu_layer: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub window_title: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub state_diff: String,
}

fn is_zero_u64(v: &u64) -> bool {
    *v == 0
}

/// Reports whether `nodes` indicates an open popup/dropdown menu layer.
///
/// A static window menu bar alone is not treated as an open menu layer unless a
/// popup menu or visible/focused menu item layer is present.
pub fn has_active_menu_layer(nodes: &[Node]) -> bool {
    nodes.iter().any(|n| match n.role.as_str() {
        "popup_menu" => true,
        "menu" => {
            n.focused
                || nodes.iter().any(|child| {
                    child.parent.as_deref() == Some(n.id.as_str()) && child.role == "menu_item"
                })
        }
        "menu_item" => n.focused || n.bounds.is_some_and(crate::Bounds::valid),
        _ => false,
    })
}

/// Finds the post-action target node in `after_nodes`, matching first by exact
/// [`crate::NodeHandle`] and falling back to unique `(role, name, identifier)` match if
/// siblings shifted during the action.
fn find_target<'a>(before: &Node, after_nodes: &'a [Node]) -> Option<&'a Node> {
    if let Some(exact) = after_nodes
        .iter()
        .find(|n| n.handle == before.handle && n.role == before.role)
    {
        return Some(exact);
    }
    let mut matches = after_nodes.iter().filter(|n| {
        n.role == before.role && n.name == before.name && n.identifier == before.identifier
    });
    let first = matches.next()?;
    if matches.next().is_some() {
        return None;
    }
    Some(first)
}

/// Evaluates a single post-action accessibility snapshot against the pre-action
/// nodes and target. Never populates `target_value` or `previous_value` when
/// the target is OS-secure or the action is marked `sensitive`.
pub fn evaluate_readback_snapshot(
    before_nodes: &[Node],
    after_nodes: &[Node],
    before_target: Option<&Node>,
    action: &Action,
    window_title: String,
    waited_ms: u64,
) -> ActionReadback {
    let after_target = before_target.and_then(|t| find_target(t, after_nodes));
    let os_secure =
        before_target.is_some_and(|n| n.secure) || after_target.is_some_and(|n| n.secure);
    let target_secure = os_secure || action.sensitive;
    let value_skipped_reason = if os_secure {
        Some("secure_field".into())
    } else if action.sensitive {
        Some("privacy_policy".into())
    } else {
        None
    };

    let target_value = if target_secure {
        None
    } else {
        after_target.and_then(|n| n.value.clone())
    };
    let previous_value = if target_secure {
        None
    } else {
        before_target.and_then(|n| n.value.clone())
    };

    let toggle_state = after_target.and_then(|n| n.toggle_state.clone());
    let previous_toggle_state = before_target.and_then(|n| n.toggle_state.clone());
    let focused = after_target.is_some_and(|n| n.focused);
    let active_menu_layer = has_active_menu_layer(after_nodes);

    let fp_changed = match (
        state_fingerprint(before_nodes),
        state_fingerprint(after_nodes),
    ) {
        (Ok(a), Ok(b)) => a != b,
        _ => true,
    };
    let before_menu = has_active_menu_layer(before_nodes);
    let target_disappeared = before_target.is_some() && after_target.is_none();
    let toggle_changed = toggle_state != previous_toggle_state;
    let value_changed = !target_secure && target_value != previous_value;
    let focus_changed = before_target.is_some_and(|b| b.focused != focused);

    let expected_met = match action.kind {
        ActionKind::SetValue => {
            if target_secure {
                fp_changed || focused || after_target.is_some()
            } else if let Some(expected) = action.text.as_deref() {
                target_value.as_deref() == Some(expected) || value_changed
            } else {
                value_changed || fp_changed
            }
        }
        ActionKind::TypeText => {
            if target_secure {
                fp_changed || focused || after_target.is_some()
            } else if let Some(expected) = action.text.as_deref() {
                target_value
                    .as_deref()
                    .is_some_and(|v| v.contains(expected))
                    || value_changed
            } else {
                value_changed || fp_changed
            }
        }
        ActionKind::Press | ActionKind::Click | ActionKind::KeyChord => {
            toggle_changed
                || value_changed
                || target_disappeared
                || active_menu_layer != before_menu
                || focus_changed
                || fp_changed
        }
        ActionKind::Scroll => fp_changed || value_changed,
    };

    let changed = fp_changed
        || value_changed
        || toggle_changed
        || target_disappeared
        || active_menu_layer != before_menu
        || focus_changed
        || (expected_met
            && matches!(action.kind, ActionKind::SetValue | ActionKind::TypeText)
            && !target_secure
            && action
                .text
                .as_deref()
                .is_some_and(|e| target_value.as_deref() == Some(e)));

    let state_diff = if fp_changed {
        state_difference(before_nodes, after_nodes)
    } else {
        String::new()
    };

    ActionReadback {
        observed: true,
        changed,
        waited_ms,
        target_present: after_target.is_some(),
        target_role: after_target
            .or(before_target)
            .map(|n| n.role.clone())
            .unwrap_or_default(),
        target_name: after_target
            .or(before_target)
            .map(|n| n.name.clone())
            .unwrap_or_default(),
        target_value,
        previous_value,
        toggle_state,
        previous_toggle_state,
        focused,
        target_secure,
        value_skipped_reason,
        active_menu_layer,
        window_title,
        state_diff,
    }
}

/// Platform primitive for synchronous post-action accessibility polling.
pub trait ReadbackSource {
    fn window_title(&mut self) -> Result<String>;
    fn tree(&mut self) -> Result<Vec<Node>>;
    fn now_ms(&self) -> u64;
    fn pause_ms(&mut self, ms: u64);
}

/// Polls `src` within `window_ms` (default [`READBACK_WINDOW_MS`]) until an
/// observable accessibility change lands, returning the final [`ActionReadback`].
/// The clock is read again after every walk, because a walk is the slow part: once
/// the window has passed no further walk starts, so the poll takes at most the
/// window plus one walk. Never fails a delivered action: if the tree cannot be read (for example, the
/// window closed during dismissal), returns `observed: false`.
pub fn poll_action_readback<S: ReadbackSource>(
    src: &mut S,
    before_nodes: &[Node],
    before_target: Option<&Node>,
    action: &Action,
    window_ms: u64,
    interval_ms: u64,
) -> ActionReadback {
    let started = src.now_ms();
    let step = interval_ms.max(1);
    let mut last: Option<ActionReadback> = None;
    loop {
        let walked = src.tree();
        let elapsed = src.now_ms().saturating_sub(started);
        if let Ok(nodes) = walked {
            let title = src.window_title().unwrap_or_default();
            let snapshot = evaluate_readback_snapshot(
                before_nodes,
                &nodes,
                before_target,
                action,
                title,
                elapsed,
            );
            if snapshot.changed {
                return snapshot;
            }
            last = Some(snapshot);
        }
        if elapsed >= window_ms {
            break;
        }
        let remaining = window_ms.saturating_sub(elapsed);
        src.pause_ms(step.min(remaining));
    }
    last.unwrap_or_else(|| ActionReadback {
        observed: false,
        changed: false,
        waited_ms: src.now_ms().saturating_sub(started),
        target_secure: action.sensitive || before_target.is_some_and(|n| n.secure),
        ..ActionReadback::default()
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Bounds, Effect};
    use std::collections::VecDeque;

    fn text_node(name: &str, value: Option<&str>, secure: bool) -> Node {
        Node {
            id: "n1".into(),
            role: "text_field".into(),
            name: name.into(),
            value: value.map(str::to_owned),
            identifier: Some("field.id".into()),
            parent: None,
            bounds: Some(Bounds {
                x: 10.0,
                y: 10.0,
                width: 120.0,
                height: 24.0,
            }),
            enabled: true,
            editable: true,
            actions: vec!["set_value".into()],
            handle: crate::NodeHandle::os_path(vec![0, 1]),
            toggle_state: None,
            focused: true,
            secure,
        }
    }

    fn toggle_node(name: &str, state: &str) -> Node {
        Node {
            id: "n2".into(),
            role: "checkbox".into(),
            name: name.into(),
            value: None,
            identifier: Some("toggle.id".into()),
            parent: None,
            bounds: Some(Bounds {
                x: 10.0,
                y: 40.0,
                width: 24.0,
                height: 24.0,
            }),
            enabled: true,
            editable: false,
            actions: vec!["press".into()],
            handle: crate::NodeHandle::os_path(vec![0, 2]),
            toggle_state: Some(state.into()),
            focused: false,
            secure: false,
        }
    }

    fn make_action(kind: ActionKind, text: Option<&str>, sensitive: bool) -> Action {
        Action {
            action_id: "a1".into(),
            observation_id: "o1".into(),
            target_id: "n1".into(),
            kind,
            text: text.map(str::to_owned),
            x: None,
            y: None,
            scroll_y: None,
            modifiers: None,
            key: None,
            effect: Effect::Read,
            approval_id: None,
            recovery_scope: None,
            sensitive,
        }
    }

    struct FakeReadback {
        snapshots: VecDeque<Vec<Node>>,
        last: Option<Vec<Node>>,
        title: String,
        clock: u64,
        polls: usize,
        walk_ms: u64,
    }

    impl ReadbackSource for FakeReadback {
        fn window_title(&mut self) -> Result<String> {
            Ok(self.title.clone())
        }
        fn tree(&mut self) -> Result<Vec<Node>> {
            self.polls += 1;
            self.clock += self.walk_ms;
            if let Some(next) = self.snapshots.pop_front() {
                self.last = Some(next);
            }
            Ok(self.last.clone().unwrap_or_default())
        }
        fn now_ms(&self) -> u64 {
            self.clock
        }
        fn pause_ms(&mut self, ms: u64) {
            self.clock += ms;
        }
    }

    #[test]
    fn set_value_readback_returns_early_when_value_lands() {
        let before = vec![text_node("Member ID", Some(""), false)];
        let after = vec![text_node("Member ID", Some("M-1001"), false)];
        let mut src = FakeReadback {
            snapshots: VecDeque::from([before.clone(), after]),
            last: None,
            title: "Bank".into(),
            clock: 1_000,
            polls: 0,
            walk_ms: 0,
        };
        let action = make_action(ActionKind::SetValue, Some("M-1001"), false);
        let rb = poll_action_readback(
            &mut src,
            &before,
            Some(&before[0]),
            &action,
            READBACK_WINDOW_MS,
            READBACK_POLL_INTERVAL_MS,
        );
        assert!(rb.observed);
        assert!(rb.changed);
        assert_eq!(rb.waited_ms, READBACK_POLL_INTERVAL_MS);
        assert_eq!(rb.target_value.as_deref(), Some("M-1001"));
        assert_eq!(rb.previous_value.as_deref(), Some(""));
        assert!(!rb.target_secure);
        assert_eq!(rb.value_skipped_reason, None);
        assert_eq!(src.polls, 2);
    }

    #[test]
    fn secure_field_never_returns_raw_value() {
        let before = vec![text_node("Password", Some("old-secret"), true)];
        let after = vec![text_node("Password", Some("new-secret"), true)];
        let action = make_action(ActionKind::SetValue, Some("new-secret"), false);
        let rb = evaluate_readback_snapshot(
            &before,
            &after,
            Some(&before[0]),
            &action,
            "Login".into(),
            50,
        );
        assert!(rb.observed);
        assert!(rb.target_secure);
        assert_eq!(rb.value_skipped_reason.as_deref(), Some("secure_field"));
        assert_eq!(rb.target_value, None);
        assert_eq!(rb.previous_value, None);
    }

    #[test]
    fn privacy_policy_sensitive_action_never_returns_raw_value() {
        let before = vec![text_node("SSN", Some("000"), false)];
        let after = vec![text_node("SSN", Some("123-45-6789"), false)];
        let action = make_action(ActionKind::SetValue, Some("123-45-6789"), true);
        let rb = evaluate_readback_snapshot(
            &before,
            &after,
            Some(&before[0]),
            &action,
            "Profile".into(),
            20,
        );
        assert!(rb.target_secure);
        assert_eq!(rb.value_skipped_reason.as_deref(), Some("privacy_policy"));
        assert_eq!(rb.target_value, None);
        assert_eq!(rb.previous_value, None);
    }

    #[test]
    fn toggle_flip_and_menu_layer_are_detected() {
        let before = vec![toggle_node("Dark Mode", "off")];
        let mut menu_node = toggle_node("Dark Mode", "on");
        menu_node.focused = true;
        let popup = Node {
            id: "m1".into(),
            role: "popup_menu".into(),
            name: "File".into(),
            value: None,
            identifier: None,
            parent: None,
            bounds: Some(Bounds {
                x: 0.0,
                y: 0.0,
                width: 100.0,
                height: 80.0,
            }),
            enabled: true,
            editable: false,
            actions: vec![],
            handle: crate::NodeHandle::os_path(vec![1]),
            toggle_state: None,
            focused: true,
            secure: false,
        };
        let after = vec![menu_node, popup];
        let action = make_action(ActionKind::Press, None, false);
        let rb = evaluate_readback_snapshot(
            &before,
            &after,
            Some(&before[0]),
            &action,
            "Settings".into(),
            30,
        );
        assert!(rb.changed);
        assert_eq!(rb.previous_toggle_state.as_deref(), Some("off"));
        assert_eq!(rb.toggle_state.as_deref(), Some("on"));
        assert!(rb.focused);
        assert!(rb.active_menu_layer);
    }

    #[test]
    fn unchanged_action_stops_at_bounded_window() {
        let before = vec![toggle_node("Apply", "off")];
        let mut src = FakeReadback {
            snapshots: VecDeque::from([before.clone()]),
            last: None,
            title: "Settings".into(),
            clock: 500,
            polls: 0,
            walk_ms: 0,
        };
        let action = make_action(ActionKind::Press, None, false);
        let rb = poll_action_readback(
            &mut src,
            &before,
            Some(&before[0]),
            &action,
            READBACK_WINDOW_MS,
            READBACK_POLL_INTERVAL_MS,
        );
        assert!(rb.observed);
        assert!(!rb.changed);
        assert_eq!(rb.waited_ms, READBACK_WINDOW_MS);
        assert!(!rb.active_menu_layer);
    }

    #[test]
    fn a_walk_that_outlasts_the_window_is_the_last_one() {
        let before = vec![toggle_node("Apply", "off")];
        let mut src = FakeReadback {
            snapshots: VecDeque::from([before.clone()]),
            last: None,
            title: "Settings".into(),
            clock: 500,
            polls: 0,
            walk_ms: 5_000,
        };
        let rb = poll_action_readback(
            &mut src,
            &before,
            Some(&before[0]),
            &make_action(ActionKind::Press, None, false),
            READBACK_WINDOW_MS,
            READBACK_POLL_INTERVAL_MS,
        );
        assert_eq!(src.polls, 1);
        assert!(rb.observed);
        assert_eq!(rb.waited_ms, 5_000);
    }
}
