//! Windows process identity (`PID` + `GetProcessTimes`) and
//! `ApplicationFrameHost.exe` to child `CoreWindow` PID ownership resolution
//! for Windows Store / UWP apps.
//!
//! Portable resolution logic compiles on all host OSes so unit tests verify
//! `ApplicationFrameHost.exe` ownership resolution everywhere.

/// Window class name used by UWP / Windows Store child content windows hosted
/// inside `ApplicationFrameHost.exe`.
pub(crate) const CORE_WINDOW_CLASS: &str = "Windows.UI.Core.CoreWindow";

/// Formats a stable Windows process identity binding `PID`, process creation
/// timestamp (`GetProcessTimes`), and Win32 executable path.
pub(crate) fn format_process_identity(pid: u32, created_100ns: u64, image_path: &str) -> String {
    format!("{pid}:{created_100ns}:{image_path}")
}

/// Returns `true` if `image_path` refers to `ApplicationFrameHost.exe`
/// (case-insensitive basename match for both `\` and `/` path separators).
pub(crate) fn is_application_frame_host(image_path: &str) -> bool {
    let base = image_path.rsplit(['\\', '/']).next().unwrap_or(image_path);
    base.eq_ignore_ascii_case("ApplicationFrameHost.exe")
}

/// Resolves the effective owning PID for a top-level window.
///
/// For standard Win32 windows, returns `host_pid`.
/// For UWP / Windows Store windows hosted by `ApplicationFrameHost.exe`,
/// inspects child windows `(child_pid, class_name)` and returns:
/// 1. The PID of the first child with class `Windows.UI.Core.CoreWindow` whose
///    PID differs from `host_pid`, if present.
/// 2. Otherwise, the PID of the first child whose PID differs from `host_pid`.
/// 3. Otherwise, `host_pid`.
pub(crate) fn resolve_owner_pid(
    host_pid: u32,
    host_image: &str,
    child_windows: &[(u32, &str)],
) -> u32 {
    if !is_application_frame_host(host_image) {
        return host_pid;
    }
    if let Some(&(child_pid, _)) = child_windows
        .iter()
        .find(|&&(pid, class)| pid != 0 && pid != host_pid && class == CORE_WINDOW_CLASS)
    {
        return child_pid;
    }
    if let Some(&(child_pid, _)) = child_windows
        .iter()
        .find(|&&(pid, _)| pid != 0 && pid != host_pid)
    {
        return child_pid;
    }
    host_pid
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn format_process_identity_binds_pid_creation_time_and_path() {
        assert_eq!(
            format_process_identity(4242, 133_500_000_000_000_000, r"C:\Apps\bank-demo.exe"),
            r"4242:133500000000000000:C:\Apps\bank-demo.exe"
        );
    }

    #[test]
    fn detects_application_frame_host_case_insensitively() {
        assert!(is_application_frame_host(
            r"C:\Windows\System32\ApplicationFrameHost.exe"
        ));
        assert!(is_application_frame_host("applicationframehost.exe"));
        assert!(!is_application_frame_host(r"C:\Apps\bank-demo.exe"));
    }

    #[test]
    fn resolves_application_frame_host_to_child_core_window_pid() {
        let host_path = r"C:\Windows\System32\ApplicationFrameHost.exe";
        let children = [
            (1000, "ApplicationFrameInputSinkWindow"),
            (2048, "OtherChildClass"),
            (4096, CORE_WINDOW_CLASS),
        ];
        // Prefers Windows.UI.Core.CoreWindow over other child PIDs.
        assert_eq!(resolve_owner_pid(1000, host_path, &children), 4096);

        // Falls back to non-host child PID if CoreWindow class is absent.
        let fallback_children = [
            (1000, "ApplicationFrameInputSinkWindow"),
            (2048, "XamlIsland"),
        ];
        assert_eq!(resolve_owner_pid(1000, host_path, &fallback_children), 2048);

        // Non-UWP window keeps host PID even if child windows have other PIDs.
        assert_eq!(
            resolve_owner_pid(1000, r"C:\Apps\bank-demo.exe", &children),
            1000
        );

        // Returns host PID when no child belongs to a different process.
        assert_eq!(
            resolve_owner_pid(
                1000,
                host_path,
                &[(1000, "ApplicationFrameInputSinkWindow")]
            ),
            1000
        );
    }
}
