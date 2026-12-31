#![forbid(unsafe_code)]

//! Pre-encode capture privacy: PID-reuse-resistant [`TargetBinding`],
//! password-manager window detection, unfocused web password field masking,
//! pre- and post-grab (`hidden_after_grab`) blackout planning, and in-place
//! RGBA pixel redaction before PNG/JPEG encoding.

use crate::{Bounds, Node, PixelRect, Result, Window, err};
use image::RgbaImage;

/// Known password-manager application names / bundle stems (case-insensitive).
pub const PASSWORD_MANAGER_APPS: &[&str] = &[
    "1password",
    "bitwarden",
    "keepass",
    "keepassxc",
    "lastpass",
    "dashlane",
    "enpass",
    "nordpass",
    "protonpass",
    "proton pass",
    "roboform",
    "keychain access",
    "passwords",
    "seahorse",
    "kwalletmanager",
    "vaultwarden",
    "keeper",
    "sticky password",
    "msecure",
    "buttercup",
    "strongbox",
    "macpass",
    "authy",
    "ente auth",
    "gopass",
];

/// Window title substrings indicating a password manager or vault dialog (case-insensitive).
pub const PASSWORD_MANAGER_TITLES: &[&str] = &[
    "1password",
    "bitwarden",
    "keepass",
    "lastpass",
    "dashlane",
    "enpass",
    "nordpass",
    "proton pass",
    "keychain access",
    "password manager",
    "unlock vault",
    "master password",
    "vaultwarden",
    "passkey",
    "authenticator",
];

/// Process identity bound by `(pid, start_time)` to prevent PID-reuse hijacking.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct TargetBinding {
    pub pid: u32,
    pub start_time: u64,
}

impl TargetBinding {
    /// Creates a new target binding. Rejects PID 0.
    pub fn new(pid: u32, start_time: u64) -> Result<Self> {
        if pid == 0 {
            return Err(err(
                "invalid_binding",
                "Target binding requires non-zero PID",
            ));
        }
        Ok(Self { pid, start_time })
    }

    /// Parses a `TargetBinding` from Manvi's canonical `process_identity` string
    /// (`"{pid}:{start_time}:..."`).
    pub fn from_process_identity(identity: &str) -> Result<Self> {
        let mut parts = identity.split(':');
        let pid_str = parts
            .next()
            .ok_or_else(|| err("identity_invalid", "Process identity missing PID"))?;
        let start_str = parts
            .next()
            .ok_or_else(|| err("identity_invalid", "Process identity missing start_time"))?;
        let pid = pid_str.parse::<u32>().map_err(|_| {
            err(
                "identity_invalid",
                "Process identity PID is not a valid u32",
            )
        })?;
        let start_time = start_str.parse::<u64>().map_err(|_| {
            err(
                "identity_invalid",
                "Process identity start_time is not a valid u64",
            )
        })?;
        Self::new(pid, start_time)
    }

    /// Returns `true` iff both `pid` and `start_time` match this binding.
    pub fn matches(&self, pid: u32, start_time: u64) -> bool {
        self.pid == pid && self.start_time == start_time
    }

    /// Verifies that `window` still belongs to the exact same `(pid, start_time)`
    /// process instance, rejecting PID reuse with `process_changed`.
    pub fn verify_window(&self, window: &Window) -> Result<()> {
        let actual = Self::from_process_identity(&window.process_identity)?;
        if window.pid != actual.pid || !self.matches(actual.pid, actual.start_time) {
            return Err(err(
                "process_changed",
                format!(
                    "Target process binding mismatch: expected ({}, {}), got ({}, {})",
                    self.pid, self.start_time, window.pid, actual.start_time
                ),
            ));
        }
        Ok(())
    }
}

/// Platform-neutral descriptor of a visible desktop window used to compute
/// pre-grab and post-grab (`hidden_after_grab`) password-manager blackout rects.
#[derive(Debug, Clone, PartialEq)]
pub struct VisibleWindow {
    pub pid: u32,
    pub start_time: u64,
    pub app_name: String,
    pub title: String,
    pub bounds: Bounds,
    /// Smaller z-order means closer to the front (0 = frontmost).
    pub z_order: usize,
}

/// Reports whether a window's application name or title matches a known
/// password manager.
pub fn is_password_manager(app_name: &str, title: &str) -> bool {
    let app_lower = app_name.to_ascii_lowercase();
    let title_lower = title.to_ascii_lowercase();
    PASSWORD_MANAGER_APPS
        .iter()
        .any(|needle| app_lower.contains(needle))
        || PASSWORD_MANAGER_TITLES
            .iter()
            .any(|needle| title_lower.contains(needle))
}

