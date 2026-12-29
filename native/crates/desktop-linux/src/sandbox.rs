//! Linux OS-native sandbox executor using user/mount/network namespaces
//! (`unshare` + `pivot_root`) and classic BPF `seccomp` filters.
//!
//! Fails closed if the host kernel refuses namespace creation, mount isolation,
//! or seccomp filter installation — never falls back to unsandboxed execution.

use desktop_core::{
    Action, Delivery, NetworkEgressMode, Receipt, Result, SandboxManifest, collect_sandboxed_child,
    err, now_ms, resolve_script_invocation,
};
use std::{
    ffi::CString,
    fs, io,
    os::unix::ffi::OsStrExt,
    os::unix::process::CommandExt,
    path::{Path, PathBuf},
    process::{Command, Stdio},
};

const SECCOMP_MODE_FILTER: libc::c_ulong = 2;
const SECCOMP_RET_ALLOW: u32 = 0x7fff_0000;
const SECCOMP_RET_ERRNO: u32 = 0x0005_0000;
const BPF_LD: u16 = 0x00;
const BPF_JMP: u16 = 0x05;
const BPF_RET: u16 = 0x06;
const BPF_W: u16 = 0x00;
const BPF_ABS: u16 = 0x20;
const BPF_JEQ: u16 = 0x10;
const BPF_K: u16 = 0x00;

const SECCOMP_DATA_OFFSET_NR: u32 = 0;
const SECCOMP_DATA_OFFSET_ARCH: u32 = 4;

#[repr(C)]
#[derive(Clone, Copy)]
struct SockFilter {
    code: u16,
    jt: u8,
    jf: u8,
    k: u32,
}

#[repr(C)]
struct SockFprog {
    len: u16,
    filter: *const SockFilter,
}

#[cfg(target_arch = "x86_64")]
const AUDIT_ARCH_NATIVE: u32 = 0xc000_003e;
#[cfg(target_arch = "aarch64")]
const AUDIT_ARCH_NATIVE: u32 = 0xc000_00b7;

#[cfg(target_arch = "x86_64")]
const BLOCKED_SYSCALLS_BASE: &[u32] = &[
    101, // ptrace
    165, // mount
    166, // umount2
    155, // pivot_root
    272, // unshare
    308, // setns
    321, // bpf
    246, // kexec_load
    175, // init_module
    313, // finit_module
    169, // reboot
    425, // io_uring_setup
    426, // io_uring_enter
    427, // io_uring_register
];

#[cfg(target_arch = "aarch64")]
const BLOCKED_SYSCALLS_BASE: &[u32] = &[
    117, // ptrace
    40,  // mount
    39,  // umount2
    41,  // pivot_root
    97,  // unshare
    268, // setns
    280, // bpf
    104, // kexec_load
    105, // init_module
    273, // finit_module
    142, // reboot
    425, // io_uring_setup
    426, // io_uring_enter
    427, // io_uring_register
];

#[cfg(target_arch = "x86_64")]
const SYS_SOCKET_NR: u32 = 41;
#[cfg(target_arch = "aarch64")]
const SYS_SOCKET_NR: u32 = 198;

