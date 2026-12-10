use crate::{
    Action, ActionKind, Bounds, DesktopError, MAX_IMAGE_PIXELS, Node, Result, Screenshot, Window,
    sha256_hex,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use image::{ImageFormat, ImageReader, Limits, Rgba, RgbaImage};
use serde::{Deserialize, Serialize};
use std::io::Cursor;

const MAX_TEMPLATE_BYTES: usize = 96 * 1024;
const MAX_CANDIDATES: u64 = 1_000_000;
const MAX_COMPARISONS: u64 = 64_000_000;

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct PixelRect {
    pub x: u32,
    pub y: u32,
    pub width: u32,
    pub height: u32,
}

const REDACTED_TEXT: &str = "[redacted]";
const MASK_COLOR: Rgba<u8> = Rgba([20, 20, 24, 255]);

impl PixelRect {
    pub fn inside(self, width: u32, height: u32) -> bool {
        self.width > 0
            && self.height > 0
            && self.x.checked_add(self.width).is_some_and(|v| v <= width)
            && self.y.checked_add(self.height).is_some_and(|v| v <= height)
    }

    fn inside_rect(self, outer: Self) -> bool {
        self.width > 0
            && self.height > 0
            && self.x >= outer.x
            && self.y >= outer.y
            && self
                .x
                .checked_add(self.width)
                .zip(outer.x.checked_add(outer.width))
                .is_some_and(|(inner_end, outer_end)| inner_end <= outer_end)
            && self
                .y
                .checked_add(self.height)
                .zip(outer.y.checked_add(outer.height))
                .is_some_and(|(inner_end, outer_end)| inner_end <= outer_end)
    }

    pub fn overlaps(self, other: Self) -> bool {
        if self.width == 0 || self.height == 0 || other.width == 0 || other.height == 0 {
            return false;
        }
        let sx1 = u64::from(self.x) + u64::from(self.width);
        let sy1 = u64::from(self.y) + u64::from(self.height);
        let ox1 = u64::from(other.x) + u64::from(other.width);
        let oy1 = u64::from(other.y) + u64::from(other.height);
        u64::from(self.x) < ox1
            && u64::from(other.x) < sx1
            && u64::from(self.y) < oy1
            && u64::from(other.y) < sy1
    }
}

/// Projects a sensitive node's window-space bounds into frame pixel coordinates
/// using the exact same floor/ceil + 2px padding and frame intersection rule as
/// Go's `sensitivePixelRect` across integer and non-integer HiDPI scales.
pub fn sensitive_pixel_rect(
    node_bounds: Option<Bounds>,
    window_bounds: Bounds,
    width: u32,
    height: u32,
) -> Result<Option<PixelRect>> {
    let Some(bounds) = node_bounds.filter(|b| b.valid()) else {
        return Err(failure(
            "protected_region",
            "Sensitive region has no reliable bounds",
        ));
    };
    if !window_bounds.valid() || width == 0 || height == 0 {
        return Err(failure(
            "protected_region",
            "Capture geometry is unavailable for protected region projection",
        ));
    }
    let sx = f64::from(width) / window_bounds.width;
    let sy = f64::from(height) / window_bounds.height;
    let x0_f = ((bounds.x - window_bounds.x) * sx).floor() - 2.0;
    let y0_f = ((bounds.y - window_bounds.y) * sy).floor() - 2.0;
    let x1_f = ((bounds.x + bounds.width - window_bounds.x) * sx).ceil() + 2.0;
    let y1_f = ((bounds.y + bounds.height - window_bounds.y) * sy).ceil() + 2.0;
    if ![x0_f, y0_f, x1_f, y1_f].into_iter().all(f64::is_finite) {
        return Err(failure(
            "protected_region",
            "Sensitive region projection is not finite",
        ));
    }
    let x0 = x0_f.clamp(0.0, f64::from(width)) as u32;
    let y0 = y0_f.clamp(0.0, f64::from(height)) as u32;
    let x1 = x1_f.clamp(0.0, f64::from(width)) as u32;
    let y1 = y1_f.clamp(0.0, f64::from(height)) as u32;
    if x1 <= x0 || y1 <= y0 {
        return Ok(None);
    }
    Ok(Some(PixelRect {
        x: x0,
        y: y0,
        width: x1 - x0,
        height: y1 - y0,
    }))
}

fn is_protected_node(node: &Node) -> bool {
    if node.value.as_deref() == Some(REDACTED_TEXT) {
        return true;
    }
    let role = node.role.to_ascii_lowercase();
    role.contains("password") || role.contains("secure")
}

/// Computes projected pixel rectangles for intrinsically protected controls
/// (password/secure text fields and already-redacted nodes) in `nodes`.
pub fn protected_node_rects(
    window_bounds: Bounds,
    nodes: &[Node],
    width: u32,
    height: u32,
) -> Result<Vec<PixelRect>> {
    let mut rects = Vec::new();
    for node in nodes {
        if is_protected_node(node)
            && let Some(rect) = sensitive_pixel_rect(node.bounds, window_bounds, width, height)?
        {
            rects.push(rect);
        }
    }
    Ok(rects)
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PixelPoint {
    pub x: u32,
    pub y: u32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct VisualAnchor {
    pub png_base64: String,
    pub sha256: String,
    pub width: u32,
    pub height: u32,
    pub frame_width: u32,
    pub frame_height: u32,
    pub window_width: f64,
    pub window_height: f64,
    pub scale: f64,
    pub search: PixelRect,
    pub click: PixelPoint,
}

impl VisualAnchor {
    pub fn validate(&self) -> Result<()> {
        if !(8..=128).contains(&self.width)
            || !(8..=128).contains(&self.height)
            || self.png_base64.is_empty()
            || self.png_base64.len() > MAX_TEMPLATE_BYTES.div_ceil(3) * 4
            || self.sha256.len() != 64
            || !self
                .sha256
                .bytes()
                .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c))
            || !self.window_width.is_finite()
            || self.window_width <= 0.0
            || !self.window_height.is_finite()
            || self.window_height <= 0.0
            || !self.scale.is_finite()
            || self.scale <= 0.0
            || self.scale > 8.0
            || self.frame_width == 0
            || self.frame_height == 0
            || u64::from(self.frame_width) * u64::from(self.frame_height) > MAX_IMAGE_PIXELS as u64
            || !self.search.inside(self.frame_width, self.frame_height)
            || self.search.width < self.width
            || self.search.height < self.height
            || self.click.x >= self.width
            || self.click.y >= self.height
        {
            return Err(failure(
                "visual_invalid",
                "Invalid or oversized visual anchor, geometry, digest, or click offset",
            ));
        }
        let candidates = u64::from(self.search.width - self.width + 1)
            * u64::from(self.search.height - self.height + 1);
        if candidates > MAX_CANDIDATES {
            return Err(failure(
                "visual_search_limit",
                "Visual search exceeds one million candidate placements",
            ));
        }
        Ok(())
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct VisualMatch {
    pub target_id: String,
    pub anchor_sha256: String,
    // Private broker/worker binding. Public responses omit the raw frame digest;
    // hosts may publish a digest computed from their sanitized observation.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub frame_sha256: String,
    pub matched: PixelRect,
    pub screen_bounds: Bounds,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum ResolvedTarget {
    Semantic { node: Node },
    Visual { visual: VisualMatch },
}
impl ResolvedTarget {
    pub fn id(&self) -> &str {
        match self {
            Self::Semantic { node } => &node.id,
            Self::Visual { visual } => &visual.target_id,
        }
    }
}

fn failure(code: &str, message: &str) -> DesktopError {
    DesktopError::new(code, message)
}

fn decode_png(
    encoded: &str,
    width: u32,
    height: u32,
    max_bytes: usize,
) -> Result<(Vec<u8>, RgbaImage)> {
    if encoded.len() > max_bytes.div_ceil(3) * 4 {
        return Err(failure("image_limit", "Encoded PNG exceeds limit"));
    }
    let bytes = STANDARD
        .decode(encoded)
        .map_err(|_| failure("visual_invalid", "PNG base64 is invalid"))?;
    if bytes.len() > max_bytes {
        return Err(failure("image_limit", "PNG exceeds byte limit"));
    }
    let mut reader = ImageReader::with_format(Cursor::new(&bytes), ImageFormat::Png);
    let mut limits = Limits::default();
    limits.max_image_width = Some(width);
    limits.max_image_height = Some(height);
    limits.max_alloc =
        Some((u64::from(width) * u64::from(height) * 16).saturating_add(1024 * 1024));
    reader.limits(limits);
    let image = reader
        .decode()
        .map_err(|_| {
            failure(
                "visual_invalid",
                "PNG could not be decoded within its declared dimensions",
            )
        })?
        .into_rgba8();
    if image.width() != width || image.height() != height {
        return Err(failure(
            "visual_invalid",
            "PNG dimensions differ from the declared frame or template",
        ));
    }
    Ok((bytes, image))
}

fn validate_frame_geometry(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
) -> Result<()> {
    anchor.validate()?;
    if !window.bounds.valid()
        || capture.mime_type != "image/png"
        || capture.width != anchor.frame_width
        || capture.height != anchor.frame_height
        || window.bounds.width != anchor.window_width
        || window.bounds.height != anchor.window_height
        || window.scale != anchor.scale
    {
        return Err(failure(
            "visual_geometry_changed",
            "Visual anchor frame, window dimensions, or scale changed",
        ));
    }
    Ok(())
}

fn decode_and_hash_frame(capture: &Screenshot) -> Result<(RgbaImage, String)> {
    let (_, frame) = decode_png(
        &capture.base64,
        capture.width,
        capture.height,
        12 * 1024 * 1024,
    )?;
    let frame_hash = sha256_hex(frame.as_raw());
    Ok((frame, frame_hash))
}

fn matched_frame(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
    protected: &[PixelRect],
) -> Result<(PixelRect, String)> {
    validate_frame_geometry(window, capture, anchor)?;
    let (template_bytes, template) = decode_png(
        &anchor.png_base64,
        anchor.width,
        anchor.height,
        MAX_TEMPLATE_BYTES,
    )?;
    if sha256_hex(&template_bytes) != anchor.sha256 {
        return Err(failure(
            "visual_invalid",
            "Visual anchor PNG digest differs",
        ));
    }
    let first = template.get_pixel(0, 0);
    if template.pixels().any(|p| p[3] != 255) || template.pixels().all(|p| p == first) {
        return Err(failure(
            "visual_invalid",
            "A visual anchor must be opaque and nonuniform",
        ));
    }
    let (mut frame, frame_hash) = decode_and_hash_frame(capture)?;
    // frame_hash binds the unmasked frame; protected pixels are masked
    // only for the comparison below.
    for rect in protected {
        let x0 = rect.x.min(frame.width());
        let y0 = rect.y.min(frame.height());
        let x1 = rect.x.saturating_add(rect.width).min(frame.width());
        let y1 = rect.y.saturating_add(rect.height).min(frame.height());
        for py in y0..y1 {
            for px in x0..x1 {
                frame.put_pixel(px, py, MASK_COLOR);
            }
        }
    }
    let mut found = None;
    let mut compared = 0u64;
    for y in anchor.search.y..=anchor.search.y + anchor.search.height - anchor.height {
        for x in anchor.search.x..=anchor.search.x + anchor.search.width - anchor.width {
            let mut equal = true;
            'pixels: for py in 0..anchor.height {
                for px in 0..anchor.width {
                    compared += 1;
                    if compared > MAX_COMPARISONS {
                        return Err(failure(
                            "visual_search_limit",
                            "Visual search exhausted its pixel comparison budget",
                        ));
                    }
                    if frame.get_pixel(x + px, y + py) != template.get_pixel(px, py) {
                        equal = false;
                        break 'pixels;
                    }
                }
            }
            if equal {
                if found.is_some() {
                    return Err(failure(
                        "target_ambiguous",
                        "More than one exact visual anchor occurs in the declared search region",
                    ));
                }
                found = Some(PixelRect {
                    x,
                    y,
                    width: anchor.width,
                    height: anchor.height,
                });
            }
        }
    }
    Ok((
        found.ok_or_else(|| {
            failure(
                "target_missing",
                "No exact visual anchor occurs in the declared search region",
            )
        })?,
        frame_hash,
    ))
}

fn screen_bounds(window: &Window, anchor: &VisualAnchor, matched: PixelRect) -> Bounds {
    let sx = window.bounds.width / f64::from(anchor.frame_width);
    let sy = window.bounds.height / f64::from(anchor.frame_height);
    Bounds {
        x: window.bounds.x + f64::from(matched.x) * sx,
        y: window.bounds.y + f64::from(matched.y) * sy,
        width: f64::from(matched.width) * sx,
        height: f64::from(matched.height) * sy,
    }
}

pub fn resolve_visual(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
    observation_id: &str,
) -> Result<VisualMatch> {
    resolve_visual_with_protected(window, capture, anchor, observation_id, &[])
}

pub fn resolve_visual_with_protected(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
    observation_id: &str,
    protected: &[PixelRect],
) -> Result<VisualMatch> {
    if observation_id.is_empty() || observation_id.len() > 160 {
        return Err(failure(
            "invalid_request",
            "Visual resolution requires a bounded observation identity",
        ));
    }
    let (matched, frame_sha256) = matched_frame(window, capture, anchor, protected)?;
    let binding = serde_json::to_vec(&(observation_id, window, anchor, matched, &frame_sha256))
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    Ok(VisualMatch {
        target_id: format!("visual-{}", sha256_hex(binding)),
        anchor_sha256: anchor.sha256.clone(),
        frame_sha256,
        matched,
        screen_bounds: screen_bounds(window, anchor, matched),
    })
}

// Fresh pixels, exact match position and the reviewed full frame must all agree.
// Platform adapters must still verify foreground ownership and the native hit
// recipient immediately before dispatch. No AX node is fabricated for a match.
pub fn revalidate_visual(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
    expected: &VisualMatch,
    action: &Action,
) -> Result<(f64, f64)> {
    action.validate()?;
    if !matches!(action.kind, ActionKind::Click)
        || action.x.is_some()
        || action.y.is_some()
        || action.text.is_some()
        || action.scroll_y.is_some()
        || action.target_id != expected.target_id
        || expected.anchor_sha256 != anchor.sha256
    {
        return Err(failure(
            "invalid_action",
            "Visual targets accept only their bound click offset",
        ));
    }
    validate_frame_geometry(window, capture, anchor)?;
    let matched = expected.matched;
    if expected.frame_sha256.is_empty()
        || matched.width != anchor.width
        || matched.height != anchor.height
        || !matched.inside_rect(anchor.search)
        || !screen_bounds(window, anchor, matched).near(expected.screen_bounds, 0.0)
    {
        return Err(failure(
            "visual_state_changed",
            "Scoped pixels or anchor position changed after approval; observe and approve again",
        ));
    }
    let (_, frame_hash) = decode_and_hash_frame(capture)?;
    if frame_hash != expected.frame_sha256 {
        return Err(failure(
            "visual_state_changed",
            "Scoped pixels or anchor position changed after approval; observe and approve again",
        ));
    }
    let x = (window.bounds.x
        + f64::from(matched.x + anchor.click.x) * window.bounds.width
            / f64::from(anchor.frame_width))
    .round();
    let y = (window.bounds.y
        + f64::from(matched.y + anchor.click.y) * window.bounds.height
            / f64::from(anchor.frame_height))
    .round();
    if x < f64::from(i32::MIN)
        || x > f64::from(i32::MAX)
        || y < f64::from(i32::MIN)
        || y > f64::from(i32::MAX)
        || !window.bounds.contains(x, y)
        || !expected.screen_bounds.contains(x, y)
    {
        return Err(failure(
            "outside_target",
            "Visual click must remain in the exact attached target",
        ));
    }
    Ok((x, y))
}

#[cfg(test)]
mod tests {
    use super::{
        MAX_COMPARISONS, PixelPoint, PixelRect, VisualAnchor, VisualMatch, resolve_visual,
        revalidate_visual, screen_bounds,
    };
    use crate::{Action, ActionKind, Bounds, Effect, Screenshot, Selector, Window, sha256_hex};
    use base64::{Engine, engine::general_purpose::STANDARD};
    use image::{DynamicImage, ImageFormat, Rgba, RgbaImage};
    use std::io::Cursor;

    fn png(image: &RgbaImage) -> Vec<u8> {
        let mut out = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(image.clone())
            .write_to(&mut out, ImageFormat::Png)
            .unwrap();
        out.into_inner()
    }
    fn fixture() -> (Window, Screenshot, VisualAnchor, RgbaImage, RgbaImage) {
        let mut template = RgbaImage::from_pixel(8, 8, Rgba([80, 120, 160, 255]));
        template.put_pixel(3, 4, Rgba([240, 20, 40, 255]));
        let mut frame = RgbaImage::from_pixel(64, 64, Rgba([0, 0, 0, 255]));
        image::imageops::replace(&mut frame, &template, 10, 12);
        let window = Window {
            pid: 42,
            window_id: 7,
            title: "fixture".into(),
            process_identity: "fixture-process".into(),
            bounds: Bounds {
                x: -4.,
                y: -10.,
                width: 32.,
                height: 32.,
            },
            foreground: true,
            scale: 2.,
        };
        let bytes = png(&template);
        let anchor = VisualAnchor {
            png_base64: STANDARD.encode(&bytes),
            sha256: sha256_hex(&bytes),
            width: 8,
            height: 8,
            frame_width: 64,
            frame_height: 64,
            window_width: 32.,
            window_height: 32.,
            scale: 2.,
            search: PixelRect {
                x: 0,
                y: 0,
                width: 64,
                height: 64,
            },
            click: PixelPoint { x: 4, y: 4 },
        };
        let capture = Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(png(&frame)),
            width: 64,
            height: 64,
        };
        (window, capture, anchor, frame, template)
    }
    fn action(target_id: String) -> Action {
        Action {
            action_id: "click".into(),
            observation_id: "o".into(),
            target_id,
            kind: ActionKind::Click,
            text: None,
            x: None,
            y: None,
            scroll_y: None,
            effect: Effect::Read,
            approval_id: Some("grant".into()),
        }
    }

    #[test]
    fn canonical_go_encoded_anchor_fixture_matches_native_rgba() {
        let anchor: VisualAnchor =
            serde_json::from_str(include_str!("../tests/fixtures/visual-anchor.json")).unwrap();
        let (window, capture, _, _, _) = fixture();
        let result = resolve_visual(&window, &capture, &anchor, "cross-language").unwrap();
        assert_eq!(result.anchor_sha256, anchor.sha256);
        assert_eq!(
            result.matched,
            PixelRect {
                x: 10,
                y: 12,
                width: 8,
                height: 8
            }
        );
    }

    #[test]
    fn unique_visual_match_binds_observation_and_maps_negative_origin_retina_pixels() {
        let (window, capture, anchor, _, _) = fixture();
        let matched = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        assert_eq!(
            matched.matched,
            PixelRect {
                x: 10,
                y: 12,
                width: 8,
                height: 8
            }
        );
        assert_eq!(
            revalidate_visual(
                &window,
                &capture,
                &anchor,
                &matched,
                &action(matched.target_id.clone())
            )
            .unwrap(),
            (3., -2.)
        );
        assert_ne!(
            matched.target_id,
            resolve_visual(&window, &capture, &anchor, "next-observation")
                .unwrap()
                .target_id
        );
    }

    #[test]
    fn missing_and_duplicated_visual_anchors_are_distinct_refusals() {
        let (window, mut capture, anchor, mut frame, template) = fixture();
        image::imageops::replace(&mut frame, &template, 30, 30);
        capture.base64 = STANDARD.encode(png(&frame));
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "o")
                .unwrap_err()
                .code,
            "target_ambiguous"
        );
        frame.fill(0);
        capture.base64 = STANDARD.encode(png(&frame));
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "o")
                .unwrap_err()
                .code,
            "target_missing"
        );
    }

    #[test]
    fn changed_pixels_outside_anchor_invalidate_reviewed_visual_state() {
        let (window, mut capture, anchor, mut frame, _) = fixture();
        let matched = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        frame.put_pixel(0, 0, Rgba([1, 0, 0, 255]));
        capture.base64 = STANDARD.encode(png(&frame));
        assert_eq!(
            revalidate_visual(
                &window,
                &capture,
                &anchor,
                &matched,
                &action(matched.target_id.clone())
            )
            .unwrap_err()
            .code,
            "visual_state_changed"
        );
    }

    #[test]
    fn visual_action_rejects_coordinate_override_and_non_click() {
        let (window, capture, anchor, _, _) = fixture();
        let matched = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        let mut a = action(matched.target_id.clone());
        a.x = Some(2.);
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &matched, &a)
                .unwrap_err()
                .code,
            "invalid_action"
        );
        a.x = None;
        a.kind = ActionKind::Press;
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &matched, &a)
                .unwrap_err()
                .code,
            "invalid_action"
        );
    }

    #[test]
    fn visual_digest_dimensions_scale_and_mixed_selectors_fail_closed() {
        let (window, capture, mut anchor, _, _) = fixture();
        anchor.sha256 = "0".repeat(64);
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "o")
                .unwrap_err()
                .code,
            "visual_invalid"
        );
        let (_, _, mut anchor, _, _) = fixture();
        anchor.scale = 1.;
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "o")
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );
        let (_, _, mut anchor, _, _) = fixture();
        anchor.width = 9;
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "o")
                .unwrap_err()
                .code,
            "visual_invalid"
        );
        let (_, _, anchor, _, _) = fixture();
        assert!(
            Selector {
                name: Some("button".into()),
                visual: Some(anchor),
                ..Selector::default()
            }
            .validate()
            .is_err()
        );
    }

    #[test]
    fn invisible_or_uniform_visual_templates_are_rejected() {
        let (window, capture, mut anchor, _, mut template) = fixture();
        for color in [[1, 1, 1, 255], [1, 1, 1, 0]] {
            for pixel in template.pixels_mut() {
                *pixel = Rgba(color);
            }
            let bytes = png(&template);
            anchor.png_base64 = STANDARD.encode(&bytes);
            anchor.sha256 = sha256_hex(bytes);
            assert_eq!(
                resolve_visual(&window, &capture, &anchor, "o")
                    .unwrap_err()
                    .code,
                "visual_invalid"
            );
        }
    }

    #[test]
    fn search_work_limit_is_not_reported_as_a_missing_or_unique_match() {
        let (mut window, mut capture, mut anchor, _, _) = fixture();
        let mut template = RgbaImage::from_pixel(128, 128, Rgba([0, 0, 0, 255]));
        template.put_pixel(127, 127, Rgba([1, 0, 0, 255]));
        let frame = RgbaImage::from_pixel(256, 256, Rgba([0, 0, 0, 255]));
        let bytes = png(&template);
        anchor.png_base64 = STANDARD.encode(&bytes);
        anchor.sha256 = sha256_hex(bytes);
        anchor.width = 128;
        anchor.height = 128;
        anchor.frame_width = 256;
        anchor.frame_height = 256;
        anchor.window_width = 128.;
        anchor.window_height = 128.;
        anchor.search = PixelRect {
            x: 0,
            y: 0,
            width: 256,
            height: 256,
        };
        window.bounds.width = 128.;
        window.bounds.height = 128.;
        capture.width = 256;
        capture.height = 256;
        capture.base64 = STANDARD.encode(png(&frame));
        let worst_case = u64::from(anchor.search.width - anchor.width + 1)
            * u64::from(anchor.search.height - anchor.height + 1)
            * u64::from(anchor.width)
            * u64::from(anchor.height);
        assert!(worst_case > MAX_COMPARISONS);
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "o")
                .unwrap_err()
                .code,
            "visual_search_limit"
        );
    }

    #[test]
    fn changed_pixels_inside_anchor_invalidate_reviewed_visual_state() {
        let (window, mut capture, anchor, mut frame, _) = fixture();
        let matched = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        // Mutate a pixel inside the matched anchor at (10, 12)..(18, 20).
        frame.put_pixel(13, 16, Rgba([0, 255, 0, 255]));
        capture.base64 = STANDARD.encode(png(&frame));
        assert_eq!(
            revalidate_visual(
                &window,
                &capture,
                &anchor,
                &matched,
                &action(matched.target_id.clone())
            )
            .unwrap_err()
            .code,
            "visual_state_changed"
        );
    }

    #[test]
    fn revalidate_rejects_tampered_match_bounds_and_empty_digest() {
        let (mut window, capture, anchor, _, _) = fixture();
        let matched = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        let act = action(matched.target_id.clone());

        // Wrong matched dimensions
        let mut bad_dims = matched.clone();
        bad_dims.matched.width = 9;
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &bad_dims, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Matched rect outside anchor.search
        let mut narrow_anchor = anchor.clone();
        narrow_anchor.search = PixelRect {
            x: 10,
            y: 12,
            width: 8,
            height: 8,
        };
        let mut outside_search = matched.clone();
        outside_search.matched.x = 0;
        outside_search.screen_bounds =
            screen_bounds(&window, &narrow_anchor, outside_search.matched);
        assert_eq!(
            revalidate_visual(&window, &capture, &narrow_anchor, &outside_search, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Overflowing matched rect coordinates
        let mut overflow_rect = matched.clone();
        overflow_rect.matched.x = u32::MAX;
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &overflow_rect, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Tampered screen_bounds
        let mut bad_bounds = matched.clone();
        bad_bounds.screen_bounds.x += 1.0;
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &bad_bounds, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Empty frame_sha256
        let mut empty_digest = matched.clone();
        empty_digest.frame_sha256.clear();
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &empty_digest, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Window moved on screen without changing size
        window.bounds.x += 5.0;
        assert_eq!(
            revalidate_visual(&window, &capture, &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );
    }

    #[test]
    fn revalidate_rejects_geometry_mismatches() {
        let (window, capture, anchor, _, _) = fixture();
        let matched = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        let act = action(matched.target_id.clone());

        let mut bad_scale = window.clone();
        bad_scale.scale = 1.0;
        assert_eq!(
            revalidate_visual(&bad_scale, &capture, &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        let mut bad_window = window.clone();
        bad_window.bounds.width = 64.0;
        assert_eq!(
            revalidate_visual(&bad_window, &capture, &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        let mut bad_capture = capture.clone();
        bad_capture.mime_type = "image/jpeg".into();
        assert_eq!(
            revalidate_visual(&window, &bad_capture, &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        let mut bad_frame_dims = capture.clone();
        bad_frame_dims.width = 63;
        assert_eq!(
            revalidate_visual(&window, &bad_frame_dims, &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );
    }

    #[test]
    fn revalidate_short_circuits_large_search_region_without_scanning_pixels() {
        let (mut window, mut capture, mut anchor, _, _) = fixture();
        let mut template = RgbaImage::from_pixel(128, 128, Rgba([0, 0, 0, 255]));
        template.put_pixel(127, 127, Rgba([1, 0, 0, 255]));
        let mut frame = RgbaImage::from_pixel(256, 256, Rgba([0, 0, 0, 255]));
        image::imageops::replace(&mut frame, &template, 16, 24);
        let bytes = png(&template);
        anchor.png_base64 = STANDARD.encode(&bytes);
        anchor.sha256 = sha256_hex(&bytes);
        anchor.width = 128;
        anchor.height = 128;
        anchor.frame_width = 256;
        anchor.frame_height = 256;
        anchor.window_width = 128.;
        anchor.window_height = 128.;
        anchor.search = PixelRect {
            x: 0,
            y: 0,
            width: 256,
            height: 256,
        };
        anchor.click = PixelPoint { x: 64, y: 64 };
        window.bounds = Bounds {
            x: 10.,
            y: 20.,
            width: 128.,
            height: 128.,
        };
        capture.width = 256;
        capture.height = 256;
        capture.base64 = STANDARD.encode(png(&frame));

        let worst_case = u64::from(anchor.search.width - anchor.width + 1)
            * u64::from(anchor.search.height - anchor.height + 1)
            * u64::from(anchor.width)
            * u64::from(anchor.height);
        assert!(worst_case > MAX_COMPARISONS);

        let matched_rect = PixelRect {
            x: 16,
            y: 24,
            width: 128,
            height: 128,
        };
        let expected = VisualMatch {
            target_id: "visual-large-search-test".into(),
            anchor_sha256: anchor.sha256.clone(),
            frame_sha256: sha256_hex(frame.as_raw()),
            matched: matched_rect,
            screen_bounds: screen_bounds(&window, &anchor, matched_rect),
        };
        let act = action(expected.target_id.clone());

        let (x, y) = revalidate_visual(&window, &capture, &anchor, &expected, &act).unwrap();
        assert_eq!((x, y), (50., 64.));
    }

    #[test]
    fn sensitive_pixel_rect_matches_go_projection_across_hidpi_scales() {
        use super::{protected_node_rects, sensitive_pixel_rect};
        use crate::Node;

        // Non-integer HiDPI 1.5x scale: window (10, 20, 100x80) -> 150x120 pixels.
        let win = Bounds {
            x: 10.0,
            y: 20.0,
            width: 100.0,
            height: 80.0,
        };
        let node = Bounds {
            x: 15.0,
            y: 25.0,
            width: 20.0,
            height: 10.0,
        };
        assert_eq!(
            sensitive_pixel_rect(Some(node), win, 150, 120).unwrap(),
            Some(PixelRect {
                x: 5,
                y: 5,
                width: 35,
                height: 20,
            })
        );

        // Non-integer HiDPI 1.25x scale with negative window origin.
        let neg_win = Bounds {
            x: -20.0,
            y: -10.0,
            width: 80.0,
            height: 80.0,
        };
        let neg_node = Bounds {
            x: -10.5,
            y: -2.2,
            width: 12.4,
            height: 8.4,
        };
        // sx = 100/80 = 1.25, sy = 1.25
        // x0 = floor(9.5*1.25) - 2 = floor(11.875) - 2 = 9
        // y0 = floor(7.8*1.25) - 2 = floor(9.75) - 2 = 7
        // x1 = ceil(21.9*1.25) + 2 = ceil(27.375) + 2 = 30
        // y1 = ceil(16.2*1.25) + 2 = ceil(20.25) + 2 = 23
        assert_eq!(
            sensitive_pixel_rect(Some(neg_node), neg_win, 100, 100).unwrap(),
            Some(PixelRect {
                x: 9,
                y: 7,
                width: 21,
                height: 16,
            })
        );

        // Wholly off-screen sensitive control yields None (empty intersection).
        let offscreen = Bounds {
            x: 200.0,
            y: 200.0,
            width: 10.0,
            height: 10.0,
        };
        assert_eq!(
            sensitive_pixel_rect(Some(offscreen), win, 150, 120).unwrap(),
            None
        );

        // Missing or invalid bounds fail closed with protected_region.
        assert_eq!(
            sensitive_pixel_rect(None, win, 150, 120).unwrap_err().code,
            "protected_region"
        );

        // protected_node_rects detects password/secure roles and [redacted] values.
        let nodes = vec![
            Node {
                id: "n1".into(),
                role: "password_text".into(),
                name: "Pass".into(),
                value: None,
                identifier: None,
                parent: None,
                bounds: Some(node),
                enabled: true,
                editable: true,
                actions: vec![],
                native_path: vec![0],
            },
            Node {
                id: "n2".into(),
                role: "text_field".into(),
                name: "Public".into(),
                value: Some("visible".into()),
                identifier: None,
                parent: None,
                bounds: Some(node),
                enabled: true,
                editable: true,
                actions: vec![],
                native_path: vec![1],
            },
            Node {
                id: "n3".into(),
                role: "text_field".into(),
                name: "Secret".into(),
                value: Some("[redacted]".into()),
                identifier: None,
                parent: None,
                bounds: Some(node),
                enabled: true,
                editable: false,
                actions: vec![],
                native_path: vec![2],
            },
        ];
        let rects = protected_node_rects(win, &nodes, 150, 120).unwrap();
        assert_eq!(rects.len(), 2);
    }

    #[test]
    fn resolve_visual_with_protected_masks_protected_pixels_before_matching() {
        use super::resolve_visual_with_protected;

        let (window, capture, anchor, _, _) = fixture();
        // Masking the region containing the template prevents matching as a secondary safeguard.
        let overlapping = [PixelRect {
            x: 10,
            y: 12,
            width: 8,
            height: 8,
        }];
        assert_eq!(
            resolve_visual_with_protected(&window, &capture, &anchor, "o", &overlapping)
                .unwrap_err()
                .code,
            "target_missing"
        );

        // Masking an unrelated region still allows matching and preserves the raw full-frame hash.
        let disjoint = [PixelRect {
            x: 40,
            y: 40,
            width: 10,
            height: 10,
        }];
        let unmasked = resolve_visual(&window, &capture, &anchor, "o").unwrap();
        let masked =
            resolve_visual_with_protected(&window, &capture, &anchor, "o", &disjoint).unwrap();
        assert_eq!(masked.matched, unmasked.matched);
        assert_eq!(masked.frame_sha256, unmasked.frame_sha256);
    }
}
