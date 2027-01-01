//! Transport-agnostic browser DOM adapter contracts shared across the
//! interactive extension bridge and the managed CDP/WebDriver BiDi transport.

use crate::{DesktopError, Result};
use serde::{Deserialize, Serialize};

/// Bounded DOM traversal limits aligned with `vani/extension/src/composeddom.ts`.
pub const COMPOSED_MAX_DEPTH: u32 = 4;
pub const COMPOSED_MAX_NODES: u32 = 15_000;
pub const COMPOSED_MAX_MS: u64 = 200;

/// Transport backing a browser DOM adapter session.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum BrowserTransportKind {
    Extension,
    Cdp,
    Bidi,
}

/// Bounded traversal budget for composed-DOM queries crossing Shadow DOM boundaries.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomBudget {
    #[serde(default = "default_max_depth")]
    pub max_depth: u32,
    #[serde(default = "default_max_nodes")]
    pub max_nodes: u32,
    #[serde(default = "default_max_ms")]
    pub max_ms: u64,
}

const fn default_max_depth() -> u32 {
    COMPOSED_MAX_DEPTH
}
const fn default_max_nodes() -> u32 {
    COMPOSED_MAX_NODES
}
const fn default_max_ms() -> u64 {
    COMPOSED_MAX_MS
}

impl Default for DomBudget {
    fn default() -> Self {
        Self {
            max_depth: COMPOSED_MAX_DEPTH,
            max_nodes: COMPOSED_MAX_NODES,
            max_ms: COMPOSED_MAX_MS,
        }
    }
}

impl DomBudget {
    /// Clamps to the hard composed-DOM limits. Zero is a limit the host did not
    /// set, as in its `DOMBudget`, and takes the whole one.
    pub fn clamped(self) -> Self {
        Self {
            max_depth: match self.max_depth {
                0 => COMPOSED_MAX_DEPTH,
                n => n.min(COMPOSED_MAX_DEPTH),
            },
            max_nodes: match self.max_nodes {
                0 => COMPOSED_MAX_NODES,
                n => n.min(COMPOSED_MAX_NODES),
            },
            max_ms: match self.max_ms {
                0 => COMPOSED_MAX_MS,
                n => n.min(COMPOSED_MAX_MS),
            },
        }
    }

    pub fn validate(&self) -> Result<()> {
        if self.max_depth == 0 || self.max_depth > COMPOSED_MAX_DEPTH {
            return Err(DesktopError::new(
                "invalid_budget",
                format!("max_depth must be within 1..={COMPOSED_MAX_DEPTH}"),
            ));
        }
        if self.max_nodes == 0 || self.max_nodes > COMPOSED_MAX_NODES {
            return Err(DesktopError::new(
                "invalid_budget",
                format!("max_nodes must be within 1..={COMPOSED_MAX_NODES}"),
            ));
        }
        if self.max_ms == 0 || self.max_ms > COMPOSED_MAX_MS {
            return Err(DesktopError::new(
                "invalid_budget",
                format!("max_ms must be within 1..={COMPOSED_MAX_MS}"),
            ));
        }
        Ok(())
    }
}

/// Multi-step browser flow halt reasons aligned with `vani/extension/src/multistep.ts`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum FlowHaltReason {
    FinalSubmit,
    MissedFields,
    FileMissing,
    ValidationError,
    MfaOrCaptcha,
    NoAdvanceButton,
    AmbiguousAdvanceButtons,
    Stagnation,
    MaxSteps,
    OriginChanged,
    UserStopped,
    FillError,
    Expired,
}

/// Transport-agnostic DOM selector supporting CSS, Shadow DOM host chains, and frame scoping.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomSelector {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub css_selector: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub shadow_path: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub frame_id: Option<i64>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub frame_origin: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub role: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub identifier: String,
}

impl DomSelector {
    pub fn validate(&self) -> Result<()> {
        if self.css_selector.is_empty()
            && self.name.is_empty()
            && self.identifier.is_empty()
            && self.role.is_empty()
        {
            return Err(DesktopError::new(
                "invalid_selector",
                "DOM selector requires css_selector, role, name, or identifier",
            ));
        }
        if self.css_selector.len() > 1024 {
            return Err(DesktopError::new(
                "invalid_selector",
                "css_selector exceeds maximum length",
            ));
        }
        if self.shadow_path.len() > COMPOSED_MAX_DEPTH as usize {
            return Err(DesktopError::new(
                "invalid_selector",
                format!("shadow_path exceeds maximum depth {COMPOSED_MAX_DEPTH}"),
            ));
        }
        if self
            .shadow_path
            .iter()
            .any(|s| s.is_empty() || s.len() > 512)
        {
            return Err(DesktopError::new(
                "invalid_selector",
                "shadow_path entries must be nonempty and bounded",
            ));
        }
        Ok(())
    }
}