fn build_seccomp_filter(deny_network: bool) -> Result<Vec<SockFilter>> {
    #[cfg(not(any(target_arch = "x86_64", target_arch = "aarch64")))]
    {
        let _ = deny_network;
        return Err(err(
            "sandbox_unsupported",
            "Seccomp BPF filter is not supported on this CPU architecture",
        ));
    }

    #[cfg(any(target_arch = "x86_64", target_arch = "aarch64"))]
    {
        let mut denied: Vec<u32> = BLOCKED_SYSCALLS_BASE.to_vec();
        if deny_network {
            denied.push(SYS_SOCKET_NR);
        }

        let ld_w = BPF_LD | BPF_W | BPF_ABS;
        let jeq_k = BPF_JMP | BPF_JEQ | BPF_K;
        let ret_k = BPF_RET | BPF_K;
        let deny_op = SECCOMP_RET_ERRNO | (libc::EACCES as u32);

        // Layout:
        // [0] LD arch
        // [1] JEQ native -> next, else -> DENY (index = 3 + denied.len() + 1)
        // [2] LD nr
        // [3..3+N] JEQ syscall -> DENY, else -> next
        // [3+N] RET ALLOW
        // [3+N+1] RET ERRNO(EACCES)
        let n = denied.len();
        let deny_idx = 3 + n + 1;
        let mut prog = Vec::with_capacity(deny_idx + 1);
        prog.push(SockFilter {
            code: ld_w,
            jt: 0,
            jf: 0,
            k: SECCOMP_DATA_OFFSET_ARCH,
        });
        prog.push(SockFilter {
            code: jeq_k,
            jt: 0,
            jf: u8::try_from(deny_idx - 2)
                .map_err(|_| err("sandbox_init", "Seccomp filter jump overflow"))?,
            k: AUDIT_ARCH_NATIVE,
        });
        prog.push(SockFilter {
            code: ld_w,
            jt: 0,
            jf: 0,
            k: SECCOMP_DATA_OFFSET_NR,
        });
        for (i, nr) in denied.iter().enumerate() {
            let cur_idx = 3 + i;
            let jump_to_deny = u8::try_from(deny_idx - cur_idx - 1)
                .map_err(|_| err("sandbox_init", "Seccomp filter jump overflow"))?;
            prog.push(SockFilter {
                code: jeq_k,
                jt: jump_to_deny,
                jf: 0,
                k: *nr,
            });
        }
        prog.push(SockFilter {
            code: ret_k,
            jt: 0,
            jf: 0,
            k: SECCOMP_RET_ALLOW,
        });
        prog.push(SockFilter {
            code: ret_k,
            jt: 0,
            jf: 0,
            k: deny_op,
        });
        Ok(prog)
    }
}