/// Reports whether an accessibility node represents a password field,
/// including unfocused web password fields (Freefall PR #3608).
pub fn is_password_node(node: &Node) -> bool {
    if node.password {
        return true;
    }
    let role = node.role.to_ascii_lowercase();
    if matches!(
        role.as_str(),
        "password"
            | "password_text"
            | "password_field"
            | "secure_text_field"
            | "axsecuretextfield"
            | "secure_text"
    ) || role.contains("password")
        || role.contains("secure_text")
    {
        return true;
    }

    // Unfocused web password inputs often surface as generic text_field/edit
    // nodes with password-related name or HTML id/autocomplete identifier.
    if matches!(
        role.as_str(),
        "text_field" | "edit" | "entry" | "input" | "web_text_field" | "axtextfield"
    ) {
        let name_lower = node.name.to_ascii_lowercase();
        let id_lower = node
            .identifier
            .as_deref()
            .unwrap_or("")
            .to_ascii_lowercase();
        if name_lower.contains("password")
            || name_lower.contains("passcode")
            || id_lower.contains("password")
            || id_lower.contains("passwd")
            || id_lower.contains("current-password")
            || id_lower.contains("new-password")
        {
            return true;
        }
    }
    false
}

/// Pre-encode capture plan describing the target keep rect and every rectangle
/// that must be blacked out before PNG/JPEG encoding.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CapturePlan {
    pub keep: Vec<PixelRect>,
    pub hide: Vec<PixelRect>,
}

impl CapturePlan {
    /// Builds a pre-grab capture plan for `target` verified against `binding`.
    ///
    /// Includes blackout rectangles for:
    /// 1. Any visible password-manager window overlapping `target.bounds`.
    /// 2. Any password input node in `nodes` (including unfocused web password fields).
    pub fn build(
        target: &Window,
        binding: &TargetBinding,
        windows_before: &[VisibleWindow],
        nodes: &[Node],
    ) -> Result<Self> {
        binding.verify_window(target)?;
        if !target.bounds.valid() || !target.scale.is_finite() || target.scale <= 0.0 {
            return Err(err(
                "invalid_geometry",
                "Target window bounds or scale are invalid",
            ));
        }
        let img_w = (target.bounds.width * target.scale).round() as u32;
        let img_h = (target.bounds.height * target.scale).round() as u32;
        if img_w == 0 || img_h == 0 {
            return Err(err("invalid_geometry", "Target capture area is empty"));
        }
        let keep = vec![PixelRect {
            x: 0,
            y: 0,
            width: img_w,
            height: img_h,
        }];
        let mut hide = Vec::new();
        for win in windows_before {
            if is_password_manager(&win.app_name, &win.title)
                && let Some(rect) = overlap_to_pixel_rect(target, win.bounds, img_w, img_h)
            {
                hide.push(rect);
            }
        }
        for node in nodes {
            if is_password_node(node)
                && let Some(bounds) = node.bounds
                && let Some(rect) = overlap_to_pixel_rect(target, bounds, img_w, img_h)
            {
                hide.push(rect);
            }
        }
        Ok(Self { keep, hide })
    }

    /// Unions post-grab `hidden_after_grab` rectangles into `self.hide` before
    /// encoding the frame.
    pub fn merge_hidden_after_grab(&mut self, post_grab: &[PixelRect]) {
        for &rect in post_grab {
            if rect.width > 0 && rect.height > 0 && !self.hide.contains(&rect) {
                self.hide.push(rect);
            }
        }
    }
}

/// Re-checks visible windows immediately AFTER grabbing pixels and returns
/// blackout rectangles for any visible password-manager windows overlapping
/// `target`. Merging this with the pre-grab [`CapturePlan::hide`] set closes
/// the TOCTOU window where a password manager appears or moves during capture.
pub fn hidden_after_grab(target: &Window, windows_after: &[VisibleWindow]) -> Vec<PixelRect> {
    if !target.bounds.valid() || !target.scale.is_finite() || target.scale <= 0.0 {
        return Vec::new();
    }
    let img_w = (target.bounds.width * target.scale).round() as u32;
    let img_h = (target.bounds.height * target.scale).round() as u32;
    if img_w == 0 || img_h == 0 {
        return Vec::new();
    }
    let mut rects = Vec::new();
    for win in windows_after {
        if is_password_manager(&win.app_name, &win.title)
            && let Some(rect) = overlap_to_pixel_rect(target, win.bounds, img_w, img_h)
        {
            rects.push(rect);
        }
    }
    rects
}

