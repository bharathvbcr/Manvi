//! What a sandboxed script may reach, and what it left behind. The kernel of
//! each platform enforces it; anything a backend cannot enforce is refused.
use crate::{Action, ActionKind, DesktopError, Effect, MAX_TEXT_BYTES, Result, err};
use serde::{Deserialize, Serialize};
use std::path::{Path, PathBuf};

pub const MAX_SCRIPT_ARGS: usize = 64;
pub const DEFAULT_SCRIPT_TIMEOUT_MS: u64 = 5_000;
pub const MAX_SCRIPT_TIMEOUT_MS: u64 = 60_000;
pub const MAX_SANDBOX_ENTRIES: usize = 128;

/// Path segments denied by default across every OS sandbox backend to protect
/// Jarvis local state, DevCouncil state, and operator credentials.
pub const DEFAULT_DENIED_PATH_SEGMENTS: &[&str] = &[
    ".local",
    ".devcouncil",
    ".ssh",
    ".aws",
    ".gnupg",
    ".kube",
    ".netrc",
    ".npmrc",
    ".pypirc",
    ".git-credentials",
    ".env",
];

/// Where a bare name in `allowed_binaries` may live.
const SYSTEM_BINARY_DIRS: [&str; 5] = ["/bin", "/sbin", "/usr/bin", "/usr/sbin", "/usr/local/bin"];

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(rename_all = "snake_case")]
pub enum NetworkEgressMode {
    #[default]
    DenyAll,
    Allowlist,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct NetworkEgressRule {
    pub host: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub port: Option<u16>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scheme: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, Default)]
#[serde(deny_unknown_fields)]
pub struct SandboxManifest {
    #[serde(default)]
    pub read_paths: Vec<String>,
    #[serde(default)]
    pub write_paths: Vec<String>,
    #[serde(default)]
    pub allowed_binaries: Vec<String>,
    #[serde(default)]
    pub network_mode: NetworkEgressMode,
    #[serde(default)]
    pub network_egress: Vec<NetworkEgressRule>,
    #[serde(default)]
    pub denied_paths: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_timeout_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_output_bytes: Option<usize>,
}

fn path_has_traversal(path: &str) -> bool {
    path.split(['/', '\\']).any(|seg| seg == "..")
}

fn path_hits_default_denied(path: &str) -> bool {
    path.split(['/', '\\']).any(|seg| {
        DEFAULT_DENIED_PATH_SEGMENTS
            .iter()
            .any(|denied| seg.eq_ignore_ascii_case(denied))
    })
}

fn is_absolute(path: &str) -> bool {
    let bytes = path.as_bytes();
    path.starts_with('/')
        || path.starts_with("\\\\")
        || (bytes.len() > 2
            && bytes[0].is_ascii_alphabetic()
            && bytes[1] == b':'
            && matches!(bytes[2], b'\\' | b'/'))
}

fn invalid(message: impl Into<String>) -> DesktopError {
    DesktopError::new("invalid_sandbox", message.into())
}

fn validate_sandbox_path(path: &str, label: &str) -> Result<()> {
    if path.trim().is_empty() || path.len() > MAX_TEXT_BYTES || path.contains(char::is_control) {
        return Err(invalid(format!(
            "{label} must be nonempty, bounded, and contain no control characters"
        )));
    }
    if path_has_traversal(path) {
        return Err(invalid(format!(
            "{label} must not contain path traversal segments"
        )));
    }
    Ok(())
}

