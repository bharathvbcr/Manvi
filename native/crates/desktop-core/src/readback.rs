//! What the accessibility tree shows after an action.
//!
//! The helper reads the tree again for at most [`READBACK_WINDOW_MS`], without an
//! image, and adds an [`ActionReadback`] to the receipt. The values of password
//! fields and of actions marked `sensitive` do not leave the helper.
use crate::{
    Action, ActionKind, CaptureSource, Delivery, Node, Receipt, ResolvedTarget, Window, err,
    is_false, is_password_node, state_difference, state_fingerprint,
};
use serde::{Deserialize, Serialize};

/// How long the tree is read after an action.
pub const READBACK_WINDOW_MS: u64 = 800;

/// Poll interval inside the bounded post-action readback window.
pub const READBACK_POLL_INTERVAL_MS: u64 = 50;

/// An operation that has already taken longer is not read back: walks of that
/// window are slow, and a helper stopped in the middle of one would turn an
/// action that was sent into an unknown outcome.
pub const READBACK_MAX_SPENT_MS: u64 = 4_000;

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

/// Whether `nodes` show an open menu: a menu or popup menu that has a place on
/// screen. A menu bar is not one, nor is a menu listed while it is closed.
pub fn has_active_menu_layer(nodes: &[Node]) -> bool {
    nodes.iter().any(|n| {
        matches!(n.role.as_str(), "popup_menu" | "menu")
            && n.bounds.is_some_and(crate::Bounds::valid)
    })
}

/// The target after the action: the node with the same handle and role or, if
/// siblings shifted, the only one with the same role, name and identifier.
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
    matches.next().is_none().then_some(first)
}

/// Whether the target itself shows what the action asked for: the text of a
/// `set_value` or `type_text`, the flipped state of a pressed or clicked toggle.
/// Nothing else can be confirmed from the tree alone.
fn confirmed(before: Option<&Node>, after: Option<&Node>, action: &Action) -> bool {
    let (Some(before), Some(after)) = (before, after) else {
        return false;
    };
    let text = || Some((after.value.as_deref()?, action.text.as_deref()?));
    match action.kind {
        ActionKind::SetValue => text().is_some_and(|(value, wanted)| value == wanted),
        ActionKind::TypeText => {
            before.value != after.value && text().is_some_and(|(v, typed)| v.contains(typed))
        }
        ActionKind::Press | ActionKind::Click => {
            after.toggle_state.is_some() && before.toggle_state != after.toggle_state
        }
        _ => false,
    }
}

/// Compares one accessibility walk with the nodes before the action. The values
/// of a password field or of a `sensitive` action are left out.
fn evaluate(
    before_nodes: &[Node],
    after_nodes: &[Node],
    before: Option<&Node>,
    action: &Action,
    window_title: String,
    waited_ms: u64,
) -> (ActionReadback, bool) {
    let after = before.and_then(|t| find_target(t, after_nodes));
    let password = before.is_some_and(is_password_node) || after.is_some_and(is_password_node);
    let value_skipped_reason = if password {
        Some("secure_field".to_string())
    } else if action.sensitive {
        Some("privacy_policy".to_string())
    } else {
        None
    };
    let shown = |node: Option<&Node>| {
        node.filter(|_| value_skipped_reason.is_none())
            .and_then(|n| n.value.clone())
    };
    let changed = match (
        state_fingerprint(before_nodes),
        state_fingerprint(after_nodes),
    ) {
        (Ok(a), Ok(b)) => a != b,
        _ => true,
    };
    let known = after.or(before);
    let readback = ActionReadback {
        observed: true,
        changed,
        waited_ms,
        target_present: after.is_some(),
        target_role: known.map(|n| n.role.clone()).unwrap_or_default(),
        target_name: known.map(|n| n.name.clone()).unwrap_or_default(),
        target_value: shown(after),
        previous_value: shown(before),
        toggle_state: after.and_then(|n| n.toggle_state.clone()),
        previous_toggle_state: before.and_then(|n| n.toggle_state.clone()),
        focused: after.is_some_and(|n| n.focused),
        target_secure: value_skipped_reason.is_some(),
        value_skipped_reason,
        active_menu_layer: has_active_menu_layer(after_nodes),
        window_title,
        state_diff: if changed {
            state_difference(before_nodes, after_nodes)
        } else {
            String::new()
        },
    };
    (readback, confirmed(before, after, action))
}

