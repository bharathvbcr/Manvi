//! Runs a script in namespaces of its own (user, mount, network, process and
//! IPC), on a root file system that holds only what the manifest names, without
//! privileges and behind a seccomp filter.
//!
//! Every step must succeed. A kernel that refuses one of them runs nothing.
use desktop_core::{
    Action, Receipt, Result, SandboxManifest, err, now_ms, resolve_script_invocation, supervise,
};
use std::{
    ffi::{CStr, CString},
    fs, io,
    os::unix::{ffi::OsStrExt, fs::DirBuilderExt, process::CommandExt},
    path::{Path, PathBuf},
    process::Command,
    sync::atomic::{AtomicU64, Ordering},
};

/// System calls that could loosen the sandbox, reach other processes or keyrings
/// of this user, or open the network.
const DENIED_SYSCALLS: &[libc::c_long] = &[
    libc::SYS_ptrace,
    libc::SYS_process_vm_readv,
    libc::SYS_process_vm_writev,
    libc::SYS_pidfd_getfd,
    libc::SYS_kcmp,
    libc::SYS_perf_event_open,
    libc::SYS_mount,
    libc::SYS_umount2,
    libc::SYS_pivot_root,
    libc::SYS_chroot,
    libc::SYS_open_tree,
    libc::SYS_move_mount,
    libc::SYS_fsopen,
    libc::SYS_fsconfig,
    libc::SYS_fsmount,
    libc::SYS_fspick,
    libc::SYS_mount_setattr,
    libc::SYS_unshare,
    libc::SYS_setns,
    libc::SYS_bpf,
    libc::SYS_userfaultfd,
    libc::SYS_keyctl,
    libc::SYS_add_key,
    libc::SYS_request_key,
    libc::SYS_open_by_handle_at,
    libc::SYS_kexec_load,
    libc::SYS_init_module,
    libc::SYS_finit_module,
    libc::SYS_delete_module,
    libc::SYS_reboot,
    libc::SYS_io_uring_setup,
    libc::SYS_io_uring_enter,
    libc::SYS_io_uring_register,
    libc::SYS_socket,
];

#[cfg(target_arch = "x86_64")]
const NATIVE_ARCH: Option<u32> = Some(0xc000_003e);
#[cfg(target_arch = "aarch64")]
const NATIVE_ARCH: Option<u32> = Some(0xc000_00b7);
#[cfg(not(any(target_arch = "x86_64", target_arch = "aarch64")))]
const NATIVE_ARCH: Option<u32> = None;

/// Set in the numbers of the x32 calls, which the kernel reports as native.
#[cfg(target_arch = "x86_64")]
const X32_SYSCALL_BIT: u32 = 0x4000_0000;

fn seccomp_filter() -> Result<Vec<libc::sock_filter>> {
    use libc::{BPF_ABS, BPF_JEQ, BPF_JGE, BPF_JMP, BPF_K, BPF_LD, BPF_RET, BPF_W};
    let arch = NATIVE_ARCH.ok_or_else(|| {
        err(
            "sandbox_unsupported",
            "The script sandbox does not support this processor",
        )
    })?;
    let instruction = |code: u32, jt: usize, jf: usize, k: u32| {
        Ok::<_, desktop_core::DesktopError>(libc::sock_filter {
            code: code as u16,
            jt: u8::try_from(jt).map_err(|_| err("sandbox_init", "Seccomp filter too long"))?,
            jf: u8::try_from(jf).map_err(|_| err("sandbox_init", "Seccomp filter too long"))?,
            k,
        })
    };
    // Each test either jumps to the last instruction, which denies, or goes on.
    let mut tests = vec![];
    #[cfg(target_arch = "x86_64")]
    tests.push((BPF_JGE, X32_SYSCALL_BIT));
    #[cfg(not(target_arch = "x86_64"))]
    let _ = BPF_JGE;
    for number in DENIED_SYSCALLS {
        tests.push((
            BPF_JEQ,
            u32::try_from(*number).map_err(crate::sandbox::number)?,
        ));
    }
    let (load, length) = (BPF_LD | BPF_W | BPF_ABS, tests.len());
    let mut program = vec![
        instruction(load, 0, 0, 4)?, // seccomp_data.arch
        instruction(BPF_JMP | BPF_JEQ | BPF_K, 0, length + 2, arch)?,
        instruction(load, 0, 0, 0)?, // seccomp_data.nr
    ];
    for (i, (test, value)) in tests.into_iter().enumerate() {
        program.push(instruction(BPF_JMP | test | BPF_K, length - i, 0, value)?);
    }
    program.push(instruction(BPF_RET | BPF_K, 0, 0, libc::SECCOMP_RET_ALLOW)?);
    let deny = libc::SECCOMP_RET_ERRNO | libc::EACCES as u32;
    program.push(instruction(BPF_RET | BPF_K, 0, 0, deny)?);
    Ok(program)
}

