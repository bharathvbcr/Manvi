//! macOS OS-native sandbox executor using Seatbelt (`/usr/bin/sandbox-exec`)
//! SBPL profiles.
//!
//! Fails closed if `/usr/bin/sandbox-exec` is unavailable or refuses the
//! compiled Seatbelt profile — never falls back to unsandboxed execution.

use desktop_core::{
    Action, DEFAULT_DENIED_PATH_SEGMENTS, Delivery, NetworkEgressMode, Receipt, Result,
    SandboxManifest, collect_sandboxed_child, err, now_ms, resolve_script_invocation,
};
use std::{
    path::Path,
    process::{Command, Stdio},
};

pub const SANDBOX_EXEC_PATH: &str = "/usr/bin/sandbox-exec";

fn sbpl_escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for ch in s.chars() {
        match ch {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\n' | '\r' | '\0' => {}
            other => out.push(other),
        }
    }
    out
}

/// Compiles a reviewed [`SandboxManifest`] into a fail-closed macOS Seatbelt
/// (SBPL v1) profile.
pub fn compile_seatbelt_profile(manifest: &SandboxManifest) -> Result<String> {
    manifest.validate()?;
    let mut lines = vec![
        "(version 1)".to_string(),
        "(deny default)".to_string(),
        "(allow process-fork)".to_string(),
        "(allow sysctl-read)".to_string(),
        // Essential read-only runtime libraries for executing allowed binaries.
        r#"(allow file-read* (subpath "/usr/lib") (subpath "/System/Library") (subpath "/Library/Apple") (literal "/dev/null") (literal "/dev/zero") (literal "/dev/urandom") (literal "/usr/bin") (literal "/bin"))"#.to_string(),
    ];

    // Allow process-exec for explicitly allowlisted binaries only.
    for binary in &manifest.allowed_binaries {
        let escaped = sbpl_escape(binary);
        if binary.starts_with('/') {
            lines.push(format!(r#"(allow process-exec (literal "{escaped}"))"#));
            lines.push(format!(r#"(allow file-read* (literal "{escaped}"))"#));
        } else {
            lines.push(format!(
                r#"(allow process-exec (literal "/usr/bin/{escaped}") (literal "/bin/{escaped}"))"#
            ));
            lines.push(format!(
                r#"(allow file-read* (literal "/usr/bin/{escaped}") (literal "/bin/{escaped}"))"#
            ));
        }
    }

    // Allow read-only paths.
    for path in &manifest.read_paths {
        let escaped = sbpl_escape(path);
        lines.push(format!(r#"(allow file-read* (subpath "{escaped}"))"#));
    }

    // Allow read-write paths.
    for path in &manifest.write_paths {
        let escaped = sbpl_escape(path);
        lines.push(format!(
            r#"(allow file-read* file-write* (subpath "{escaped}"))"#
        ));
    }

    // Explicit denials for .local, .devcouncil, credentials, and caller denied_paths.
    // In SBPL, later rules win on equal specificity; emit explicit denies after allows.
    for seg in DEFAULT_DENIED_PATH_SEGMENTS {
        let escaped = sbpl_escape(seg);
        lines.push(format!(
            r#"(deny file-read* file-write* (regex #"/{escaped}(/|$)"))"#
        ));
    }
    for denied in &manifest.denied_paths {
        let escaped = sbpl_escape(denied);
        lines.push(format!(
            r#"(deny file-read* file-write* (subpath "{escaped}"))"#
        ));
    }

    // Network egress isolation.
    match manifest.network_mode {
        NetworkEgressMode::DenyAll => {
            lines.push("(deny network*)".to_string());
        }
        NetworkEgressMode::Allowlist => {
            lines.push("(deny network*)".to_string());
            for rule in &manifest.network_egress {
                let host = sbpl_escape(&rule.host);
                if let Some(port) = rule.port {
                    lines.push(format!(
                        r#"(allow network-outbound (remote tcp "{host}:{port}"))"#
                    ));
                } else {
                    lines.push(format!(
                        r#"(allow network-outbound (remote tcp "{host}:*"))"#
                    ));
                }
            }
        }
    }

    Ok(lines.join("\n"))
}

/// Executes a validated script [`Action`] inside macOS Seatbelt containment.
pub fn execute_sandboxed_script(action: &Action, manifest: &SandboxManifest) -> Result<Receipt> {
    let (binary, args) = resolve_script_invocation(action, manifest, "/bin/sh", "-c")?;
    let profile = compile_seatbelt_profile(manifest)?;
    let timeout_ms = manifest.effective_timeout_ms(action.timeout_ms);
    let output_limit = manifest.effective_output_limit();

    if !Path::new(SANDBOX_EXEC_PATH).is_file() {
        return Err(err(
            "sandbox_unavailable",
            "macOS Seatbelt launcher /usr/bin/sandbox-exec is unavailable",
        ));
    }

    let mut cmd = Command::new(SANDBOX_EXEC_PATH);
    cmd.arg("-p")
        .arg(&profile)
        .arg("--")
        .arg(&binary)
        .args(&args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .env_clear()
        .env("PATH", "/usr/bin:/bin")
        .env("LC_ALL", "C")
        .env("HOME", "/nonexistent");

    if let Some(dir) = &action.working_dir {
        cmd.current_dir(dir);
    }

    let child = cmd.spawn().map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to initialize macOS Seatbelt sandbox: {e}"),
        )
    })?;

    let script_result = collect_sandboxed_child(child, timeout_ms, output_limit, "macos_seatbelt")?;

    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms: now_ms(),
        verified: script_result.exit_code == 0
            && !script_result.timed_out
            && script_result.violations.is_empty(),
        pointer_motion: false,
        script_result: Some(script_result),
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::{ActionKind, Effect, MAX_TEXT_BYTES, NetworkEgressRule};

    #[test]
    fn seatbelt_profile_denies_default_and_protects_state_and_credentials() {
        let manifest = SandboxManifest {
            read_paths: vec!["/tmp/workspace".into()],
            write_paths: vec!["/tmp/workspace/out".into()],
            allowed_binaries: vec!["/usr/bin/osascript".into(), "/bin/sh".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec!["/Users/alice/private".into()],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let profile = compile_seatbelt_profile(&manifest).unwrap();
        assert!(profile.contains("(version 1)"));
        assert!(profile.contains("(deny default)"));
        assert!(profile.contains("(deny network*)"));
        assert!(profile.contains(r#"(allow process-exec (literal "/usr/bin/osascript"))"#));
        assert!(profile.contains(r#"(allow file-read* (subpath "/tmp/workspace"))"#));
        assert!(
            profile.contains(r#"(allow file-read* file-write* (subpath "/tmp/workspace/out"))"#)
        );
        assert!(profile.contains(r#"(deny file-read* file-write* (regex #"/.local(/|$)"))"#));
        assert!(profile.contains(r#"(deny file-read* file-write* (regex #"/.devcouncil(/|$)"))"#));
        assert!(profile.contains(r#"(deny file-read* file-write* (regex #"/.ssh(/|$)"))"#));
        assert!(
            profile.contains(r#"(deny file-read* file-write* (subpath "/Users/alice/private"))"#)
        );
    }

    #[test]
    fn seatbelt_profile_emits_network_allowlist_rules() {
        let manifest = SandboxManifest {
            read_paths: vec![],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/sh".into()],
            network_mode: NetworkEgressMode::Allowlist,
            network_egress: vec![NetworkEgressRule {
                host: "api.example.com".into(),
                port: Some(443),
                scheme: Some("https".into()),
            }],
            denied_paths: vec![],
            max_timeout_ms: None,
            max_output_bytes: None,
        };
        let profile = compile_seatbelt_profile(&manifest).unwrap();
        assert!(profile.contains("(deny network*)"));
        assert!(profile.contains(r#"(allow network-outbound (remote tcp "api.example.com:443"))"#));
    }

    #[test]
    fn macos_sandbox_rejects_change_script_without_approval_before_spawn() {
        let manifest = SandboxManifest {
            read_paths: vec![],
            write_paths: vec!["/tmp/work".into()],
            allowed_binaries: vec!["/bin/sh".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: None,
            max_output_bytes: None,
        };
        let action = Action {
            action_id: "a1".into(),
            observation_id: "o1".into(),
            target_id: "script".into(),
            kind: ActionKind::RunScript,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            argv: None,
            script: Some("echo hi".into()),
            interpreter: Some("/bin/sh".into()),
            working_dir: None,
            timeout_ms: Some(1_000),
            origin: None,
            effect: Effect::Change,
            approval_id: None,
            recovery_scope: None,
        };
        let err = execute_sandboxed_script(&action, &manifest).unwrap_err();
        assert_eq!(err.code, "approval_required");
        assert_eq!(err.delivery, Delivery::NotSent);
    }
}