/// The pixels `other` covers in an `img_w` x `img_h` image of `target`. The
/// ratio of the image to the window decides, not `Window::scale`: bounds are
/// points on macOS but physical pixels on Windows, where the scale is only the
/// DPI factor. Rounded outwards.
pub(crate) fn overlap_to_pixel_rect(
    target: &Window,
    other: Bounds,
    img_w: u32,
    img_h: u32,
) -> Option<PixelRect> {
    if !other.valid() || !target.bounds.valid() {
        return None;
    }
    let left = other.x.max(target.bounds.x);
    let top = other.y.max(target.bounds.y);
    let right = (other.x + other.width).min(target.bounds.x + target.bounds.width);
    let bottom = (other.y + other.height).min(target.bounds.y + target.bounds.height);
    if right <= left || bottom <= top {
        return None;
    }
    let sx = f64::from(img_w) / target.bounds.width;
    let sy = f64::from(img_h) / target.bounds.height;
    let x0 = ((left - target.bounds.x) * sx).floor().max(0.0) as u32;
    let y0 = ((top - target.bounds.y) * sy).floor().max(0.0) as u32;
    let x1 = ((right - target.bounds.x) * sx)
        .ceil()
        .min(f64::from(img_w)) as u32;
    let y1 = ((bottom - target.bounds.y) * sy)
        .ceil()
        .min(f64::from(img_h)) as u32;
    if x1 <= x0 || y1 <= y0 {
        return None;
    }
    Some(PixelRect {
        x: x0,
        y: y0,
        width: x1 - x0,
        height: y1 - y0,
    })
}

/// Blacks out `regions` of an image of `window`, one pixel wider on each side
/// so an antialiased edge does not survive, and returns what was covered.
pub(crate) fn mask_regions(
    window: &Window,
    image: &mut RgbaImage,
    regions: impl IntoIterator<Item = Bounds>,
) -> Result<Vec<PixelRect>> {
    let (width, height) = image.dimensions();
    let rects: Vec<PixelRect> = regions
        .into_iter()
        .filter_map(|region| overlap_to_pixel_rect(window, region, width, height))
        .map(|r| {
            let (x, y) = (r.x.saturating_sub(1), r.y.saturating_sub(1));
            PixelRect {
                x,
                y,
                width: (r.x + r.width + 1).min(width) - x,
                height: (r.y + r.height + 1).min(height) - y,
            }
        })
        .collect();
    blackout_rgba(image, width, height, &rects)?;
    Ok(rects)
}

/// Blacks out every password field of `nodes` in an image of `window`. `nodes`
/// must describe the window as it was when the image was taken. A field the
/// platform calls a password but gives no place for cannot be covered, so the
/// image is refused.
pub fn mask_password_fields(
    window: &Window,
    image: &mut RgbaImage,
    nodes: &[Node],
) -> Result<Vec<PixelRect>> {
    let fields = || nodes.iter().filter(|n| is_password_node(n));
    if fields().next().is_none() {
        return Ok(Vec::new());
    }
    let unplaced = |n: &Node| {
        n.password
            && n.bounds.is_none_or(|b| {
                ![b.x, b.y, b.width, b.height]
                    .into_iter()
                    .all(f64::is_finite)
            })
    };
    if !window.bounds.valid() || fields().any(unplaced) {
        return Err(err(
            "mask_bounds_missing",
            "A password field has no bounds, so its pixels cannot be hidden",
        ));
    }
    mask_regions(window, image, fields().filter_map(|n| n.bounds))
}

