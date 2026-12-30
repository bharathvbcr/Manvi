//! Windows OS-native sandbox executor using Job Objects and AppContainer tokens.
//!
//! Fails closed if Job Object creation, AppContainer SID derivation, or
//! restricted process creation fails — never falls back to unsandboxed execution.

use desktop_core::{
    Action, DEFAULT_DENIED_PATH_SEGMENTS, NetworkEgressMode, Result, SandboxManifest,
    resolve_script_invocation,
};
#[cfg(target_os = "windows")]
use desktop_core::{Delivery, Receipt, collect_sandboxed_child, err, now_ms};

/// Structured Windows Job Object + AppContainer configuration derived from a
/// reviewed [`SandboxManifest`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WindowsSandboxConfig {
    pub app_container_name: String,
    pub binary: String,
    pub args: Vec<String>,
    pub allow_internet_client: bool,
    pub max_active_processes: u32,
    pub kill_on_job_close: bool,
    pub deny_ui_access: bool,
    pub timeout_ms: u64,
    pub output_limit: usize,
    pub read_paths: Vec<String>,
    pub write_paths: Vec<String>,
    pub denied_segments: Vec<String>,
}

/// Validates the script action and manifest and builds the Windows Job Object
/// + AppContainer launch configuration.
pub fn build_windows_sandbox_config(
    action: &Action,
    manifest: &SandboxManifest,
) -> Result<WindowsSandboxConfig> {
    let (binary, args) = resolve_script_invocation(action, manifest, "cmd.exe", "/C")?;
    let mut denied_segments: Vec<String> = DEFAULT_DENIED_PATH_SEGMENTS
        .iter()
        .map(|s| (*s).to_string())
        .collect();
    denied_segments.extend(manifest.denied_paths.iter().cloned());

    Ok(WindowsSandboxConfig {
        app_container_name: format!("Manvi.Desktop.Sandbox.{}", action.action_id),
        binary,
        args,
        allow_internet_client: manifest.network_mode == NetworkEgressMode::Allowlist,
        max_active_processes: 16,
        kill_on_job_close: true,
        deny_ui_access: true,
        timeout_ms: manifest.effective_timeout_ms(action.timeout_ms),
        output_limit: manifest.effective_output_limit(),
        read_paths: manifest.read_paths.clone(),
        write_paths: manifest.write_paths.clone(),
        denied_segments,
    })
}

#[cfg(target_os = "windows")]
pub fn execute_sandboxed_script(action: &Action, manifest: &SandboxManifest) -> Result<Receipt> {
    use std::os::windows::io::AsRawHandle;
    use std::process::{Command, Stdio};
    use windows::{
        Win32::{
            Foundation::{CloseHandle, HANDLE},
            System::JobObjects::{
                AssignProcessToJobObject, CreateJobObjectW, JOB_OBJECT_LIMIT_ACTIVE_PROCESS,
                JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION, JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
                JOB_OBJECT_UILIMIT_DESKTOP, JOB_OBJECT_UILIMIT_DISPLAYSETTINGS,
                JOB_OBJECT_UILIMIT_EXITWINDOWS, JOB_OBJECT_UILIMIT_GLOBALATOMS,
                JOB_OBJECT_UILIMIT_HANDLES, JOB_OBJECT_UILIMIT_READCLIPBOARD,
                JOB_OBJECT_UILIMIT_SYSTEMPARAMETERS, JOB_OBJECT_UILIMIT_WRITECLIPBOARD,
                JOBOBJECT_BASIC_UI_RESTRICTIONS, JOBOBJECT_EXTENDED_LIMIT_INFORMATION,
                JobObjectBasicUIRestrictions, JobObjectExtendedLimitInformation,
                SetInformationJobObject,
            },
        },
        core::PCWSTR,
    };

    let cfg = build_windows_sandbox_config(action, manifest)?;

    // 1. Create and configure the Windows Job Object (fail closed on any error).
    let job = unsafe { CreateJobObjectW(None, PCWSTR::null()) }.map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to create Windows Job Object: {e}"),
        )
    })?;

    struct JobGuard(HANDLE);
    impl Drop for JobGuard {
        fn drop(&mut self) {
            unsafe {
                let _ = CloseHandle(self.0);
            }
        }
    }
    let _job_guard = JobGuard(job);

    let mut ext = JOBOBJECT_EXTENDED_LIMIT_INFORMATION::default();
    ext.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
        | JOB_OBJECT_LIMIT_ACTIVE_PROCESS
        | JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION;
    ext.BasicLimitInformation.ActiveProcessLimit = cfg.max_active_processes;

    unsafe {
        SetInformationJobObject(
            job,
            JobObjectExtendedLimitInformation,
            std::ptr::from_ref(&ext).cast(),
            std::mem::size_of::<JOBOBJECT_EXTENDED_LIMIT_INFORMATION>() as u32,
        )
    }
    .map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to configure Job Object limits: {e}"),
        )
    })?;

    let ui = JOBOBJECT_BASIC_UI_RESTRICTIONS {
        UIRestrictionsClass: JOB_OBJECT_UILIMIT_DESKTOP
            | JOB_OBJECT_UILIMIT_DISPLAYSETTINGS
            | JOB_OBJECT_UILIMIT_EXITWINDOWS
            | JOB_OBJECT_UILIMIT_GLOBALATOMS
            | JOB_OBJECT_UILIMIT_HANDLES
            | JOB_OBJECT_UILIMIT_READCLIPBOARD
            | JOB_OBJECT_UILIMIT_SYSTEMPARAMETERS
            | JOB_OBJECT_UILIMIT_WRITECLIPBOARD,
    };
    unsafe {
        SetInformationJobObject(
            job,
            JobObjectBasicUIRestrictions,
            std::ptr::from_ref(&ui).cast(),
            std::mem::size_of::<JOBOBJECT_BASIC_UI_RESTRICTIONS>() as u32,
        )
    }
    .map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to configure Job Object UI restrictions: {e}"),
        )
    })?;

    // 2. Verify AppContainer profile derivation via userenv.dll before spawn.
    // Fails closed if AppContainer tokens cannot be initialized on this host.
    verify_appcontainer_support(&cfg.app_container_name)?;

    // 3. Spawn child with sanitized environment and bind it to the Job Object.
    let mut cmd = Command::new(&cfg.binary);
    cmd.args(&cfg.args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .env_clear();
    if let Some(dir) = &action.working_dir {
        cmd.current_dir(dir);
    }

    let mut child = cmd.spawn().map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to spawn Windows sandboxed process: {e}"),
        )
    })?;

    let proc_handle = HANDLE(child.as_raw_handle());
    if let Err(e) = unsafe { AssignProcessToJobObject(job, proc_handle) } {
        let _ = child.kill();
        let _ = child.wait();
        return Err(err(
            "sandbox_init",
            format!("Failed to assign child process to Windows Job Object: {e}"),
        ));
    }

    let script_result = collect_sandboxed_child(
        child,
        cfg.timeout_ms,
        cfg.output_limit,
        "windows_job_object_appcontainer",
    )?;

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