fn number(_: std::num::TryFromIntError) -> desktop_core::DesktopError {
    err("sandbox_init", "System call number out of range")
}

fn check(result: libc::c_int) -> io::Result<()> {
    if result == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

fn c_path(path: &Path) -> io::Result<CString> {
    CString::new(path.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "NUL in path"))
}

fn mount(
    source: Option<&CStr>,
    target: &CStr,
    kind: Option<&CStr>,
    flags: libc::c_ulong,
    options: Option<&CStr>,
) -> io::Result<()> {
    let pointer = |s: Option<&CStr>| s.map_or(std::ptr::null(), CStr::as_ptr);
    // SAFETY: every pointer is null or a string that outlives the call.
    check(unsafe {
        libc::mount(
            pointer(source),
            target.as_ptr(),
            pointer(kind),
            flags,
            pointer(options).cast(),
        )
    })
}

/// Makes a mount and everything mounted below it read-only. Remounting would
/// change the top one alone.
fn read_only(target: &CStr) -> io::Result<()> {
    let attributes = libc::mount_attr {
        attr_set: libc::MOUNT_ATTR_RDONLY,
        attr_clr: 0,
        propagation: 0,
        userns_fd: 0,
    };
    // SAFETY: the kernel reads `size_of_val` bytes of `attributes`.
    let result = unsafe {
        libc::syscall(
            libc::SYS_mount_setattr,
            libc::AT_FDCWD,
            target.as_ptr(),
            libc::AT_RECURSIVE,
            &raw const attributes,
            size_of_val(&attributes),
        )
    };
    check(result as libc::c_int)
}

/// Mounts `source` at the same path below `root`.
fn bind(root: &Path, source: &Path, writable: bool) -> io::Result<()> {
    let target = below(root, source);
    if fs::metadata(source)?.is_dir() {
        fs::create_dir_all(&target)?;
    } else {
        if let Some(parent) = target.parent() {
            fs::create_dir_all(parent)?;
        }
        fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(&target)?;
    }
    let target = c_path(&target)?;
    let flags = libc::MS_BIND | libc::MS_REC;
    mount(Some(&c_path(source)?), &target, None, flags, None)?;
    if writable { Ok(()) } else { read_only(&target) }
}

fn below(root: &Path, path: &Path) -> PathBuf {
    root.join(path.strip_prefix("/").unwrap_or(path))
}

fn mask(target: &Path, is_dir: bool) -> io::Result<()> {
    let target = c_path(target)?;
    if is_dir {
        let flags = libc::MS_RDONLY | libc::MS_NOSUID | libc::MS_NODEV | libc::MS_NOEXEC;
        let options = c"size=4k,mode=0000";
        mount(
            Some(c"tmpfs"),
            &target,
            Some(c"tmpfs"),
            flags,
            Some(options),
        )
    } else {
        mount(Some(c"/dev/null"), &target, None, libc::MS_BIND, None)?;
        read_only(&target)
    }
}

/// Everything denied below `roots`. A search that cannot be completed is an
/// error: what it did not reach would stay readable.
fn denied_below(roots: &[Mount], manifest: &SandboxManifest) -> Result<Vec<(PathBuf, bool)>> {
    const MAX_ENTRIES: usize = 200_000;
    const MAX_MASKS: usize = 1_024;
    let unknown = |e: io::Error| {
        err(
            "sandbox_init",
            format!("Cannot search a sandbox path for denied entries: {e}"),
        )
    };
    let mut denied = Vec::new();
    let mut left = MAX_ENTRIES;
    let mut pending: Vec<PathBuf> = roots
        .iter()
        .filter(|root| root.path.is_dir())
        .map(|root| root.path.clone())
        .collect();
    while let Some(dir) = pending.pop() {
        for entry in fs::read_dir(&dir).map_err(unknown)? {
            let entry = entry.map_err(unknown)?;
            // A link is judged by where it leads, which is a path of its own.
            let kind = entry.file_type().map_err(unknown)?;
            if kind.is_symlink() {
                continue;
            }
            left = left.checked_sub(1).ok_or_else(|| {
                err(
                    "sandbox_scope",
                    "Sandbox paths hold too many files to check",
                )
            })?;
            let path = entry.path();
            if manifest.is_path_denied(&path.to_string_lossy()) {
                denied.push((path, kind.is_dir()));
                if denied.len() > MAX_MASKS {
                    return Err(err(
                        "sandbox_scope",
                        "Sandbox paths hold too many denied entries",
                    ));
                }
            } else if kind.is_dir() {
                pending.push(path);
            }
        }
    }
    Ok(denied)
}