/// A DOM element observed across open or closed Shadow DOM boundaries.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomNode {
    pub id: String,
    pub tag: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub role: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<String>,
    pub shadow_depth: u32,
    #[serde(default)]
    pub in_closed_shadow: bool,
    pub frame_id: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub frame_origin: String,
    pub editable: bool,
    pub disabled: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomQueryRequest {
    pub expected_origin: String,
    pub selector: DomSelector,
    #[serde(default)]
    pub budget: DomBudget,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomQueryResult {
    pub origin: String,
    pub url: String,
    pub nodes: Vec<DomNode>,
    pub scanned_nodes: u32,
    pub truncated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub halt_reason: Option<FlowHaltReason>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomWriteRequest {
    pub expected_origin: String,
    pub selector: DomSelector,
    pub value: String,
    #[serde(default = "default_true")]
    pub verify_readback: bool,
    #[serde(default)]
    pub budget: DomBudget,
}

const fn default_true() -> bool {
    true
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ReadbackCheck {
    pub label: String,
    pub held: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expected_value: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub actual_value: Option<String>,
    #[serde(default)]
    pub user_edited: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DomWriteResult {
    pub origin: String,
    pub url: String,
    pub written: bool,
    pub readback_held: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub checks: Vec<ReadbackCheck>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub halt_reason: Option<FlowHaltReason>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ReadbackResult {
    pub origin: String,
    pub url: String,
    pub all_held: bool,
    pub checks: Vec<ReadbackCheck>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub halt_reason: Option<FlowHaltReason>,
}

/// Per-frame flow evaluation aligned with `FrameStepEvaluation` in `vani/extension/src/multistep.ts`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FrameStepEvaluation {
    pub frame_id: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub origin: String,
    pub missed_count: u32,
    pub file_missing: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub validation_error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auth_gate: Option<String>,
    pub has_final_submit: bool,
    pub advance_count: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub advance_label: Option<String>,
    pub step_signature: String,
    pub has_fields: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FlowStateSnapshot {
    pub transport: BrowserTransportKind,
    pub origin: String,
    pub url: String,
    pub step_count: u32,
    pub max_steps: u32,
    pub frames: Vec<FrameStepEvaluation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub halt_reason: Option<FlowHaltReason>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub halt_detail: String,
}

/// Transport-agnostic browser DOM adapter implemented by both the Vani extension
/// native messaging bridge and the managed CDP/WebDriver BiDi driver.
pub trait BrowserDomAdapter {
    fn transport(&self) -> BrowserTransportKind;
    fn current_origin(&self) -> Result<String>;
    fn query_dom(&self, req: &DomQueryRequest) -> Result<DomQueryResult>;
    fn write_dom(&self, req: &DomWriteRequest) -> Result<DomWriteResult>;
    fn verify_readback(&self, expected_origin: &str) -> Result<ReadbackResult>;
    fn evaluate_flow_state(&self, expected_origin: &str) -> Result<FlowStateSnapshot>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn budget_defaults_and_clamping_match_vani_composeddom() {
        let def = DomBudget::default();
        assert_eq!(def.max_depth, 4);
        assert_eq!(def.max_nodes, 15_000);
        assert_eq!(def.max_ms, 200);
        assert!(def.validate().is_ok());

        let over = DomBudget {
            max_depth: 99,
            max_nodes: 500_000,
            max_ms: 9_999,
        };
        assert!(over.validate().is_err());
        assert_eq!(over.clamped(), def);
        let unset = DomBudget {
            max_depth: 0,
            max_nodes: 0,
            max_ms: 50,
        };
        assert_eq!(unset.clamped(), DomBudget { max_ms: 50, ..def });
    }

    #[test]
    fn flow_halt_reason_wire_names_match_vani_multistep() {
        let cases = [
            (FlowHaltReason::FinalSubmit, "\"final_submit\""),
            (FlowHaltReason::MissedFields, "\"missed_fields\""),
            (FlowHaltReason::FileMissing, "\"file_missing\""),
            (FlowHaltReason::ValidationError, "\"validation_error\""),
            (FlowHaltReason::MfaOrCaptcha, "\"mfa_or_captcha\""),
            (FlowHaltReason::NoAdvanceButton, "\"no_advance_button\""),
            (
                FlowHaltReason::AmbiguousAdvanceButtons,
                "\"ambiguous_advance_buttons\"",
            ),
            (FlowHaltReason::Stagnation, "\"stagnation\""),
            (FlowHaltReason::MaxSteps, "\"max_steps\""),
            (FlowHaltReason::OriginChanged, "\"origin_changed\""),
            (FlowHaltReason::UserStopped, "\"user_stopped\""),
            (FlowHaltReason::FillError, "\"fill_error\""),
            (FlowHaltReason::Expired, "\"expired\""),
        ];
        for (reason, expected_json) in cases {
            let encoded = serde_json::to_string(&reason).expect("serialize halt reason");
            assert_eq!(encoded, expected_json);
            let decoded: FlowHaltReason =
                serde_json::from_str(&encoded).expect("deserialize halt reason");
            assert_eq!(decoded, reason);
        }
    }

    #[test]
    fn dom_selector_rejects_empty_and_overdeep_shadow_paths() {
        assert!(DomSelector::default().validate().is_err());
        let ok = DomSelector {
            css_selector: "input[name='email']".into(),
            shadow_path: vec!["x-form".into(), "x-field".into()],
            ..Default::default()
        };
        assert!(ok.validate().is_ok());
        let too_deep = DomSelector {
            css_selector: "input".into(),
            shadow_path: vec!["a".into(); (COMPOSED_MAX_DEPTH + 1) as usize],
            ..Default::default()
        };
        assert!(too_deep.validate().is_err());
    }
}