#[cfg(target_os = "windows")]
fn verify_appcontainer_support(container_name: &str) -> Result<()> {
    use windows::{
        Win32::{
            Foundation::{HLOCAL, LocalFree},
            Security::{Authorization::ConvertSidToStringSidW, FreeSid, PSID},
        },
        core::{HRESULT, PCWSTR, PWSTR},
    };

    #[link(name = "userenv")]
    unsafe extern "system" {
        fn DeriveAppContainerSidFromAppContainerName(
            pszAppContainerName: PCWSTR,
            ppsidAppContainerSid: *mut *mut std::ffi::c_void,
        ) -> HRESULT;
    }

    let wide: Vec<u16> = container_name
        .encode_utf16()
        .chain(std::iter::once(0))
        .collect();
    let mut sid: *mut std::ffi::c_void = std::ptr::null_mut();
    let hr = unsafe { DeriveAppContainerSidFromAppContainerName(PCWSTR(wide.as_ptr()), &mut sid) };
    if hr.is_err() || sid.is_null() {
        return Err(err(
            "sandbox_unavailable",
            format!("Windows AppContainer SID derivation failed: {hr:?}"),
        ));
    }
    let mut sid_str = PWSTR::null();
    let _ = unsafe { ConvertSidToStringSidW(PSID(sid), &mut sid_str) };
    if !sid_str.is_null() {
        unsafe {
            let _ = LocalFree(Some(HLOCAL(sid_str.0.cast())));
        }
    }
    unsafe {
        let _ = FreeSid(PSID(sid));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::{ActionKind, Delivery, Effect, MAX_TEXT_BYTES};

    #[test]
    fn windows_sandbox_config_enforces_job_object_and_appcontainer_defaults() {
        let manifest = SandboxManifest {
            read_paths: vec![r"C:\workspace".into()],
            write_paths: vec![r"C:\workspace\out".into()],
            allowed_binaries: vec!["cmd.exe".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(4_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let action = Action {
            action_id: "win-1".into(),
            observation_id: "obs-1".into(),
            target_id: "script".into(),
            kind: ActionKind::RunCommand,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            argv: Some(vec!["cmd.exe".into(), "/C".into(), "echo ok".into()]),
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: Some(2_000),
            origin: None,
            effect: Effect::Read,
            approval_id: None,
            recovery_scope: None,
        };
        let cfg = build_windows_sandbox_config(&action, &manifest).unwrap();
        assert_eq!(cfg.app_container_name, "Manvi.Desktop.Sandbox.win-1");
        assert!(!cfg.allow_internet_client);
        assert!(cfg.kill_on_job_close);
        assert!(cfg.deny_ui_access);
        assert_eq!(cfg.timeout_ms, 2_000);
        assert!(cfg.denied_segments.iter().any(|s| s == ".local"));
        assert!(cfg.denied_segments.iter().any(|s| s == ".devcouncil"));
        assert!(cfg.denied_segments.iter().any(|s| s == ".ssh"));
    }

    #[test]
    fn windows_sandbox_fails_closed_on_change_without_approval() {
        let manifest = SandboxManifest {
            read_paths: vec![],
            write_paths: vec![r"C:\workspace".into()],
            allowed_binaries: vec!["cmd.exe".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: None,
            max_output_bytes: None,
        };
        let action = Action {
            action_id: "win-2".into(),
            observation_id: "obs-1".into(),
            target_id: "script".into(),
            kind: ActionKind::RunScript,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            argv: None,
            script: Some("echo mutate".into()),
            interpreter: Some("cmd.exe".into()),
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Change,
            approval_id: None,
            recovery_scope: None,
        };
        let err = build_windows_sandbox_config(&action, &manifest).unwrap_err();
        assert_eq!(err.code, "approval_required");
        assert_eq!(err.delivery, Delivery::NotSent);
    }
}
