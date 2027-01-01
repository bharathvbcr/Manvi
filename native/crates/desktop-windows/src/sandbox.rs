//! There is no script sandbox on Windows yet, so scripts do not run there.
//!
//! A job object limits processes and the clipboard but no files and no network,
//! and an AppContainer confines only a process that is created inside one, with
//! access to its program and paths granted beforehand. Until that exists, a
//! script would run with all rights of the user.
use desktop_core::{Action, Receipt, Result, SandboxManifest, err, resolve_script_invocation};

/// Refuses every script, with the reason another platform would give first.
pub fn execute_sandboxed_script(action: &Action, manifest: &SandboxManifest) -> Result<Receipt> {
    action.validate_dispatch()?;
    resolve_script_invocation(action, manifest, "cmd.exe")?;
    Err(err(
        "sandbox_unavailable",
        "Windows has no script sandbox; nothing was run",
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::Delivery;

    #[test]
    fn no_script_runs_without_a_sandbox() {
        let manifest = SandboxManifest {
            write_paths: vec![r"C:\workspace".into()],
            allowed_binaries: vec!["cmd.exe".into()],
            ..SandboxManifest::default()
        };
        let refused = |approval: Option<&str>| {
            let action: Action = serde_json::from_value(serde_json::json!({
                "action_id": "win", "observation_id": "o", "target_id": "script",
                "kind": "run_script", "script": "echo mutate", "effect": "change",
                "approval_id": approval,
            }))
            .unwrap();
            let refusal = execute_sandboxed_script(&action, &manifest).unwrap_err();
            assert_eq!(refusal.delivery, Delivery::NotSent);
            refusal.code
        };
        assert_eq!(refused(None), "approval_required");
        assert_eq!(refused(Some("approval")), "sandbox_unavailable");
    }
}
