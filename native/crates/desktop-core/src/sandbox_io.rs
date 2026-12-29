use crate::{
    Action, ActionKind, DesktopError, MAX_TEXT_BYTES, Result, SandboxManifest, SandboxViolation,
    ScriptExecutionResult, err, sha256_hex,
};
use sha2::{Digest, Sha256};
use std::{
    io::Read,
    process::Child,
    thread,
    time::{Duration, Instant},
};

pub struct StreamCapture {
    pub sha256: String,
    pub total_bytes: usize,
    pub truncated: bool,
    pub preview: Option<String>,
}

/// Streams all bytes from a child pipe, computing a full SHA-256 digest while
/// capping retained preview text at `limit` (at most [`MAX_TEXT_BYTES`]).
/// Also enforces a hard read ceiling (`16 MiB`) so a runaway child cannot cause
/// unbounded CPU/memory work.
pub fn capture_bounded_stream<R: Read>(mut reader: R, limit: usize) -> StreamCapture {
    const HARD_READ_CEILING: usize = 16 * 1024 * 1024;
    let preview_cap = limit.clamp(1, MAX_TEXT_BYTES);
    let mut hasher = Sha256::new();
    let mut preview = Vec::with_capacity(preview_cap.min(4096));
    let mut total_bytes: usize = 0;
    let mut truncated = false;
    let mut buf = [0u8; 4096];

    loop {
        match reader.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => {
                let slice = &buf[..n];
                hasher.update(slice);
                if preview.len() < preview_cap {
                    let take = (preview_cap - preview.len()).min(n);
                    preview.extend_from_slice(&slice[..take]);
                    if take < n {
                        truncated = true;
                    }
                } else {
                    truncated = true;
                }
                total_bytes = total_bytes.saturating_add(n);
                if total_bytes >= HARD_READ_CEILING {
                    truncated = true;
                    break;
                }
            }
            Err(_) => break,
        }
    }

    const HEX: &[u8; 16] = b"0123456789abcdef";
    let digest = hasher.finalize();
    let mut sha = String::with_capacity(64);
    for &byte in digest.iter() {
        sha.push(char::from(HEX[usize::from(byte >> 4)]));
        sha.push(char::from(HEX[usize::from(byte & 0x0f)]));
    }

    let preview_str = if preview.is_empty() {
        None
    } else {
        Some(String::from_utf8_lossy(&preview).into_owned())
    };

    StreamCapture {
        sha256: sha,
        total_bytes,
        truncated,
        preview: preview_str,
    }
}

/// Resolves a validated script [`Action`] into `(executable, args)` and checks
/// the executable against [`SandboxManifest::is_binary_allowed`].
pub fn resolve_script_invocation(
    action: &Action,
    manifest: &SandboxManifest,
    default_shell: &str,
    default_shell_flag: &str,
) -> Result<(String, Vec<String>)> {
    action.validate_dispatch()?;
    manifest.validate()?;
    if let Some(dir) = &action.working_dir
        && manifest.is_path_denied(dir)
    {
        return Err(err(
            "sandbox_denied",
            "Script working directory is denied by sandbox manifest",
        ));
    }

    let (binary, args) = match action.kind {
        ActionKind::RunCommand => {
            let argv = action
                .argv
                .as_ref()
                .ok_or_else(|| err("invalid_action", "run_command requires argv"))?;
            (argv[0].clone(), argv[1..].to_vec())
        }
        ActionKind::RunScript => {
            let body = action
                .script
                .as_ref()
                .ok_or_else(|| err("invalid_action", "run_script requires script"))?;
            let interp = action
                .interpreter
                .as_deref()
                .unwrap_or(default_shell)
                .to_string();
            let flag = match std::path::Path::new(&interp)
                .file_name()
                .and_then(|s| s.to_str())
            {
                Some("osascript") => "-e",
                Some("python" | "python3") => "-c",
                Some("node" | "bun") => "-e",
                Some("powershell" | "pwsh") => "-Command",
                Some("cmd" | "cmd.exe") => "/C",
                _ => default_shell_flag,
            };
            (interp, vec![flag.to_string(), body.clone()])
        }
        ActionKind::EvalBrowserScript => {
            let body = action
                .script
                .as_ref()
                .ok_or_else(|| err("invalid_action", "eval_browser_script requires script"))?;
            let interp = action
                .interpreter
                .as_deref()
                .unwrap_or(default_shell)
                .to_string();
            let flag = match std::path::Path::new(&interp)
                .file_name()
                .and_then(|s| s.to_str())
            {
                Some("osascript") => "-e",
                Some("node" | "bun" | "deno") => "-e",
                _ => default_shell_flag,
            };
            (interp, vec![flag.to_string(), body.clone()])
        }
        _ => {
            return Err(err(
                "invalid_action",
                "Action is not a sandboxed script action",
            ));
        }
    };

    if manifest.is_path_denied(&binary) {
        return Err(err(
            "sandbox_denied",
            "Requested binary is denied by sandbox policy",
        ));
    }
    if !manifest.is_binary_allowed(&binary) {
        return Err(err(
            "sandbox_binary_denied",
            format!("Binary {binary} is not in sandbox allowed_binaries"),
        ));
    }
    Ok((binary, args))
}

