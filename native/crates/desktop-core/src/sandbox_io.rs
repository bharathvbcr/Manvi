//! Starting, bounding and reading a sandboxed script. The platform crates add
//! the sandbox itself.
use crate::{Action, ActionKind, Result, SandboxManifest, err};
#[cfg(unix)]
pub use unix::{SandboxedChild, supervise};

/// The program and arguments of a script action, checked against the manifest.
/// Nothing is guessed: an interpreter whose way of taking a program is not known
/// here is refused.
pub fn resolve_script_invocation(
    action: &Action,
    manifest: &SandboxManifest,
    default_shell: &str,
) -> Result<(String, Vec<String>)> {
    action.validate()?;
    manifest.validate()?;
    if action
        .working_dir
        .as_deref()
        .is_some_and(|dir| manifest.is_path_denied(dir))
    {
        return Err(err(
            "sandbox_denied",
            "Script working directory is denied by sandbox manifest",
        ));
    }
    let missing = || err("invalid_action", "Action is not a complete script action");
    let (binary, args) = if matches!(action.kind, ActionKind::RunCommand) {
        let (binary, args) = action
            .argv
            .as_deref()
            .and_then(<[String]>::split_first)
            .ok_or_else(missing)?;
        (binary.clone(), args.to_vec())
    } else {
        let body = action.script.as_deref().ok_or_else(missing)?;
        let browser = matches!(action.kind, ActionKind::EvalBrowserScript);
        let interpreter = match action.interpreter.as_deref() {
            Some(interpreter) => interpreter,
            // A shell would run JavaScript as shell commands.
            None if browser => {
                return Err(err(
                    "invalid_action",
                    "eval_browser_script requires a JavaScript interpreter",
                ));
            }
            None => default_shell,
        };
        let name = interpreter.rsplit(['/', '\\']).next().unwrap_or_default();
        let flags: &[&str] = match (name, browser) {
            ("node" | "bun", _) => &["-e"],
            ("deno", _) => &["eval"],
            ("osascript", true) => &["-l", "JavaScript", "-e"],
            ("osascript" | "perl" | "ruby", false) => &["-e"],
            ("sh" | "bash" | "zsh" | "dash" | "ksh" | "python" | "python3", false) => &["-c"],
            ("powershell" | "powershell.exe" | "pwsh" | "pwsh.exe", false) => &["-Command"],
            ("cmd" | "cmd.exe", false) => &["/C"],
            _ => {
                return Err(err(
                    "invalid_action",
                    "Interpreter is not supported for this script action",
                ));
            }
        };
        let args = flags.iter().copied().chain([body]).map(String::from);
        (interpreter.to_string(), args.collect())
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

#[cfg(unix)]
mod unix {
    use crate::{
        Action, Delivery, DesktopError, MAX_TEXT_BYTES, Receipt, Result, SandboxManifest,
        SandboxViolation, ScriptExecutionResult, err, now_ms,
    };
    use sha2::{Digest, Sha256};
    use std::{
        io::{self, PipeWriter, Read},
        os::{fd::AsRawFd, unix::process::CommandExt},
        process::{Child, Command, Stdio},
        sync::mpsc,
        thread,
        time::{Duration, Instant},
    };

    /// How long output may still arrive after every process is gone.
    const DRAIN_TIMEOUT: Duration = Duration::from_secs(2);

    struct StreamCapture {
        sha256: String,
        total_bytes: usize,
        truncated: bool,
        preview: Option<String>,
    }

    /// Streams all bytes from a child pipe, computing a full SHA-256 digest while
    /// capping retained preview text at `limit` (at most [`MAX_TEXT_BYTES`]).
    /// Also enforces a hard read ceiling (`16 MiB`) so a runaway child cannot cause
    /// unbounded CPU/memory work.
    fn capture_bounded_stream<R: Read>(mut reader: R, limit: usize) -> StreamCapture {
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

        let digest = hasher.finalize();
        let sha = digest.iter().map(|byte| format!("{byte:02x}")).collect();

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

    /// Inspects child exit status and stderr preview for kernel sandbox denials.
    fn detect_sandbox_violations(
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

    /// A script and everything it started. All of it ends with this value, or
    /// with the process that holds it, however that ends.
    pub struct SandboxedChild {
        child: Child,
        alive: Option<PipeWriter>,
        started: Instant,
    }

    /// Prepares `command` to run under a supervisor: a process between us and
    /// the script that waits for the script and for us, and ends the script's
    /// process group when either is gone. The returned function starts it.
    ///
    /// Call it after the hooks that must also apply to the supervisor, and before
    /// those that apply to the script alone.
    pub fn supervise(
        command: &mut Command,
    ) -> Result<impl FnOnce(&mut Command) -> io::Result<SandboxedChild> + use<>> {
        let (watch, alive) =
            io::pipe().map_err(|e| DesktopError::new("sandbox_init", e.to_string()))?;
        command
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        let fd = watch.as_raw_fd();
        // SAFETY: the hook makes only async-signal-safe calls.
        unsafe {
            command.pre_exec(move || {
                // Away from our terminal and our process group.
                if libc::setsid() < 0 {
                    return Err(io::Error::last_os_error());
                }
                match libc::fork() {
                    -1 => Err(io::Error::last_os_error()),
                    0 => {
                        if libc::setpgid(0, 0) != 0 {
                            return Err(io::Error::last_os_error());
                        }
                        Ok(())
                    }
                    script => watch_script(script, fd),
                }
            });
        }
        Ok(move |command: &mut Command| {
            let started = Instant::now();
            let child = command.spawn()?;
            drop(watch);
            Ok(SandboxedChild {
                child,
                alive: Some(alive),
                started,
            })
        })
    }

    /// The supervisor. It must not hold any descriptor of ours open: the end of
    /// the script's output and of its start-up errors is their being closed.
    unsafe fn watch_script(script: libc::pid_t, alive: libc::c_int) -> ! {
        unsafe {
            let limit = libc::getdtablesize().clamp(256, 65_536);
            for fd in (0..limit).filter(|fd| *fd != alive) {
                libc::close(fd);
            }
            let mut status = 0;
            loop {
                let ended = libc::waitpid(script, &mut status, libc::WNOHANG);
                let mut poll = libc::pollfd {
                    fd: alive,
                    events: libc::POLLIN,
                    revents: 0,
                };
                // Nothing is ever written: readiness of any kind is the end.
                if ended != 0 || libc::poll(&mut poll, 1, 10) > 0 {
                    // Also the direct call: the group may not exist yet.
                    libc::kill(-script, libc::SIGKILL);
                    if ended == 0 {
                        libc::kill(script, libc::SIGKILL);
                        libc::waitpid(script, &mut status, 0);
                    }
                    libc::_exit(if libc::WIFSIGNALED(status) {
                        128 + libc::WTERMSIG(status)
                    } else {
                        libc::WEXITSTATUS(status)
                    });
                }
            }
        }
    }

    impl SandboxedChild {
        /// Waits within the limits of the manifest and describes what happened.
        pub fn finish(
            mut self,
            action: &Action,
            manifest: &SandboxManifest,
            backend: &str,
        ) -> Result<Receipt> {
            let limit = manifest.effective_output_limit();
            let deadline = Duration::from_millis(manifest.effective_timeout_ms(action.timeout_ms));
            let stdout = drain(self.child.stdout.take(), limit);
            let stderr = drain(self.child.stderr.take(), limit);
            let failed =
                |e: io::Error| DesktopError::new("sandbox_exec", e.to_string()).uncertain();
            let timed_out = loop {
                if self.child.try_wait().map_err(failed)?.is_some() {
                    break false;
                }
                if self.started.elapsed() >= deadline {
                    break true;
                }
                thread::sleep(Duration::from_millis(5));
            };
            self.alive = None;
            let status = self.child.wait().map_err(failed)?;
            let read = |stream: mpsc::Receiver<StreamCapture>| {
                stream.recv_timeout(DRAIN_TIMEOUT).map_err(|_| {
                    err("sandbox_exec", "Script output did not end with the script").uncertain()
                })
            };
            let (stdout, stderr) = (read(stdout)?, read(stderr)?);
            let exit_code = status.code().filter(|_| !timed_out).unwrap_or(-1);
            let violations =
                detect_sandbox_violations(exit_code, stderr.preview.as_deref(), timed_out);
            Ok(Receipt {
                action_id: action.action_id.clone(),
                delivery: Delivery::Sent,
                dispatched_at_ms: now_ms(),
                verified: exit_code == 0 && violations.is_empty(),
                pointer_motion: false,
                input_stamp: None,
                timings: None,
                script_result: Some(ScriptExecutionResult {
                    exit_code,
                    stdout_sha256: stdout.sha256,
                    stdout_bytes: stdout.total_bytes,
                    stdout_truncated: stdout.truncated,
                    stdout_preview: stdout.preview,
                    stderr_sha256: stderr.sha256,
                    stderr_bytes: stderr.total_bytes,
                    stderr_truncated: stderr.truncated,
                    stderr_preview: stderr.preview,
                    timed_out,
                    duration_ms: u64::try_from(self.started.elapsed().as_millis())
                        .unwrap_or(u64::MAX),
                    sandbox_backend: backend.into(),
                    violations,
                }),
                readback: None,
            })
        }
    }

    impl Drop for SandboxedChild {
        fn drop(&mut self) {
            self.alive = None;
            let _ = self.child.wait();
        }
    }

    fn drain(
        stream: Option<impl Read + Send + 'static>,
        limit: usize,
    ) -> mpsc::Receiver<StreamCapture> {
        let (tx, rx) = mpsc::sync_channel(1);
        if let Some(stream) = stream {
            thread::spawn(move || tx.send(capture_bounded_stream(stream, limit)));
        }
        rx
    }

    #[cfg(test)]
    mod tests {
        use super::*;

        fn run(script: &str, timeout_ms: u64) -> (ScriptExecutionResult, Duration) {
            let action: Action = serde_json::from_value(serde_json::json!({
                "action_id": "a", "observation_id": "o", "target_id": "t",
                "kind": "run_script", "script": script, "effect": "read",
                "timeout_ms": timeout_ms,
            }))
            .unwrap();
            let mut command = Command::new("/bin/sh");
            command.args(["-c", script]);
            let start = supervise(&mut command).unwrap();
            let child = start(&mut command).unwrap();
            let started = Instant::now();
            let receipt = child
                .finish(&action, &SandboxManifest::default(), "none")
                .unwrap();
            (receipt.script_result.unwrap(), started.elapsed())
        }

        #[test]
        fn exit_status_and_output_pass_through_the_supervisor() {
            let (result, _) = run("printf out; printf err >&2; exit 7", 3_000);
            assert_eq!(result.exit_code, 7);
            assert_eq!(result.stdout_preview.as_deref(), Some("out"));
            assert_eq!(result.stderr_preview.as_deref(), Some("err"));
            assert_eq!(run("kill -9 $$", 3_000).0.exit_code, 128 + 9);
        }

        #[test]
        fn a_timeout_ends_what_the_script_started_and_so_does_its_exit() {
            // Both leave a process that holds the output open.
            let (result, took) = run("sleep 30 & sleep 30; true", 200);
            assert!(
                result.timed_out && took < Duration::from_secs(3),
                "{took:?}"
            );
            let (result, took) = run("sleep 30 & echo done", 5_000);
            assert!(
                !result.timed_out && took < Duration::from_secs(3),
                "{took:?}"
            );
            assert_eq!(result.stdout_preview.as_deref(), Some("done\n"));
        }

        #[test]
        fn a_program_that_cannot_start_is_an_error_of_the_start() {
            let mut command = Command::new("/nonexistent/program");
            let start = supervise(&mut command).unwrap();
            assert_eq!(
                start(&mut command).err().unwrap().kind(),
                io::ErrorKind::NotFound
            );
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn invocation(kind: &str, interpreter: Option<&str>) -> Result<(String, Vec<String>)> {
        let action: Action = serde_json::from_value(serde_json::json!({
            "action_id": "a", "observation_id": "o", "target_id": "t", "kind": kind,
            "script": "document.title", "interpreter": interpreter, "effect": "read",
        }))
        .unwrap();
        let manifest = SandboxManifest {
            allowed_binaries: ["sh", "node", "osascript", "awk"].map(String::from).into(),
            ..SandboxManifest::default()
        };
        resolve_script_invocation(&action, &manifest, "/bin/sh")
    }

    #[test]
    fn a_browser_script_never_reaches_a_shell() {
        for interpreter in [None, Some("/bin/sh"), Some("sh")] {
            assert_eq!(
                invocation("eval_browser_script", interpreter)
                    .unwrap_err()
                    .code,
                "invalid_action"
            );
        }
        let (_, args) = invocation("eval_browser_script", Some("osascript")).unwrap();
        assert_eq!(args, ["-l", "JavaScript", "-e", "document.title"]);
    }

    #[test]
    fn a_script_runs_only_in_an_interpreter_that_is_known_and_allowed() {
        assert_eq!(invocation("run_script", None).unwrap().1[0], "-c");
        assert_eq!(
            invocation("run_script", Some("awk")).unwrap_err().code,
            "invalid_action"
        );
        assert_eq!(
            invocation("run_script", Some("/tmp/sh")).unwrap_err().code,
            "sandbox_binary_denied"
        );
    }
}