/// Reads the window again after a delivered action and adds what it shows to the
/// receipt: until the target shows the requested result, or a change has held
/// still for one interval, or [`READBACK_WINDOW_MS`] is over. `before_nodes` are
/// the nodes the action was checked against. It never fails: the input was sent,
/// and a window that closed or cannot be read gives `observed: false`.
/// `spent_ms` is how long the operation has taken so far.
pub fn read_back<S: CaptureSource>(
    src: &mut S,
    window: &Window,
    before_nodes: &[Node],
    target: &ResolvedTarget,
    action: &Action,
    spent_ms: u64,
    receipt: &mut Receipt,
) {
    if receipt.delivery != Delivery::Sent {
        return;
    }
    let before = match target {
        ResolvedTarget::Semantic { node } => before_nodes
            .iter()
            .find(|n| n.handle == node.handle)
            .or(Some(node)),
        _ => None,
    };
    let started = src.now_ms();
    let mut last: Option<ActionReadback> = None;
    let mut held: Option<String> = None;
    let mut elapsed = 0;
    loop {
        if spent_ms > READBACK_MAX_SPENT_MS {
            break;
        }
        let read = src.window().and_then(|w| {
            if w.process_identity != window.process_identity {
                return Err(err(
                    "process_changed",
                    "Application process identity changed",
                ));
            }
            src.tree(&w).map(|t| (w.title, t.nodes))
        });
        elapsed = src.now_ms().saturating_sub(started);
        if let Ok((title, nodes)) = read {
            let (seen, confirmed) = evaluate(before_nodes, &nodes, before, action, title, elapsed);
            let state = state_fingerprint(&nodes).ok();
            let still = seen.changed && state.is_some() && state == held;
            held = state;
            last = Some(seen);
            receipt.verified = confirmed;
            if confirmed || still {
                break;
            }
        }
        if elapsed >= READBACK_WINDOW_MS {
            break;
        }
        src.pause_ms(READBACK_POLL_INTERVAL_MS.min(READBACK_WINDOW_MS - elapsed));
    }
    receipt.readback = Some(last.unwrap_or_else(|| ActionReadback {
        waited_ms: elapsed,
        target_secure: action.sensitive || before.is_some_and(is_password_node),
        ..ActionReadback::default()
    }));
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Bounds, NodeHandle, Result, Screenshot, TreeRead};
    use std::collections::VecDeque;

    fn text_node(value: &str) -> Node {
        Node {
            id: "n1".into(),
            role: "text_field".into(),
            name: "Member ID".into(),
            value: Some(value.into()),
            identifier: Some("field.id".into()),
            enabled: true,
            editable: true,
            handle: NodeHandle::os_path(vec![0, 1]),
            focused: true,
            ..Node::default()
        }
    }

    fn toggle_node(state: &str) -> Node {
        Node {
            id: "n2".into(),
            role: "checkbox".into(),
            name: "Dark Mode".into(),
            enabled: true,
            handle: NodeHandle::os_path(vec![0, 2]),
            toggle_state: Some(state.into()),
            ..Node::default()
        }
    }

    fn action(kind: ActionKind, text: Option<&str>) -> Action {
        serde_json::from_value(serde_json::json!({
            "action_id": "a1", "observation_id": "o1", "target_id": "n1",
            "kind": kind, "text": text, "effect": "read",
        }))
        .unwrap()
    }

    struct Fake {
        reads: VecDeque<Result<Vec<Node>>>,
        clock: u64,
        /// How long one walk of the tree takes.
        walk_ms: u64,
        walks: usize,
        identity: &'static str,
    }

    fn window(identity: &str) -> Window {
        Window {
            pid: 1,
            window_id: 2,
            title: "Bank".into(),
            process_identity: identity.into(),
            bounds: Bounds {
                x: 0.0,
                y: 0.0,
                width: 100.0,
                height: 100.0,
            },
            foreground: true,
            scale: 1.0,
        }
    }

    impl CaptureSource for Fake {
        fn window(&mut self) -> Result<Window> {
            Ok(window(self.identity))
        }
        fn tree(&mut self, _: &Window) -> Result<TreeRead> {
            self.walks += 1;
            self.clock += self.walk_ms;
            let nodes = if self.reads.len() > 1 {
                self.reads.pop_front().unwrap()
            } else {
                self.reads[0].clone()
            }?;
            Ok(TreeRead {
                nodes,
                complete: true,
                foreground: true,
            })
        }
        fn image(&mut self, _: &Window) -> Result<(Window, Screenshot)> {
            panic!("a readback takes no image")
        }
        fn now_ms(&self) -> u64 {
            self.clock
        }
        fn pause_ms(&mut self, ms: u64) {
            self.clock += ms;
        }
    }

    fn run(before: &Node, reads: Vec<Result<Vec<Node>>>, action: &Action) -> (Receipt, usize) {
        let mut src = Fake {
            reads: reads.into(),
            clock: 1_000,
            walk_ms: 0,
            walks: 0,
            identity: "app",
        };
        let mut receipt = sent(action);
        read_back(
            &mut src,
            &window("app"),
            std::slice::from_ref(before),
            &ResolvedTarget::Semantic {
                node: before.clone(),
            },
            action,
            0,
            &mut receipt,
        );
        (receipt, src.walks)
    }

    fn sent(action: &Action) -> Receipt {
        Receipt {
            delivery: Delivery::Sent,
            ..Receipt::dry_run(action)
        }
    }

    #[test]
    fn a_value_that_lands_ends_the_readback() {
        let before = text_node("");
        let (receipt, walks) = run(
            &before,
            vec![Ok(vec![before.clone()]), Ok(vec![text_node("M-1001")])],
            &action(ActionKind::SetValue, Some("M-1001")),
        );
        assert!(receipt.verified);
        assert_eq!(walks, 2);
        let seen = receipt.readback.unwrap();
        assert!(seen.observed && seen.changed && seen.target_present);
        assert_eq!(seen.waited_ms, READBACK_POLL_INTERVAL_MS);
        assert_eq!(seen.target_value.as_deref(), Some("M-1001"));
        assert_eq!(seen.previous_value.as_deref(), Some(""));
        assert_eq!(seen.value_skipped_reason, None);
        assert_eq!(seen.window_title, "Bank");
    }

    #[test]
    fn half_typed_text_and_another_value_are_not_verified() {
        let before = text_node("");
        let typed = action(ActionKind::TypeText, Some("abc"));
        let reads = ["a", "ab", "abc"].map(|v| Ok(vec![text_node(v)]));
        let (receipt, walks) = run(&before, reads.into(), &typed);
        assert!(receipt.verified);
        assert_eq!(walks, 3);

        let set = action(ActionKind::SetValue, Some("1234"));
        let (receipt, walks) = run(&before, vec![Ok(vec![text_node("1,234")])], &set);
        assert!(!receipt.verified, "the application shows something else");
        assert!(receipt.readback.unwrap().changed);
        assert_eq!(walks, 2, "a change that holds still ends the wait");
    }

    #[test]
    fn an_unrelated_change_does_not_verify_a_press() {
        let before = toggle_node("off");
        let press = action(ActionKind::Press, None);
        let clock = |v: &str| Node {
            handle: NodeHandle::os_path(vec![9]),
            ..text_node(v)
        };
        let (receipt, _) = run(
            &before,
            vec![Ok(vec![before.clone(), clock("12:01")])],
            &press,
        );
        assert!(!receipt.verified);
        assert!(receipt.readback.unwrap().changed);

        let (receipt, walks) = run(&before, vec![Ok(vec![toggle_node("on")])], &press);
        assert!(receipt.verified);
        assert_eq!(walks, 1);
        let seen = receipt.readback.unwrap();
        assert_eq!(seen.previous_toggle_state.as_deref(), Some("off"));
        assert_eq!(seen.toggle_state.as_deref(), Some("on"));
    }

    #[test]
    fn values_of_password_fields_and_sensitive_actions_stay_here() {
        let mut password = text_node("old-secret");
        password.secure = true;
        let mut sensitive = action(ActionKind::SetValue, Some("new-secret"));
        for (before, reason) in [
            (password, "secure_field"),
            (text_node("old-secret"), "privacy_policy"),
        ] {
            sensitive.sensitive = reason == "privacy_policy";
            let after = Node {
                value: Some("new-secret".into()),
                ..before.clone()
            };
            let (receipt, _) = run(&before, vec![Ok(vec![after])], &sensitive);
            let wire = serde_json::to_string(&receipt).unwrap();
            assert!(!wire.contains("secret\""), "{wire}");
            let seen = receipt.readback.unwrap();
            assert!(seen.target_secure);
            assert_eq!(seen.value_skipped_reason.as_deref(), Some(reason));
        }
    }

    #[test]
    fn only_a_visible_menu_is_a_menu_layer() {
        let place = Some(Bounds {
            x: 0.0,
            y: 0.0,
            width: 100.0,
            height: 20.0,
        });
        let node = |role: &str, bounds| Node {
            role: role.into(),
            bounds,
            ..Node::default()
        };
        for role in ["menu", "popup_menu"] {
            assert!(has_active_menu_layer(&[node(role, place)]));
            assert!(!has_active_menu_layer(&[node(role, None)]));
        }
        assert!(!has_active_menu_layer(&[
            node("menu_bar", place),
            node("menu_item", place)
        ]));
    }

    #[test]
    fn the_wait_is_bounded_and_never_fails_the_action() {
        let before = toggle_node("off");
        let press = action(ActionKind::Press, None);
        let (receipt, _) = run(&before, vec![Ok(vec![before.clone()])], &press);
        let seen = receipt.readback.unwrap();
        assert!(seen.observed && !seen.changed && !receipt.verified);
        assert_eq!(seen.waited_ms, READBACK_WINDOW_MS);

        let (receipt, _) = run(&before, vec![Err(err("window_missing", "gone"))], &press);
        assert_eq!(receipt.delivery, Delivery::Sent);
        assert!(!receipt.readback.unwrap().observed);
    }

    #[test]
    fn a_walk_that_outlasts_the_window_is_the_last_one() {
        let before = toggle_node("off");
        let press = action(ActionKind::Press, None);
        let mut src = Fake {
            reads: vec![Ok(vec![before.clone()])].into(),
            clock: 500,
            walk_ms: 5_000,
            walks: 0,
            identity: "app",
        };
        let mut receipt = sent(&press);
        read_back(
            &mut src,
            &window("app"),
            std::slice::from_ref(&before),
            &ResolvedTarget::Semantic {
                node: before.clone(),
            },
            &press,
            0,
            &mut receipt,
        );
        assert_eq!(src.walks, 1);
        let seen = receipt.readback.unwrap();
        assert!(seen.observed && !receipt.verified);
        assert_eq!(seen.waited_ms, 5_000, "the walk is part of the wait");
    }

    #[test]
    fn nothing_is_read_from_another_process_or_when_time_is_short_or_nothing_was_sent() {
        let before = toggle_node("off");
        let press = action(ActionKind::Press, None);
        let target = ResolvedTarget::Semantic {
            node: before.clone(),
        };
        let mut src = Fake {
            reads: vec![Ok(vec![toggle_node("on")])].into(),
            clock: 0,
            walk_ms: 0,
            walks: 0,
            identity: "other",
        };
        let nodes = [before];
        let mut read = |spent, mut receipt: Receipt| {
            read_back(
                &mut src,
                &window("app"),
                &nodes,
                &target,
                &press,
                spent,
                &mut receipt,
            );
            receipt.readback
        };
        assert!(!read(0, sent(&press)).unwrap().observed);
        assert!(
            !read(READBACK_MAX_SPENT_MS + 1, sent(&press))
                .unwrap()
                .observed
        );
        assert!(read(0, Receipt::dry_run(&press)).is_none());
        assert_eq!(src.walks, 0);
    }
}