struct Mount {
    path: PathBuf,
    writable: bool,
}

/// The manifest's paths, outer ones first, so that the more exact rule is
/// mounted over the more general one.
fn mounts(manifest: &SandboxManifest) -> Result<Vec<Mount>> {
    let mut mounts: Vec<Mount> = [(&manifest.read_paths, false), (&manifest.write_paths, true)]
        .into_iter()
        .flat_map(|(paths, writable)| {
            paths.iter().map(move |path| Mount {
                path: path.into(),
                writable,
            })
        })
        .collect();
    for Mount { path, .. } in &mounts {
        let leads_out = ["/proc", "/sys", "/dev", "/run"]
            .iter()
            .any(|tree| path.starts_with(tree));
        if leads_out || path == Path::new("/") {
            return Err(err(
                "sandbox_denied",
                "Processes, devices and the whole file system cannot be opened to a script",
            ));
        }
    }
    mounts.sort_by_key(|m| (m.path.components().count(), m.writable));
    Ok(mounts)
}

/// An empty directory only we can enter. The script's root is mounted on it in
/// a namespace of its own, so here it stays empty.
struct Stage(PathBuf);
impl Stage {
    fn new() -> Result<Self> {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "manvi-sandbox-{}-{}-{}",
            std::process::id(),
            now_ms(),
            COUNTER.fetch_add(1, Ordering::Relaxed)
        ));
        fs::DirBuilder::new()
            .mode(0o700)
            .create(&path)
            .map_err(|e| err("sandbox_init", format!("Cannot create sandbox root: {e}")))?;
        Ok(Self(path))
    }
}
impl Drop for Stage {
    fn drop(&mut self) {
        // Not recursive: were it ever not empty, the content is not ours.
        let _ = fs::remove_dir(&self.0);
    }
}

/// Executes a script action, or refuses before anything has run.
pub fn execute_sandboxed_script(action: &Action, manifest: &SandboxManifest) -> Result<Receipt> {
    action.validate_dispatch()?;
    let (binary, args) = resolve_script_invocation(action, manifest, "/bin/sh")?;
    let manifest = manifest.scoped_to(&action.effect)?;
    let filter = seccomp_filter()?;
    let mounts = mounts(&manifest)?;
    let masks = denied_below(&mounts, &manifest)?;
    let stage = Stage::new()?;
    let root = stage.0.clone();
    let working_dir = action
        .working_dir
        .as_deref()
        .map(|dir| fs::canonicalize(dir).unwrap_or_else(|_| dir.into()));

    let mut command = Command::new(&binary);
    command
        .args(&args)
        .env_clear()
        .env("PATH", "/usr/local/bin:/usr/bin:/bin")
        .env("LC_ALL", "C")
        .env("HOME", "/nonexistent");
    // SAFETY: the hooks run in the forked child. libc makes its allocator usable
    // there, and nothing else is shared with our other threads.
    unsafe {
        command.pre_exec(enter_namespaces);
    }
    // In between: the first process of the new process namespace is the script,
    // and with it ends everything in there.
    let start = supervise(&mut command)?;
    unsafe {
        command.pre_exec(move || {
            build_root(&root, &mounts, &masks)?;
            if let Some(dir) = &working_dir {
                std::env::set_current_dir(dir)?;
            }
            drop_privileges(&filter)
        });
    }
    let child = start(&mut command).map_err(|e| {
        err(
            "sandbox_init",
            format!("Cannot start the sandboxed script: {e}"),
        )
    })?;
    child.finish(action, &manifest, "linux_namespace_seccomp_netns")
}