/// Blacks out every rectangle in `rects` inside an RGBA8 pixel buffer in-place
/// before PNG/JPEG encoding. Never panics on short buffers or out-of-bounds rects.
pub fn blackout_rgba(rgba: &mut [u8], width: u32, height: u32, rects: &[PixelRect]) -> Result<()> {
    let expected = (width as usize)
        .checked_mul(height as usize)
        .and_then(|px| px.checked_mul(4))
        .ok_or_else(|| err("image_limit", "RGBA buffer dimensions overflow"))?;
    if rgba.len() < expected {
        return Err(err(
            "capture_failed",
            format!(
                "RGBA buffer too short for blackout: got {} bytes, need {expected}",
                rgba.len()
            ),
        ));
    }
    let w = width as usize;
    let h = height as usize;
    for rect in rects {
        let x0 = (rect.x as usize).min(w);
        let y0 = (rect.y as usize).min(h);
        let x1 = (rect.x as usize).saturating_add(rect.width as usize).min(w);
        let y1 = (rect.y as usize)
            .saturating_add(rect.height as usize)
            .min(h);
        if x1 <= x0 || y1 <= y0 {
            continue;
        }
        for y in y0..y1 {
            let row_start = (y * w + x0) * 4;
            let row_end = (y * w + x1) * 4;
            for px in rgba[row_start..row_end].as_chunks_mut::<4>().0 {
                px[0] = 0;
                px[1] = 0;
                px[2] = 0;
                px[3] = 255;
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_window(pid: u32, start_time: u64) -> Window {
        Window {
            pid,
            window_id: 42,
            title: "Jarvis Bank — North Cooperative".into(),
            process_identity: format!("{pid}:{start_time}:/usr/bin/jarvis-bank"),
            bounds: Bounds {
                x: 100.0,
                y: 100.0,
                width: 200.0,
                height: 100.0,
            },
            foreground: true,
            scale: 1.0,
        }
    }

    #[test]
    fn target_binding_blocks_pid_reuse() {
        let binding = TargetBinding::new(1234, 999_001).unwrap();
        let original = sample_window(1234, 999_001);
        assert!(binding.verify_window(&original).is_ok());

        // Same PID, different start_time (PID reused by OS).
        let reused = sample_window(1234, 999_999);
        let failure = binding.verify_window(&reused).unwrap_err();
        assert_eq!(failure.code, "process_changed");
    }

    #[test]
    fn capture_plan_masks_pre_and_post_grab_password_managers_and_unfocused_web_passwords() {
        let target = sample_window(1234, 999_001);
        let binding = TargetBinding::from_process_identity(&target.process_identity).unwrap();

        let pre_windows = vec![VisibleWindow {
            pid: 5000,
            start_time: 10,
            app_name: "1Password".into(),
            title: "1Password — Quick Access".into(),
            bounds: Bounds {
                x: 110.0,
                y: 110.0,
                width: 40.0,
                height: 20.0,
            },
            z_order: 0,
        }];

        // Unfocused web password field inside target window (PR #3608).
        let nodes = vec![Node {
            id: "pw1".into(),
            role: "text_field".into(),
            name: "Account Password".into(),
            value: None,
            identifier: Some("current-password".into()),
            parent: None,
            bounds: Some(Bounds {
                x: 200.0,
                y: 150.0,
                width: 50.0,
                height: 20.0,
            }),
            enabled: true,
            editable: true,
            actions: vec![],
            handle: crate::NodeHandle::os_path(vec![0]),
            ..Node::default()
        }];

        let mut plan = CapturePlan::build(&target, &binding, &pre_windows, &nodes).unwrap();
        assert_eq!(plan.hide.len(), 2);

        // A second password manager pops up during the pixel grab.
        let post_windows = vec![VisibleWindow {
            pid: 5001,
            start_time: 20,
            app_name: "Bitwarden".into(),
            title: "Unlock Vault".into(),
            bounds: Bounds {
                x: 120.0,
                y: 160.0,
                width: 30.0,
                height: 20.0,
            },
            z_order: 0,
        }];
        let after = hidden_after_grab(&target, &post_windows);
        assert_eq!(after.len(), 1);
        plan.merge_hidden_after_grab(&after);
        assert_eq!(plan.hide.len(), 3);

        // Fill RGBA buffer with non-black pixels and verify all 3 regions are blacked out.
        let mut rgba = vec![200u8; 200 * 100 * 4];
        blackout_rgba(&mut rgba, 200, 100, &plan.hide).unwrap();

        // Inside 1Password rect (x=15, y=15) -> blacked out.
        let idx_1p = (15 * 200 + 15) * 4;
        assert_eq!(&rgba[idx_1p..idx_1p + 4], &[0, 0, 0, 255]);

        // Inside unfocused web password field (x=110, y=55) -> blacked out.
        let idx_pw = (55 * 200 + 110) * 4;
        assert_eq!(&rgba[idx_pw..idx_pw + 4], &[0, 0, 0, 255]);

        // Inside post-grab Bitwarden rect (x=25, y=65) -> blacked out.
        let idx_bw = (65 * 200 + 25) * 4;
        assert_eq!(&rgba[idx_bw..idx_bw + 4], &[0, 0, 0, 255]);

        // Outside all hidden rects (x=5, y=5) -> preserved.
        let idx_ok = (5 * 200 + 5) * 4;
        assert_eq!(&rgba[idx_ok..idx_ok + 4], &[200, 200, 200, 200]);
    }

    #[test]
    fn blackout_rgba_returns_error_on_short_buffer() {
        let mut short = vec![0u8; 16];
        let err = blackout_rgba(&mut short, 10, 10, &[]).unwrap_err();
        assert_eq!(err.code, "capture_failed");
    }
}