impl SandboxManifest {
    pub fn validate(&self) -> Result<()> {
        for entries in [
            &self.read_paths,
            &self.write_paths,
            &self.allowed_binaries,
            &self.denied_paths,
        ] {
            if entries.len() > MAX_SANDBOX_ENTRIES {
                return Err(invalid("Sandbox manifest exceeds entry limit"));
            }
        }
        for (label, paths, granted) in [
            ("Sandbox read_path", &self.read_paths, true),
            ("Sandbox write_path", &self.write_paths, true),
            ("Sandbox denied_path", &self.denied_paths, false),
        ] {
            for path in paths {
                validate_sandbox_path(path, label)?;
                // A relative path would mean something else in every process,
                // and a relative denial would deny nothing.
                if !is_absolute(path) {
                    return Err(invalid(format!("{label} must be absolute")));
                }
                if granted && path_hits_default_denied(path) {
                    return Err(invalid(format!(
                        "{label} targets a default-denied state or credential path"
                    )));
                }
            }
        }
        for binary in &self.allowed_binaries {
            validate_sandbox_path(binary, "Sandbox allowed_binary")?;
            if path_hits_default_denied(binary) {
                return Err(invalid(
                    "Sandbox allowed_binary targets a default-denied state or credential path",
                ));
            }
        }
        // Namespaces and seccomp cannot tell hosts apart, and Seatbelt accepts
        // no host names. Opening the network for all of them is not an answer.
        if self.network_mode == NetworkEgressMode::Allowlist {
            return Err(err(
                "sandbox_unsupported",
                "No sandbox backend can limit network access to a list of hosts",
            ));
        }
        if !self.network_egress.is_empty() {
            return Err(invalid(
                "network_egress rules require network_mode=allowlist",
            ));
        }
        if self
            .max_timeout_ms
            .is_some_and(|ms| ms == 0 || ms > MAX_SCRIPT_TIMEOUT_MS)
        {
            return Err(invalid(
                "Sandbox max_timeout_ms must be between 1 and 60000",
            ));
        }
        if self
            .max_output_bytes
            .is_some_and(|limit| limit == 0 || limit > MAX_TEXT_BYTES)
        {
            return Err(invalid(
                "Sandbox max_output_bytes must be between 1 and MAX_TEXT_BYTES",
            ));
        }
        Ok(())
    }

    pub fn effective_timeout_ms(&self, requested: Option<u64>) -> u64 {
        let cap = self
            .max_timeout_ms
            .unwrap_or(DEFAULT_SCRIPT_TIMEOUT_MS)
            .clamp(1, MAX_SCRIPT_TIMEOUT_MS);
        match requested {
            Some(ms) if ms > 0 => ms.min(cap),
            _ => cap,
        }
    }

    pub fn effective_output_limit(&self) -> usize {
        self.max_output_bytes
            .unwrap_or(MAX_TEXT_BYTES)
            .clamp(1, MAX_TEXT_BYTES)
    }

    pub fn is_path_denied(&self, path: &str) -> bool {
        path_hits_default_denied(path)
            || self
                .denied_paths
                .iter()
                .any(|denied| Path::new(path).starts_with(denied))
    }

    /// A bare name allows that program from the system's own directories only,
    /// not any file that happens to carry the name.
    pub fn is_binary_allowed(&self, binary: &str) -> bool {
        let path = Path::new(binary);
        let system_name = path
            .parent()
            .filter(|dir| SYSTEM_BINARY_DIRS.iter().any(|d| *dir == Path::new(d)))
            .and_then(|_| path.file_name())
            .and_then(|name| name.to_str());
        self.allowed_binaries
            .iter()
            .any(|allowed| allowed == binary || Some(allowed.as_str()) == system_name)
    }