fn enter_namespaces() -> io::Result<()> {
    let (uid, gid) = unsafe { (libc::getuid(), libc::getgid()) };
    check(unsafe {
        libc::unshare(
            libc::CLONE_NEWUSER
                | libc::CLONE_NEWNS
                | libc::CLONE_NEWNET
                | libc::CLONE_NEWPID
                | libc::CLONE_NEWIPC,
        )
    })?;
    fs::write("/proc/self/setgroups", "deny")?;
    fs::write("/proc/self/uid_map", format!("{uid} {uid} 1"))?;
    fs::write("/proc/self/gid_map", format!("{gid} {gid} 1"))
}

fn build_root(root: &Path, mounts: &[Mount], masks: &[(PathBuf, bool)]) -> io::Result<()> {
    // Nothing mounted from here on is seen outside.
    mount(None, c"/", None, libc::MS_REC | libc::MS_PRIVATE, None)?;
    let stage = c_path(root)?;
    let flags = libc::MS_NOSUID | libc::MS_NODEV;
    let options = c"size=16m,mode=0755";
    mount(Some(c"tmpfs"), &stage, Some(c"tmpfs"), flags, Some(options))?;
    // What dynamically linked programs need to start.
    for path in [
        "/usr",
        "/bin",
        "/sbin",
        "/lib",
        "/lib64",
        "/etc/ld.so.cache",
        "/etc/ld.so.conf",
        "/etc/alternatives",
    ] {
        if Path::new(path).exists() {
            bind(root, Path::new(path), false)?;
        }
    }
    for path in ["/dev/null", "/dev/zero", "/dev/urandom"] {
        bind(root, Path::new(path), true)?;
    }
    for Mount { path, writable } in mounts {
        bind(root, path, *writable)?;
    }
    for (path, is_dir) in masks {
        mask(&below(root, path), *is_dir)?;
    }
    let old = root.join(".oldroot");
    fs::create_dir(&old)?;
    // SAFETY: both strings outlive the call.
    check(
        unsafe { libc::syscall(libc::SYS_pivot_root, stage.as_ptr(), c_path(&old)?.as_ptr()) }
            as libc::c_int,
    )?;
    std::env::set_current_dir("/")?;
    check(unsafe { libc::umount2(c"/.oldroot".as_ptr(), libc::MNT_DETACH) })?;
    fs::remove_dir("/.oldroot")
}