fn cstring_path(p: &Path) -> io::Result<CString> {
    CString::new(p.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in path"))
}

fn statvfs_flags(path: &CString) -> libc::c_ulong {
    let mut vfs: libc::statvfs = unsafe { std::mem::zeroed() };
    let rc = unsafe { libc::statvfs(path.as_ptr(), &mut vfs) };
    if rc == 0 {
        // Preserve flags the kernel requires when remounting inside a user namespace.
        vfs.f_flag
            & (libc::MS_NOSUID
                | libc::MS_NODEV
                | libc::MS_NOEXEC
                | libc::MS_NOATIME
                | libc::MS_NODIRATIME
                | libc::MS_RELATIME)
    } else {
        0
    }
}

fn bind_mount(src: &Path, dst: &Path, read_only: bool) -> io::Result<()> {
    let meta = fs::metadata(src)?;
    if meta.is_dir() {
        fs::create_dir_all(dst)?;
    } else {
        if let Some(parent) = dst.parent() {
            fs::create_dir_all(parent)?;
        }
        if !dst.exists() {
            let _ = fs::OpenOptions::new()
                .create(true)
                .write(true)
                .truncate(false)
                .open(dst)?;
        }
    }
    let c_src = cstring_path(src)?;
    let c_dst = cstring_path(dst)?;
    let rc = unsafe {
        libc::mount(
            c_src.as_ptr(),
            c_dst.as_ptr(),
            std::ptr::null(),
            libc::MS_BIND | libc::MS_REC,
            std::ptr::null(),
        )
    };
    if rc != 0 {
        return Err(io::Error::last_os_error());
    }
    if read_only {
        let preserved = statvfs_flags(&c_dst);
        let ro_flags = libc::MS_BIND | libc::MS_REMOUNT | libc::MS_RDONLY | preserved;
        let rc = unsafe {
            libc::mount(
                std::ptr::null(),
                c_dst.as_ptr(),
                std::ptr::null(),
                ro_flags,
                std::ptr::null(),
            )
        };
        if rc != 0 {
            return Err(io::Error::last_os_error());
        }
    }
    Ok(())
}

fn mask_denied_entry(target: &Path, is_dir: bool) -> io::Result<()> {
    let c_target = cstring_path(target)?;
    if is_dir {
        let fs_type = CString::new("tmpfs").unwrap();
        let opts = CString::new("size=4k,mode=0000").unwrap();
        let rc = unsafe {
            libc::mount(
                fs_type.as_ptr(),
                c_target.as_ptr(),
                fs_type.as_ptr(),
                libc::MS_RDONLY | libc::MS_NOSUID | libc::MS_NODEV | libc::MS_NOEXEC,
                opts.as_ptr().cast(),
            )
        };
        if rc != 0 {
            return Err(io::Error::last_os_error());
        }
    } else {
        let c_null = CString::new("/dev/null").unwrap();
        let rc = unsafe {
            libc::mount(
                c_null.as_ptr(),
                c_target.as_ptr(),
                std::ptr::null(),
                libc::MS_BIND,
                std::ptr::null(),
            )
        };
        if rc != 0 {
            return Err(io::Error::last_os_error());
        }
        let preserved = statvfs_flags(&c_target);
        let _ = unsafe {
            libc::mount(
                std::ptr::null(),
                c_target.as_ptr(),
                std::ptr::null(),
                libc::MS_BIND | libc::MS_REMOUNT | libc::MS_RDONLY | preserved,
                std::ptr::null(),
            )
        };
    }
    Ok(())
}

/// Collects concrete paths inside `root` that match default or explicit denied
/// segments so they can be masked inside the mount namespace.
fn find_denied_descendants(
    root: &Path,
    manifest: &SandboxManifest,
    depth: usize,
    out: &mut Vec<(PathBuf, bool)>,
) {
    if depth > 6 || out.len() >= 128 {
        return;
    }
    let Ok(entries) = fs::read_dir(root) else {
        return;
    };
    for entry in entries.flatten() {
        let path = entry.path();
        let Ok(ft) = entry.file_type() else {
            continue;
        };
        let is_dir = ft.is_dir();
        if let Some(s) = path.to_str()
            && manifest.is_path_denied(s)
        {
            out.push((path, is_dir));
            continue;
        }
        if is_dir && !ft.is_symlink() {
            find_denied_descendants(&path, manifest, depth + 1, out);
        }
    }
}

struct TempDirGuard(PathBuf);
impl Drop for TempDirGuard {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

/// Executes a validated script [`Action`] inside a Linux user + mount (+ net)
/// namespace with `pivot_root` filesystem containment and a classic BPF
/// `seccomp` filter. Fails closed if any kernel sandbox primitive fails.
pub fn execute_sandboxed_script(action: &Action, manifest: &SandboxManifest) -> Result<Receipt> {
    let (binary, args) = resolve_script_invocation(action, manifest, "/bin/sh", "-c")?;
    let deny_network = manifest.network_mode == NetworkEgressMode::DenyAll;
    let seccomp_prog = build_seccomp_filter(deny_network)?;

    let timeout_ms = manifest.effective_timeout_ms(action.timeout_ms);
    let output_limit = manifest.effective_output_limit();

    // Pre-resolve canonical paths and denied descendants before fork().
    let mut ro_mounts: Vec<PathBuf> = Vec::new();
    for p in &manifest.read_paths {
        let pb = PathBuf::from(p);
        if pb.exists() {
            let canon = fs::canonicalize(&pb).unwrap_or(pb);
            ro_mounts.push(canon);
        }
    }
    let mut rw_mounts: Vec<PathBuf> = Vec::new();
    for p in &manifest.write_paths {
        let pb = PathBuf::from(p);
        if pb.exists() {
            let canon = fs::canonicalize(&pb).unwrap_or(pb);
            rw_mounts.push(canon);
        }
    }
    let mut masked_paths: Vec<(PathBuf, bool)> = Vec::new();
    for root in ro_mounts.iter().chain(rw_mounts.iter()) {
        if root.is_dir() {
            find_denied_descendants(root, manifest, 0, &mut masked_paths);
        }
    }

    // Create a private staging directory for the isolated rootfs.
    let stage_root =
        std::env::temp_dir().join(format!("manvi-sandbox-{}-{}", std::process::id(), now_ms()));
    fs::create_dir_all(&stage_root).map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to create sandbox root: {e}"),
        )
    })?;
    let _guard = TempDirGuard(stage_root.clone());

    let uid = unsafe { libc::getuid() };
    let gid = unsafe { libc::getgid() };
    let working_dir = action.working_dir.clone();

    let mut cmd = Command::new(&binary);
    cmd.args(&args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .env_clear()
        .env("PATH", "/usr/local/bin:/usr/bin:/bin")
        .env("LC_ALL", "C")
        .env("HOME", "/nonexistent");

    // SAFETY: `pre_exec` runs in the forked child before `execve`. All
    // structures used inside are pre-allocated and do not rely on parent locks
    // after fork. Any failure returns an Err, aborting spawn before exec.
    unsafe {
        cmd.pre_exec(move || {
            let mut flags = libc::CLONE_NEWUSER | libc::CLONE_NEWNS;
            if deny_network {
                flags |= libc::CLONE_NEWNET;
            }
            if libc::unshare(flags) != 0 {
                return Err(io::Error::last_os_error());
            }

            // Map current uid/gid inside the user namespace.
            let _ = fs::write("/proc/self/setgroups", "deny\n");
            fs::write("/proc/self/uid_map", format!("0 {uid} 1\n"))?;
            fs::write("/proc/self/gid_map", format!("0 {gid} 1\n"))?;

            // Make mount propagation private so mounts never escape the namespace.
            let c_slash = CString::new("/").unwrap();
            if libc::mount(
                std::ptr::null(),
                c_slash.as_ptr(),
                std::ptr::null(),
                libc::MS_REC | libc::MS_PRIVATE,
                std::ptr::null(),
            ) != 0
            {
                return Err(io::Error::last_os_error());
            }

            // Mount a fresh tmpfs at stage_root as our isolated root filesystem.
            let c_stage = cstring_path(&stage_root)?;
            let fs_type = CString::new("tmpfs").unwrap();
            let opts = CString::new("size=16m,mode=0755").unwrap();
            if libc::mount(
                fs_type.as_ptr(),
                c_stage.as_ptr(),
                fs_type.as_ptr(),
                libc::MS_NOSUID | libc::MS_NODEV,
                opts.as_ptr().cast(),
            ) != 0
            {
                return Err(io::Error::last_os_error());
            }

            // Bind-mount minimal read-only system runtime directories so
            // dynamically linked binaries and /bin/sh can execute.
            for sys_path in [
                "/usr",
                "/bin",
                "/sbin",
                "/lib",
                "/lib64",
                "/etc/ld.so.cache",
                "/etc/ld.so.conf",
                "/etc/alternatives",
            ] {
                let src = Path::new(sys_path);
                if src.exists() {
                    let rel = sys_path.trim_start_matches('/');
                    let dst = stage_root.join(rel);
                    bind_mount(src, &dst, true)?;
                }
            }
            // Essential harmless device nodes.
            for dev in ["/dev/null", "/dev/zero", "/dev/urandom"] {
                let src = Path::new(dev);
                if src.exists() {
                    let rel = dev.trim_start_matches('/');
                    let dst = stage_root.join(rel);
                    bind_mount(src, &dst, false)?;
                }
            }

            // Bind-mount allowed read-only paths.
            for src in &ro_mounts {
                let rel = src.strip_prefix("/").unwrap_or(src);
                let dst = stage_root.join(rel);
                bind_mount(src, &dst, true)?;
            }

            // Bind-mount allowed read-write paths.
            for src in &rw_mounts {
                let rel = src.strip_prefix("/").unwrap_or(src);
                let dst = stage_root.join(rel);
                bind_mount(src, &dst, false)?;
            }

            // Mask any denied paths (e.g. .local, .devcouncil, .ssh, .env) that
            // happen to live inside an allowed read/write tree.
            for (denied, is_dir) in &masked_paths {
                let rel = denied.strip_prefix("/").unwrap_or(denied);
                let dst = stage_root.join(rel);
                if dst.exists() {
                    mask_denied_entry(&dst, *is_dir)?;
                }
            }

            // Pivot root into the isolated rootfs and detach the host root.
            let old_root = stage_root.join(".oldroot");
            fs::create_dir_all(&old_root)?;
            let c_old = cstring_path(&old_root)?;
            if libc::syscall(libc::SYS_pivot_root, c_stage.as_ptr(), c_old.as_ptr()) != 0 {
                return Err(io::Error::last_os_error());
            }
            if libc::chdir(c_slash.as_ptr()) != 0 {
                return Err(io::Error::last_os_error());
            }
            let c_old_in_new = CString::new("/.oldroot").unwrap();
            if libc::umount2(c_old_in_new.as_ptr(), libc::MNT_DETACH) != 0 {
                return Err(io::Error::last_os_error());
            }
            let _ = fs::remove_dir("/.oldroot");

            if let Some(dir) = &working_dir {
                let c_dir = cstring_path(Path::new(dir))?;
                if libc::chdir(c_dir.as_ptr()) != 0 {
                    return Err(io::Error::last_os_error());
                }
            }

            // Lock down syscalls with NO_NEW_PRIVS + classic BPF seccomp filter.
            if libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0 {
                return Err(io::Error::last_os_error());
            }
            let fprog = SockFprog {
                len: seccomp_prog.len() as u16,
                filter: seccomp_prog.as_ptr(),
            };
            if libc::prctl(
                libc::PR_SET_SECCOMP,
                SECCOMP_MODE_FILTER,
                &fprog as *const SockFprog,
                0,
                0,
            ) != 0
            {
                return Err(io::Error::last_os_error());
            }

            Ok(())
        });
    }

    let child = cmd.spawn().map_err(|e| {
        err(
            "sandbox_init",
            format!("Failed to initialize Linux OS sandbox: {e}"),
        )
    })?;

    let script_result = collect_sandboxed_child(
        child,
        timeout_ms,
        output_limit,
        if deny_network {
            "linux_namespace_seccomp_netns"
        } else {
            "linux_namespace_seccomp"
        },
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

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::{ActionKind, Effect, MAX_TEXT_BYTES, sha256_hex};

    fn base_action(kind: ActionKind, effect: Effect) -> Action {
        Action {
            action_id: "act-1".into(),
            observation_id: "obs-1".into(),
            target_id: "sandbox".into(),
            kind,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: Some(3_000),
            origin: None,
            effect,
            approval_id: None,
            recovery_scope: None,
        }
    }

    #[test]
    fn allowed_read_succeeds_and_hashes_stdout() {
        let dir = std::env::temp_dir().join(format!("manvi-sb-ok-{}", now_ms()));
        fs::create_dir_all(&dir).unwrap();
        let file = dir.join("hello.txt");
        fs::write(&file, "sandbox-ok\n").unwrap();

        let manifest = SandboxManifest {
            read_paths: vec![dir.to_string_lossy().into_owned()],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/cat".into(), "cat".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let mut action = base_action(ActionKind::RunCommand, Effect::Read);
        action.argv = Some(vec!["/bin/cat".into(), file.to_string_lossy().into_owned()]);

        let receipt = execute_sandboxed_script(&action, &manifest).unwrap();
        let res = receipt.script_result.unwrap();
        assert_eq!(res.exit_code, 0);
        assert_eq!(res.stdout_preview.as_deref(), Some("sandbox-ok\n"));
        assert_eq!(res.stdout_sha256, sha256_hex(b"sandbox-ok\n"));
        assert!(res.violations.is_empty());
        assert!(receipt.verified);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn out_of_scope_read_is_blocked_at_kernel_boundary_and_logs_violation() {
        let allowed_dir = std::env::temp_dir().join(format!("manvi-sb-allow-{}", now_ms()));
        let secret_dir = std::env::temp_dir().join(format!("manvi-sb-secret-{}", now_ms()));
        fs::create_dir_all(&allowed_dir).unwrap();
        fs::create_dir_all(&secret_dir).unwrap();
        let secret_file = secret_dir.join("credentials.txt");
        fs::write(&secret_file, "TOP-SECRET").unwrap();

        let manifest = SandboxManifest {
            read_paths: vec![allowed_dir.to_string_lossy().into_owned()],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/cat".into(), "cat".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let mut action = base_action(ActionKind::RunCommand, Effect::Read);
        action.argv = Some(vec![
            "/bin/cat".into(),
            secret_file.to_string_lossy().into_owned(),
        ]);

        let receipt = execute_sandboxed_script(&action, &manifest).unwrap();
        let res = receipt.script_result.unwrap();
        assert_ne!(res.exit_code, 0);
        assert_eq!(res.stdout_bytes, 0);
        assert!(
            !res.violations.is_empty(),
            "expected sandbox violation record"
        );
        assert!(!receipt.verified);
        let _ = fs::remove_dir_all(&allowed_dir);
        let _ = fs::remove_dir_all(&secret_dir);
    }

    #[test]
    fn write_inside_read_only_path_is_blocked_at_kernel_boundary() {
        let ro_dir = std::env::temp_dir().join(format!("manvi-sb-ro-{}", now_ms()));
        fs::create_dir_all(&ro_dir).unwrap();

        let manifest = SandboxManifest {
            read_paths: vec![ro_dir.to_string_lossy().into_owned()],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/sh".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let mut action = base_action(ActionKind::RunScript, Effect::Change);
        action.approval_id = Some("approval-1-1".into());
        action.script = Some(format!("echo x > {}/mutated.txt", ro_dir.display()));

        let receipt = execute_sandboxed_script(&action, &manifest).unwrap();
        let res = receipt.script_result.unwrap();
        assert_ne!(res.exit_code, 0);
        assert!(!ro_dir.join("mutated.txt").exists());
        assert!(!res.violations.is_empty());
        let _ = fs::remove_dir_all(&ro_dir);
    }

    #[test]
    fn change_effect_without_approval_fails_closed_before_spawn() {
        let dir = std::env::temp_dir().join(format!("manvi-sb-noapp-{}", now_ms()));
        fs::create_dir_all(&dir).unwrap();
        let marker = dir.join("should-not-exist.txt");

        let manifest = SandboxManifest {
            read_paths: vec![],
            write_paths: vec![dir.to_string_lossy().into_owned()],
            allowed_binaries: vec!["/bin/sh".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let mut action = base_action(ActionKind::RunScript, Effect::Change);
        action.script = Some(format!("echo ran > {}", marker.display()));
        // approval_id intentionally None

        let err = execute_sandboxed_script(&action, &manifest).unwrap_err();
        assert_eq!(err.code, "approval_required");
        assert_eq!(err.delivery, Delivery::NotSent);
        assert!(!marker.exists());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn default_denied_subdir_inside_allowed_root_is_masked() {
        let dir = std::env::temp_dir().join(format!("manvi-sb-mask-{}", now_ms()));
        let local_dir = dir.join(".local");
        fs::create_dir_all(&local_dir).unwrap();
        let state_file = local_dir.join("state.json");
        fs::write(&state_file, "{\"secret\":true}").unwrap();

        let manifest = SandboxManifest {
            read_paths: vec![dir.to_string_lossy().into_owned()],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/cat".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(5_000),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let mut action = base_action(ActionKind::RunCommand, Effect::Read);
        action.argv = Some(vec![
            "/bin/cat".into(),
            state_file.to_string_lossy().into_owned(),
        ]);

        let receipt = execute_sandboxed_script(&action, &manifest).unwrap();
        let res = receipt.script_result.unwrap();
        assert_ne!(res.exit_code, 0);
        assert_eq!(res.stdout_bytes, 0);
        assert!(!res.violations.is_empty());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn wall_clock_timeout_kills_runaway_script_and_records_violation() {
        let manifest = SandboxManifest {
            read_paths: vec![],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/sh".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(150),
            max_output_bytes: Some(MAX_TEXT_BYTES),
        };
        let mut action = base_action(ActionKind::RunScript, Effect::Read);
        action.timeout_ms = Some(150);
        action.script = Some("sleep 5".into());

        let receipt = execute_sandboxed_script(&action, &manifest).unwrap();
        let res = receipt.script_result.unwrap();
        assert!(res.timed_out);
        assert!(res.violations.iter().any(|v| v.kind == "timeout"));
        assert!(!receipt.verified);
    }

    #[test]
    fn oversized_stdout_is_truncated_to_limit_while_hashing_full_stream() {
        let manifest = SandboxManifest {
            read_paths: vec![],
            write_paths: vec![],
            allowed_binaries: vec!["/bin/sh".into()],
            network_mode: NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(3_000),
            max_output_bytes: Some(64),
        };
        let mut action = base_action(ActionKind::RunScript, Effect::Read);
        action.script = Some("printf '%0200d' 0".into());

        let receipt = execute_sandboxed_script(&action, &manifest).unwrap();
        let res = receipt.script_result.unwrap();
        assert_eq!(res.exit_code, 0);
        assert_eq!(res.stdout_bytes, 200);
        assert!(res.stdout_truncated);
        assert_eq!(res.stdout_preview.as_deref().unwrap().len(), 64);
        assert_eq!(res.stdout_sha256, sha256_hex("0".repeat(200).as_bytes()));
    }
}