/// Inspects child exit status and stderr preview for kernel sandbox denials.
pub fn detect_sandbox_violations(
    exit_code: i32,
    stderr_preview: Option<&str>,
    timed_out: bool,
) -> Vec<SandboxViolation> {
    let mut violations = Vec::new();
    if timed_out {
        violations.push(SandboxViolation {
            kind: "timeout".into(),
            target: "wall_clock".into(),
            message: "Sandboxed script exceeded wall-clock timeout".into(),
        });
    }
    if exit_code == 159 || exit_code == -31 {
        violations.push(SandboxViolation {
            kind: "seccomp_syscall".into(),
            target: "SIGSYS".into(),
            message: "Kernel terminated process with SIGSYS under seccomp policy".into(),
        });
    }
    if let Some(stderr) = stderr_preview {
        let lower = stderr.to_ascii_lowercase();
        if lower.contains("permission denied")
            || lower.contains("operation not permitted")
            || lower.contains("access is denied")
            || lower.contains("eacces")
            || lower.contains("eperm")
        {
            violations.push(SandboxViolation {
                kind: "filesystem_or_syscall_denied".into(),
                target: "sandbox_boundary".into(),
                message: "Kernel denied access at OS sandbox boundary".into(),
            });
        } else if lower.contains("read-only file system") || lower.contains("erofs") {
            violations.push(SandboxViolation {
                kind: "filesystem_write_denied".into(),
                target: "read_only_mount".into(),
                message: "Kernel denied write to read-only sandbox path".into(),
            });
        } else if exit_code != 0
            && (lower.contains("no such file or directory")
                || lower.contains("cannot access")
                || lower.contains("cannot open"))
        {
            violations.push(SandboxViolation {
                kind: "filesystem_out_of_scope".into(),
                target: "mount_namespace".into(),
                message: "Path is inaccessible outside allowed sandbox roots".into(),
            });
        }
        if lower.contains("network is unreachable")
            || lower.contains("address family not supported")
            || lower.contains("could not resolve host")
        {
            violations.push(SandboxViolation {
                kind: "network_egress_denied".into(),
                target: "network_namespace".into(),
                message: "Network egress blocked by OS sandbox".into(),
            });
        }
    }
    violations
}

/// Waits for a spawned sandboxed child with strict wall-clock timeout and
/// bounded stdout/stderr streaming.
pub fn collect_sandboxed_child(
    mut child: Child,
    timeout_ms: u64,
    output_limit: usize,
    backend: &str,
) -> Result<ScriptExecutionResult> {
    let started = Instant::now();
    let stdout = child.stdout.take();
    let stderr = child.stderr.take();

    let out_handle = thread::spawn(move || match stdout {
        Some(r) => capture_bounded_stream(r, output_limit),
        None => StreamCapture {
            sha256: sha256_hex(b""),
            total_bytes: 0,
            truncated: false,
            preview: None,
        },
    });
    let err_handle = thread::spawn(move || match stderr {
        Some(r) => capture_bounded_stream(r, output_limit),
        None => StreamCapture {
            sha256: sha256_hex(b""),
            total_bytes: 0,
            truncated: false,
            preview: None,
        },
    });

    let deadline = Duration::from_millis(timeout_ms);
    let mut timed_out = false;
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) => {
                if started.elapsed() >= deadline {
                    timed_out = true;
                    let _ = child.kill();
                    let _ = child.wait();
                    break None;
                }
                thread::sleep(Duration::from_millis(10));
            }
            Err(e) => {
                let _ = child.kill();
                let _ = child.wait();
                return Err(DesktopError::new("sandbox_exec", e.to_string()));
            }
        }
    };

    let out = out_handle.join().unwrap_or_else(|_| StreamCapture {
        sha256: sha256_hex(b""),
        total_bytes: 0,
        truncated: false,
        preview: None,
    });
    let err_cap = err_handle.join().unwrap_or_else(|_| StreamCapture {
        sha256: sha256_hex(b""),
        total_bytes: 0,
        truncated: false,
        preview: None,
    });

    let exit_code = if timed_out {
        -1
    } else if let Some(s) = status {
        s.code().unwrap_or(-1)
    } else {
        -1
    };

    let violations = detect_sandbox_violations(exit_code, err_cap.preview.as_deref(), timed_out);

    Ok(ScriptExecutionResult {
        exit_code,
        stdout_sha256: out.sha256,
        stdout_bytes: out.total_bytes,
        stdout_truncated: out.truncated,
        stdout_preview: out.preview,
        stderr_sha256: err_cap.sha256,
        stderr_bytes: err_cap.total_bytes,
        stderr_truncated: err_cap.truncated,
        stderr_preview: err_cap.preview,
        timed_out,
        duration_ms: started.elapsed().as_millis().min(u128::from(u64::MAX)) as u64,
        sandbox_backend: backend.into(),
        violations,
    })
}