fn drop_privileges(filter: &[libc::sock_filter]) -> io::Result<()> {
    // No capabilities after exec, not even for the root user: SECBIT_NOROOT,
    // NO_SETUID_FIXUP, NO_CAP_AMBIENT_RAISE and all locks.
    const SECURE_BITS: libc::c_ulong = 0xef;
    let zero: libc::c_ulong = 0;
    // SAFETY: the kernel copies the filter during the call.
    unsafe {
        // Nothing of ours is inherited, whatever opened it.
        check(libc::syscall(
            libc::SYS_close_range,
            3,
            libc::c_uint::MAX,
            libc::CLOSE_RANGE_CLOEXEC,
        ) as libc::c_int)?;
        check(libc::prctl(
            libc::PR_SET_SECUREBITS,
            SECURE_BITS,
            zero,
            zero,
            zero,
        ))?;
        check(libc::prctl(
            libc::PR_SET_NO_NEW_PRIVS,
            1 as libc::c_ulong,
            zero,
            zero,
            zero,
        ))?;
        let program = libc::sock_fprog {
            len: filter.len() as u16,
            filter: filter.as_ptr().cast_mut(),
        };
        check(libc::prctl(
            libc::PR_SET_SECCOMP,
            libc::c_ulong::from(libc::SECCOMP_MODE_FILTER),
            &raw const program,
            zero,
            zero,
        ))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::{
        ActionKind, Delivery, Effect, MAX_TEXT_BYTES, NetworkEgressMode, sha256_hex,
    };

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
            modifiers: None,
            key: None,
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: Some(3_000),
            origin: None,
            effect,
            approval_id: None,
            recovery_scope: None,
            sensitive: false,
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

    fn scratch(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("manvi-sb-{name}-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        fs::canonicalize(dir).unwrap()
    }

    fn shell(script: &str, effect: Effect, manifest: SandboxManifest) -> Result<String> {
        let mut action = base_action(ActionKind::RunScript, effect);
        action.script = Some(script.into());
        action.approval_id = Some("approval".into());
        let manifest = SandboxManifest {
            allowed_binaries: vec!["sh".into()],
            ..manifest
        };
        let result = execute_sandboxed_script(&action, &manifest)?
            .script_result
            .unwrap();
        Ok(format!(
            "{}|{}|{}",
            result.exit_code,
            result.stdout_preview.unwrap_or_default().trim(),
            result.stderr_preview.unwrap_or_default().trim()
        ))
    }

    #[test]
    fn a_script_sees_only_its_own_processes_and_holds_no_privilege() {
        // Our own process number means nothing inside.
        let host = std::process::id();
        let none = SandboxManifest::default;
        let answer = shell(
            &format!("echo $$; kill -0 {host} 2>/dev/null && echo reached; true"),
            Effect::Read,
            none(),
        )
        .unwrap();
        assert_eq!(answer, "0|1|");
        // It is not root of anything: creating a device or a namespace fails.
        let answer = shell("chroot / true && echo privileged", Effect::Read, none()).unwrap();
        assert!(!answer.contains("privileged"), "{answer}");
        assert!(!answer.starts_with("0|"), "{answer}");
    }

    #[test]
    fn a_read_effect_writes_nothing_even_where_the_manifest_allows_it() {
        let dir = scratch("read-effect");
        let manifest = SandboxManifest {
            write_paths: vec![dir.to_string_lossy().into_owned()],
            ..SandboxManifest::default()
        };
        let script = format!("echo x > {}/made", dir.display());
        assert!(
            !shell(&script, Effect::Read, manifest.clone())
                .unwrap()
                .starts_with("0|")
        );
        assert!(!dir.join("made").exists());
        assert!(
            shell(&script, Effect::Change, manifest)
                .unwrap()
                .starts_with("0|")
        );
        assert!(dir.join("made").exists());
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn a_readable_directory_inside_a_writable_one_stays_read_only() {
        let dir = scratch("nested");
        let inner = dir.join("inner");
        fs::create_dir(&inner).unwrap();
        let manifest = SandboxManifest {
            write_paths: vec![dir.to_string_lossy().into_owned()],
            read_paths: vec![inner.to_string_lossy().into_owned()],
            ..SandboxManifest::default()
        };
        let script = format!("echo x > {0}/a; echo x > {0}/inner/b", dir.display());
        shell(&script, Effect::Change, manifest).unwrap();
        assert!(dir.join("a").exists());
        assert!(!inner.join("b").exists());
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn denied_paths_are_masked_at_any_depth_and_under_any_name() {
        let dir = scratch("deep");
        let deep = dir.join("a/b/c/d/e/f/g/h/i");
        fs::create_dir_all(&deep).unwrap();
        fs::write(deep.join(".env"), "SECRET").unwrap();
        let real = dir.join("real");
        fs::create_dir(&real).unwrap();
        fs::write(real.join("key"), "SECRET").unwrap();
        let link = dir.join("link");
        std::os::unix::fs::symlink(&real, &link).unwrap();
        let manifest = SandboxManifest {
            read_paths: vec![dir.to_string_lossy().into_owned()],
            denied_paths: vec![link.to_string_lossy().into_owned()],
            ..SandboxManifest::default()
        };
        let script = format!("cat {}/.env; cat {}/key", deep.display(), real.display());
        let answer = shell(&script, Effect::Read, manifest).unwrap();
        assert!(!answer.contains("SECRET"), "{answer}");
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn system_trees_that_lead_out_of_the_sandbox_are_refused() {
        for path in ["/", "/proc", "/dev", "/sys"] {
            let manifest = SandboxManifest {
                read_paths: vec![path.into()],
                ..SandboxManifest::default()
            };
            assert_eq!(
                shell("true", Effect::Read, manifest).unwrap_err().code,
                "sandbox_denied",
                "{path}"
            );
        }
    }

    #[test]
    fn the_filter_refuses_a_second_numbering_of_the_same_system_calls() {
        let program = seccomp_filter().unwrap();
        #[cfg(target_arch = "x86_64")]
        assert!(program.iter().any(|i| i.k == X32_SYSCALL_BIT));
        // Every jump lands on an instruction.
        for (at, i) in program.iter().enumerate() {
            assert!(at + 1 + usize::from(i.jt.max(i.jf)) < program.len() || i.code & 7 == 6);
        }
    }
}