    /// This manifest for one action, with every path as the kernel sees it:
    /// links are resolved, so a denied path cannot be reached by another name.
    /// Paths that do not exist grant nothing. An action declared to read needs
    /// no approval, so nothing is writable for it.
    pub fn scoped_to(&self, effect: &Effect) -> Result<Self> {
        self.validate()?;
        let mut scoped = self.clone();
        for denied in &self.denied_paths {
            if let Some(real) = canonical(denied)?
                && !scoped.denied_paths.contains(&real)
            {
                scoped.denied_paths.push(real);
            }
        }
        for paths in [&mut scoped.read_paths, &mut scoped.write_paths] {
            let mut real = Vec::with_capacity(paths.len());
            for path in paths.iter() {
                real.extend(canonical(path)?);
            }
            *paths = real;
        }
        if *effect == Effect::Read {
            let writable = std::mem::take(&mut scoped.write_paths);
            scoped.read_paths.extend(writable);
        }
        for path in scoped.read_paths.iter().chain(&scoped.write_paths) {
            if scoped.is_path_denied(path) {
                return Err(err(
                    "sandbox_denied",
                    "A sandbox path leads to a denied location",
                ));
            }
        }
        Ok(scoped)
    }
}

fn canonical(path: &str) -> Result<Option<String>> {
    let real: PathBuf = match std::fs::canonicalize(path) {
        Ok(real) => real,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(e) => {
            return Err(err(
                "sandbox_init",
                format!("Cannot resolve a sandbox path: {e}"),
            ));
        }
    };
    real.into_os_string()
        .into_string()
        .map(Some)
        .map_err(|_| err("sandbox_init", "A sandbox path is not valid Unicode"))
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct SandboxViolation {
    pub kind: String,
    pub target: String,
    pub message: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ScriptExecutionResult {
    pub exit_code: i32,
    pub stdout_sha256: String,
    pub stdout_bytes: usize,
    pub stdout_truncated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stdout_preview: Option<String>,
    pub stderr_sha256: String,
    pub stderr_bytes: usize,
    pub stderr_truncated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stderr_preview: Option<String>,
    pub timed_out: bool,
    pub duration_ms: u64,
    pub sandbox_backend: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub violations: Vec<SandboxViolation>,
}

pub(crate) fn validate_script(action: &Action) -> Result<()> {
    if action.text.is_some() {
        return Err(err(
            "invalid_action",
            "Script actions cannot carry text for a field",
        ));
    }
    if action.x.is_some() || action.y.is_some() || action.scroll_y.is_some() {
        return Err(DesktopError::new(
            "invalid_action",
            "Script actions cannot specify pointer coordinates or scroll offsets",
        ));
    }
    if let Some(timeout) = action.timeout_ms
        && (timeout == 0 || timeout > MAX_SCRIPT_TIMEOUT_MS)
    {
        return Err(DesktopError::new(
            "invalid_action",
            "Script timeout_ms must be between 1 and 60000",
        ));
    }
    for (label, field) in [
        ("interpreter", &action.interpreter),
        ("working_dir", &action.working_dir),
        ("origin", &action.origin),
    ] {
        if let Some(val) = field
            && (val.trim().is_empty() || val.len() > MAX_TEXT_BYTES || val.contains('\0'))
        {
            return Err(DesktopError::new(
                "invalid_action",
                format!("Script {label} must be nonempty, bounded, and contain no NUL"),
            ));
        }
    }
    if let Some(dir) = &action.working_dir
        && (path_has_traversal(dir) || !is_absolute(dir))
    {
        return Err(DesktopError::new(
            "invalid_action",
            "Script working_dir must be absolute and contain no path traversal segments",
        ));
    }
    match action.kind {
        ActionKind::RunCommand => {
            let Some(argv) = &action.argv else {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_command requires argv",
                ));
            };
            if argv.is_empty() || argv.len() > MAX_SCRIPT_ARGS {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_command argv must contain between 1 and 64 arguments",
                ));
            }
            if argv[0].trim().is_empty() {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_command executable must be nonempty",
                ));
            }
            if argv
                .iter()
                .any(|arg| arg.len() > MAX_TEXT_BYTES || arg.contains('\0'))
            {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_command argument exceeds MAX_TEXT_BYTES or contains NUL",
                ));
            }
            if action.script.is_some() || action.origin.is_some() {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_command cannot specify script or origin",
                ));
            }
        }
        ActionKind::RunScript => {
            let Some(script) = &action.script else {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_script requires script",
                ));
            };
            if script.trim().is_empty() || script.len() > MAX_TEXT_BYTES || script.contains('\0') {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_script body must be nonempty, bounded, and contain no NUL",
                ));
            }
            if action.argv.is_some() || action.origin.is_some() {
                return Err(DesktopError::new(
                    "invalid_action",
                    "run_script cannot specify argv or origin",
                ));
            }
        }
        ActionKind::EvalBrowserScript => {
            let Some(script) = &action.script else {
                return Err(DesktopError::new(
                    "invalid_action",
                    "eval_browser_script requires script",
                ));
            };
            if script.trim().is_empty() || script.len() > MAX_TEXT_BYTES || script.contains('\0') {
                return Err(DesktopError::new(
                    "invalid_action",
                    "eval_browser_script body must be nonempty, bounded, and contain no NUL",
                ));
            }
            if action.argv.is_some() {
                return Err(DesktopError::new(
                    "invalid_action",
                    "eval_browser_script cannot specify argv",
                ));
            }
        }
        _ => {}
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::Delivery;

    #[test]
    fn script_actions_serialize_validate_and_reject_unknown_fields() {
        let cmd: Action = serde_json::from_str(
            r#"{"action_id":"a1","observation_id":"o1","target_id":"script","kind":"run_command","argv":["/bin/echo","hi"],"timeout_ms":2000,"effect":"read"}"#,
        )
        .unwrap();
        cmd.validate_dispatch().unwrap();
        assert_eq!(cmd.kind, ActionKind::RunCommand);
        let roundtrip: Action =
            serde_json::from_str(&serde_json::to_string(&cmd).unwrap()).unwrap();
        assert_eq!(roundtrip.argv, Some(vec!["/bin/echo".into(), "hi".into()]));

        let script: Action = serde_json::from_str(
            r#"{"action_id":"a2","observation_id":"o1","target_id":"script","kind":"run_script","script":"echo ok","interpreter":"sh","effect":"read"}"#,
        )
        .unwrap();
        script.validate_dispatch().unwrap();
        assert_eq!(script.kind, ActionKind::RunScript);

        let browser: Action = serde_json::from_str(
            r#"{"action_id":"a3","observation_id":"o1","target_id":"script","kind":"eval_browser_script","script":"document.title","origin":"https://example.com","effect":"read"}"#,
        )
        .unwrap();
        browser.validate_dispatch().unwrap();
        assert_eq!(browser.kind, ActionKind::EvalBrowserScript);

        // deny_unknown_fields remains intact
        assert!(
            serde_json::from_str::<Action>(
                r#"{"action_id":"a4","observation_id":"o1","target_id":"script","kind":"run_command","argv":["ls"],"effect":"read","extra":1}"#
            )
            .is_err()
        );
    }
    #[test]
    fn change_effect_script_action_fails_closed_without_approval_id() {
        let mut cmd: Action = serde_json::from_str(
            r#"{"action_id":"a1","observation_id":"o1","target_id":"script","kind":"run_command","argv":["/bin/touch","/tmp/x"],"effect":"change"}"#,
        )
        .unwrap();
        cmd.validate().unwrap();
        let err = cmd.validate_dispatch().unwrap_err();
        assert_eq!(err.code, "approval_required");
        assert_eq!(err.delivery, Delivery::NotSent);

        cmd.approval_id = Some("approval-1-1".into());
        cmd.validate_dispatch().unwrap();
    }
    #[test]
    fn sandbox_manifest_validates_and_blocks_default_denied_paths() {
        let mut m = SandboxManifest {
            read_paths: vec!["/tmp/work".into()],
            write_paths: vec!["/tmp/work/out".into()],
            allowed_binaries: vec!["/bin/cat".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        m.validate().unwrap();
        assert!(m.is_path_denied("/home/user/.ssh/id_rsa"));
        assert!(m.is_path_denied("/repo/.local/bank/state.json"));
        assert!(m.is_path_denied("/repo/.devcouncil/state.db"));
        assert!(m.is_binary_allowed("/bin/cat"));
        assert!(!m.is_binary_allowed("/bin/rm"));

        m.read_paths.push("/home/user/.ssh".into());
        assert_eq!(m.validate().unwrap_err().code, "invalid_sandbox");
        m.read_paths.pop();

        m.write_paths.push("/repo/.local".into());
        assert_eq!(m.validate().unwrap_err().code, "invalid_sandbox");
        m.write_paths.pop();

        m.read_paths.push("/repo/.devcouncil".into());
        assert_eq!(m.validate().unwrap_err().code, "invalid_sandbox");
    }

    #[test]
    fn a_manifest_that_cannot_be_enforced_is_refused() {
        let refused = |m: SandboxManifest| m.validate().unwrap_err().code;
        let hosts = SandboxManifest {
            network_mode: NetworkEgressMode::Allowlist,
            network_egress: vec![NetworkEgressRule {
                host: "api.example.com".into(),
                port: Some(443),
                scheme: None,
            }],
            ..SandboxManifest::default()
        };
        assert_eq!(refused(hosts), "sandbox_unsupported");
        for path in ["work", "~/work", "./work"] {
            for manifest in [
                SandboxManifest {
                    denied_paths: vec![path.into()],
                    ..SandboxManifest::default()
                },
                SandboxManifest {
                    read_paths: vec![path.into()],
                    ..SandboxManifest::default()
                },
            ] {
                assert_eq!(refused(manifest), "invalid_sandbox", "{path}");
            }
        }
    }

    #[test]
    fn a_bare_binary_name_allows_only_the_systems_own_program() {
        let m = SandboxManifest {
            allowed_binaries: vec!["cat".into()],
            ..SandboxManifest::default()
        };
        assert!(m.is_binary_allowed("cat"));
        assert!(m.is_binary_allowed("/usr/bin/cat"));
        assert!(!m.is_binary_allowed("/tmp/work/cat"));
        assert!(!m.is_binary_allowed("./cat"));
        assert!(!SandboxManifest::default().is_binary_allowed("cat"));
    }

    #[cfg(unix)]
    #[test]
    fn links_do_not_lead_around_denials_and_reads_get_nothing_writable() {
        let dir = std::env::temp_dir().join(format!("manvi-scope-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let real = dir.join("real");
        let secret = real.join("secret");
        std::fs::create_dir_all(&secret).unwrap();
        std::fs::create_dir_all(dir.join(".ssh")).unwrap();
        let link = dir.join("link");
        let keys = dir.join("keys");
        std::os::unix::fs::symlink(&real, &link).unwrap();
        std::os::unix::fs::symlink(dir.join(".ssh"), &keys).unwrap();
        let name = |p: &Path| p.to_str().unwrap().to_string();

        let manifest = SandboxManifest {
            read_paths: vec![name(&dir.join("missing"))],
            write_paths: vec![name(&link)],
            denied_paths: vec![name(&link.join("secret"))],
            ..SandboxManifest::default()
        };
        let change = manifest.scoped_to(&Effect::Change).unwrap();
        let real = name(&real.canonicalize().unwrap());
        assert!(change.read_paths.is_empty());
        assert_eq!(change.write_paths, std::slice::from_ref(&real));
        assert!(change.is_path_denied(&format!("{real}/secret/key")));

        let read = manifest.scoped_to(&Effect::Read).unwrap();
        assert!(read.write_paths.is_empty());
        assert_eq!(read.read_paths, [real]);

        let leads_away = SandboxManifest {
            read_paths: vec![name(&keys)],
            ..SandboxManifest::default()
        };
        assert_eq!(
            leads_away.scoped_to(&Effect::Read).unwrap_err().code,
            "sandbox_denied"
        );
        std::fs::remove_dir_all(&dir).unwrap();
    }
}
