//! Lightweight accessibility push notification contracts.
//!
//! These frames intentionally carry only compact session/process metadata and
//! the notification kind — never raw accessibility text, element values, or
//! screenshots — so no unsanitized user data crosses the push channel.

use serde::{Deserialize, Serialize};

/// The five native macOS accessibility notifications observed by the AX watcher.
pub const MACOS_AX_NOTIFICATIONS: &[&str] = &[
    "AXFocusedUIElementChanged",
    "AXFocusedWindowChanged",
    "AXWindowCreated",
    "AXSheetCreated",
    "AXValueChanged",
];

/// OS-agnostic accessibility change notification kind.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq, Hash)]
#[serde(rename_all = "snake_case")]
pub enum AXEventKind {
    FocusedElementChanged,
    FocusedWindowChanged,
    WindowCreated,
    SheetCreated,
    ValueChanged,
}

impl AXEventKind {
    /// Maps a macOS Accessibility (`kAX*Notification`) name to an `AXEventKind`.
    pub fn from_macos_notification(name: &str) -> Option<Self> {
        match name {
            "AXFocusedUIElementChanged" => Some(Self::FocusedElementChanged),
            "AXFocusedWindowChanged" => Some(Self::FocusedWindowChanged),
            "AXWindowCreated" => Some(Self::WindowCreated),
            "AXSheetCreated" => Some(Self::SheetCreated),
            "AXValueChanged" => Some(Self::ValueChanged),
            _ => None,
        }
    }

    /// Returns the macOS Accessibility (`kAX*Notification`) constant name.
    pub const fn macos_notification_name(self) -> &'static str {
        match self {
            Self::FocusedElementChanged => "AXFocusedUIElementChanged",
            Self::FocusedWindowChanged => "AXFocusedWindowChanged",
            Self::WindowCreated => "AXWindowCreated",
            Self::SheetCreated => "AXSheetCreated",
            Self::ValueChanged => "AXValueChanged",
        }
    }

    /// Whether this reports a new sheet or window, whose content settles later
    /// and so needs the longer grace window before a snapshot is taken.
    pub const fn is_sheet_or_window(self) -> bool {
        matches!(self, Self::WindowCreated | Self::SheetCreated)
    }
}

/// Compact frame emitted by the supervised AX watcher child process to stdout.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct AXWatcherFrame {
    pub kind: AXEventKind,
    pub seq: u64,
    pub timestamp_ms: u64,
}

/// Compact session-scoped accessibility event emitted by the broker.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct AXEvent {
    pub session_id: String,
    pub epoch: u64,
    pub pid: u32,
    pub kind: AXEventKind,
    pub seq: u64,
    pub timestamp_ms: u64,
}

/// Unsolicited push event envelope written by the broker on stdout.
///
/// Distinct from [`crate::Response`] (which always carries `id` and `ok`) so
/// clients can demultiplex push traffic without colliding with pending request IDs.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct BrokerEvent {
    pub event: String,
    pub payload: serde_json::Value,
}

pub const BROKER_EVENT_AX: &str = "ax_event";

impl BrokerEvent {
    pub fn ax_event(ax: AXEvent) -> crate::Result<Self> {
        let payload = serde_json::to_value(ax)
            .map_err(|e| crate::DesktopError::new("serialization", e.to_string()))?;
        Ok(Self {
            event: BROKER_EVENT_AX.to_string(),
            payload,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn maps_all_five_macos_notifications_roundtrip() {
        let expected = [
            (
                "AXFocusedUIElementChanged",
                AXEventKind::FocusedElementChanged,
            ),
            ("AXFocusedWindowChanged", AXEventKind::FocusedWindowChanged),
            ("AXWindowCreated", AXEventKind::WindowCreated),
            ("AXSheetCreated", AXEventKind::SheetCreated),
            ("AXValueChanged", AXEventKind::ValueChanged),
        ];
        assert_eq!(MACOS_AX_NOTIFICATIONS.len(), expected.len());
        for (name, kind) in expected {
            assert_eq!(AXEventKind::from_macos_notification(name), Some(kind));
            assert_eq!(kind.macos_notification_name(), name);
            assert!(MACOS_AX_NOTIFICATIONS.contains(&name));
        }
        assert_eq!(AXEventKind::from_macos_notification("AXUnknown"), None);
    }

    #[test]
    fn broker_event_envelope_is_distinct_from_response() {
        let ev = AXEvent {
            session_id: "session-1".to_string(),
            epoch: 2,
            pid: 4242,
            kind: AXEventKind::SheetCreated,
            seq: 7,
            timestamp_ms: 1_700_000_000_000,
        };
        let frame = BrokerEvent::ax_event(ev.clone()).expect("encode broker event");
        let raw = serde_json::to_value(&frame).expect("serialize");
        assert_eq!(raw["event"], "ax_event");
        assert!(raw.get("id").is_none(), "event envelope must not carry id");
        assert!(raw.get("ok").is_none(), "event envelope must not carry ok");
        assert_eq!(raw["payload"]["session_id"], "session-1");
        assert_eq!(raw["payload"]["epoch"], 2);
        assert_eq!(raw["payload"]["pid"], 4242);
        assert_eq!(raw["payload"]["kind"], "sheet_created");
        assert_eq!(raw["payload"]["seq"], 7);
        assert_eq!(raw["payload"]["timestamp_ms"], 1_700_000_000_000_u64);

        let decoded: BrokerEvent = serde_json::from_value(raw).expect("decode broker event");
        assert_eq!(decoded, frame);
        let decoded_ax: AXEvent = serde_json::from_value(decoded.payload).expect("decode ax");
        assert_eq!(decoded_ax, ev);
    }

    #[test]
    fn ax_watcher_frame_rejects_unknown_fields() {
        let bad = serde_json::json!({
            "kind": "value_changed",
            "seq": 1,
            "timestamp_ms": 100,
            "raw_value": "secret"
        });
        assert!(serde_json::from_value::<AXWatcherFrame>(bad).is_err());
    }
}
