use crate::{
    Action, ActionKind, Bounds, DesktopError, MAX_IMAGE_PIXELS, MAX_SCREENSHOT_BYTES, Node, Result,
    Screenshot, Window, mask_password_fields, sha256_hex,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use image::{ImageFormat, ImageReader, Limits, Rgba, RgbaImage};
use serde::{Deserialize, Serialize};
use std::{collections::HashMap, io::Cursor};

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

impl PixelRect {
    pub(crate) fn inside(self, width: u32, height: u32) -> bool {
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
    #[serde(default)]
    pub scale_tolerance: f64,
    #[serde(default)]
    pub max_channel_diff: u8,
    #[serde(default)]
    pub min_similarity: f64,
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
            || !self.scale_tolerance.is_finite()
            || !(0.0..=1.0).contains(&self.scale_tolerance)
            || self.max_channel_diff > 64
            || (self.min_similarity != 0.0
                && !(MIN_SIMILARITY..=1.0).contains(&self.min_similarity))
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

/// The least share of pixels that can still be called a match. The Go client has
/// the same limit.
const MIN_SIMILARITY: f64 = 0.8;
/// The smallest template, also after scaling, that can identify a control.
const MIN_TEMPLATE: u32 = 8;

#[derive(Debug, Clone, Copy)]
struct ScaledGeometry {
    template_width: u32,
    template_height: u32,
    search: PixelRect,
    click: PixelPoint,
}

fn effective_geometry(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
) -> Result<ScaledGeometry> {
    anchor.validate()?;
    if !window.bounds.valid()
        || capture.mime_type != "image/png"
        || capture.width == 0
        || capture.height == 0
        || u64::from(capture.width) * u64::from(capture.height) > MAX_IMAGE_PIXELS as u64
        || !window.scale.is_finite()
        || window.scale <= 0.0
        || window.scale > 8.0
    {
        return Err(failure(
            "visual_geometry_changed",
            "Visual anchor frame, window dimensions, or scale changed",
        ));
    }
    if anchor.scale_tolerance == 0.0 {
        if capture.width != anchor.frame_width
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
        return Ok(ScaledGeometry {
            template_width: anchor.width,
            template_height: anchor.height,
            search: anchor.search,
            click: anchor.click,
        });
    }
    let rx = f64::from(capture.width) / f64::from(anchor.frame_width);
    let ry = f64::from(capture.height) / f64::from(anchor.frame_height);
    let rscale = window.scale / anchor.scale;
    let rw = window.bounds.width / anchor.window_width;
    let rh = window.bounds.height / anchor.window_height;
    let tol = anchor.scale_tolerance;
    if (rx - 1.0).abs() > tol
        || (ry - 1.0).abs() > tol
        || (rscale - 1.0).abs() > tol
        || (rw - 1.0).abs() > tol
        || (rh - 1.0).abs() > tol
    {
        return Err(failure(
            "visual_geometry_changed",
            "Visual anchor frame, window dimensions, or scale changed beyond tolerance",
        ));
    }
    let template_width = ((f64::from(anchor.width) * rx).round() as u32).clamp(1, capture.width);
    let template_height = ((f64::from(anchor.height) * ry).round() as u32).clamp(1, capture.height);
    if template_width < MIN_TEMPLATE || template_height < MIN_TEMPLATE {
        return Err(failure(
            "visual_geometry_changed",
            "Visual anchor is too small to identify at the current scale",
        ));
    }
    // Hosts check this region for protected pixels first (currentSearch in
    // computer/visual.go); theirs must cover every pixel of this one.
    let sx = ((f64::from(anchor.search.x) * rx).floor() as u32)
        .min(capture.width.saturating_sub(template_width));
    let sy = ((f64::from(anchor.search.y) * ry).floor() as u32)
        .min(capture.height.saturating_sub(template_height));
    let sw = ((f64::from(anchor.search.width) * rx).ceil() as u32)
        .max(template_width)
        .min(capture.width - sx);
    let sh = ((f64::from(anchor.search.height) * ry).ceil() as u32)
        .max(template_height)
        .min(capture.height - sy);
    let search = PixelRect {
        x: sx,
        y: sy,
        width: sw,
        height: sh,
    };
    let candidates = u64::from(search.width - template_width + 1)
        * u64::from(search.height - template_height + 1);
    if candidates > MAX_CANDIDATES {
        return Err(failure(
            "visual_search_limit",
            "Scaled visual search exceeds one million candidate placements",
        ));
    }
    let click = PixelPoint {
        x: ((f64::from(anchor.click.x) * rx).round() as u32).min(template_width - 1),
        y: ((f64::from(anchor.click.y) * ry).round() as u32).min(template_height - 1),
    };
    Ok(ScaledGeometry {
        template_width,
        template_height,
        search,
        click,
    })
}

fn validate_frame_geometry(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
) -> Result<ScaledGeometry> {
    effective_geometry(window, capture, anchor)
}

/// Decodes a captured window image within its declared dimensions.
pub(crate) fn decode_frame(capture: &Screenshot) -> Result<RgbaImage> {
    decode_png(
        &capture.base64,
        capture.width,
        capture.height,
        MAX_SCREENSHOT_BYTES,
    )
    .map(|(_, frame)| frame)
}

fn pixels_within_tolerance(a: &image::Rgba<u8>, b: &image::Rgba<u8>, max_diff: u8) -> bool {
    a[0].abs_diff(b[0]) <= max_diff
        && a[1].abs_diff(b[1]) <= max_diff
        && a[2].abs_diff(b[2]) <= max_diff
        && a[3].abs_diff(b[3]) <= max_diff
}

fn matched_frame(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
) -> Result<(PixelRect, String)> {
    let geom = validate_frame_geometry(window, capture, anchor)?;
    let (template_bytes, raw_template) = decode_png(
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
    let first = raw_template.get_pixel(0, 0);
    if raw_template.pixels().any(|p| p[3] != 255) || raw_template.pixels().all(|p| p == first) {
        return Err(failure(
            "visual_invalid",
            "A visual anchor must be opaque and nonuniform",
        ));
    }
    let template = if geom.template_width != anchor.width || geom.template_height != anchor.height {
        image::imageops::resize(
            &raw_template,
            geom.template_width,
            geom.template_height,
            image::imageops::FilterType::Triangle,
        )
    } else {
        raw_template
    };
    let frame = decode_frame(capture)?;
    let frame_hash = sha256_hex(frame.as_raw());
    let tolerant = anchor.max_channel_diff > 0
        || anchor.min_similarity > 0.0
        || geom.template_width != anchor.width
        || geom.template_height != anchor.height;
    let total_pixels = u64::from(geom.template_width) * u64::from(geom.template_height);
    let min_sim = if anchor.min_similarity > 0.0 {
        anchor.min_similarity
    } else {
        1.0
    };
    let max_mismatches = ((1.0 - min_sim) * total_pixels as f64).floor().max(0.0) as u64;
    // With tolerance, a nearly uniform template would match any flat area of about
    // its color. It must differ from its own background by more than is forgiven.
    if tolerant {
        let mut counts = HashMap::new();
        for pixel in template.pixels() {
            *counts.entry(*pixel).or_insert(0u64) += 1;
        }
        let background = counts
            .into_iter()
            .max_by_key(|(pixel, count)| (*count, pixel.0))
            .map_or(Rgba([0; 4]), |(pixel, _)| pixel);
        let distinct = template
            .pixels()
            .filter(|p| !pixels_within_tolerance(p, &background, anchor.max_channel_diff))
            .count() as u64;
        if distinct <= max_mismatches {
            return Err(failure(
                "visual_invalid",
                "Visual anchor is too uniform for its tolerance",
            ));
        }
    }
    let mut best: Option<(PixelRect, u64)> = None;
    let mut compared = 0u64;
    for y in geom.search.y..=geom.search.y + geom.search.height - geom.template_height {
        for x in geom.search.x..=geom.search.x + geom.search.width - geom.template_width {
            let mut mismatches = 0u64;
            let mut ok = true;
            'pixels: for py in 0..geom.template_height {
                for px in 0..geom.template_width {
                    compared += 1;
                    if compared > MAX_COMPARISONS {
                        return Err(failure(
                            "visual_search_limit",
                            "Visual search exhausted its pixel comparison budget",
                        ));
                    }
                    let fp = frame.get_pixel(x + px, y + py);
                    let tp = template.get_pixel(px, py);
                    let pixel_ok = if anchor.max_channel_diff == 0 {
                        fp == tp
                    } else {
                        pixels_within_tolerance(fp, tp, anchor.max_channel_diff)
                    };
                    if !pixel_ok {
                        mismatches += 1;
                        if mismatches > max_mismatches {
                            ok = false;
                            break 'pixels;
                        }
                    }
                }
            }
            if ok {
                let candidate = PixelRect {
                    x,
                    y,
                    width: geom.template_width,
                    height: geom.template_height,
                };
                if let Some((prev, prev_mismatches)) = best {
                    let overlaps = x.abs_diff(prev.x) < geom.template_width
                        && y.abs_diff(prev.y) < geom.template_height;
                    if !tolerant || !overlaps {
                        return Err(failure(
                            "target_ambiguous",
                            "More than one visual anchor matches in the declared search region",
                        ));
                    }
                    if mismatches < prev_mismatches {
                        best = Some((candidate, mismatches));
                    }
                } else {
                    best = Some((candidate, mismatches));
                }
            }
        }
    }
    Ok((
        best.map(|(rect, _)| rect).ok_or_else(|| {
            failure(
                "target_missing",
                "No visual anchor matches in the declared search region",
            )
        })?,
        frame_hash,
    ))
}

fn screen_bounds_for_frame(
    window: &Window,
    frame_width: u32,
    frame_height: u32,
    matched: PixelRect,
) -> Bounds {
    let sx = window.bounds.width / f64::from(frame_width);
    let sy = window.bounds.height / f64::from(frame_height);
    Bounds {
        x: window.bounds.x + f64::from(matched.x) * sx,
        y: window.bounds.y + f64::from(matched.y) * sy,
        width: f64::from(matched.width) * sx,
        height: f64::from(matched.height) * sy,
    }
}

#[cfg(test)]
fn screen_bounds(window: &Window, anchor: &VisualAnchor, matched: PixelRect) -> Bounds {
    screen_bounds_for_frame(window, anchor.frame_width, anchor.frame_height, matched)
}

pub fn resolve_visual(
    window: &Window,
    capture: &Screenshot,
    anchor: &VisualAnchor,
    observation_id: &str,
) -> Result<VisualMatch> {
    if observation_id.is_empty() || observation_id.len() > 160 {
        return Err(failure(
            "invalid_request",
            "Visual resolution requires a bounded observation identity",
        ));
    }
    let (matched, frame_sha256) = matched_frame(window, capture, anchor)?;
    let binding = serde_json::to_vec(&(observation_id, window, anchor, matched, &frame_sha256))
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    Ok(VisualMatch {
        target_id: format!("visual-{}", sha256_hex(binding)),
        anchor_sha256: anchor.sha256.clone(),
        frame_sha256,
        matched,
        screen_bounds: screen_bounds_for_frame(window, capture.width, capture.height, matched),
    })
}

// Fresh pixels, exact match position and the reviewed full frame must all agree.
// Platform adapters must still verify foreground ownership and the native hit
// recipient immediately before dispatch. No AX node is fabricated for a match.
pub fn revalidate_visual(
    window: &Window,
    capture: &Screenshot,
    nodes: &[Node],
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
    let geom = validate_frame_geometry(window, capture, anchor)?;
    let matched = expected.matched;
    if expected.frame_sha256.is_empty()
        || matched.width != geom.template_width
        || matched.height != geom.template_height
        || !matched.inside_rect(geom.search)
        || !screen_bounds_for_frame(window, capture.width, capture.height, matched)
            .near(expected.screen_bounds, 0.0)
    {
        return Err(failure(
            "visual_state_changed",
            "Scoped pixels or anchor position changed after approval; observe and approve again",
        ));
    }
    // The approved frame had its password fields blacked out, so hide the same
    // ones here: `nodes` were already found equal to the approved ones.
    let mut frame = decode_frame(capture)?;
    mask_password_fields(window, &mut frame, nodes)?;
    let frame_hash = sha256_hex(frame.as_raw());
    if frame_hash != expected.frame_sha256 {
        return Err(failure(
            "visual_state_changed",
            "Scoped pixels or anchor position changed after approval; observe and approve again",
        ));
    }
    let x = (window.bounds.x
        + f64::from(matched.x + geom.click.x) * window.bounds.width / f64::from(capture.width))
    .round();
    let y = (window.bounds.y
        + f64::from(matched.y + geom.click.y) * window.bounds.height / f64::from(capture.height))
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
            scale_tolerance: 0.0,
            max_channel_diff: 0,
            min_similarity: 0.0,
        };
        let capture = Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(png(&frame)),
            width: 64,
            height: 64,
            delta_rect: None,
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
            modifiers: None,
            key: None,
            argv: None,
            script: None,
            interpreter: None,
            working_dir: None,
            timeout_ms: None,
            origin: None,
            effect: Effect::Read,
            approval_id: Some("grant".into()),
            recovery_scope: None,
            sensitive: false,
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
                &[],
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
                &[],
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
            revalidate_visual(&window, &capture, &[], &anchor, &matched, &a)
                .unwrap_err()
                .code,
            "invalid_action"
        );
        a.x = None;
        a.kind = ActionKind::Press;
        assert_eq!(
            revalidate_visual(&window, &capture, &[], &anchor, &matched, &a)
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
                &[],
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
            revalidate_visual(&window, &capture, &[], &anchor, &bad_dims, &act)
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
            revalidate_visual(
                &window,
                &capture,
                &[],
                &narrow_anchor,
                &outside_search,
                &act
            )
            .unwrap_err()
            .code,
            "visual_state_changed"
        );

        // Overflowing matched rect coordinates
        let mut overflow_rect = matched.clone();
        overflow_rect.matched.x = u32::MAX;
        assert_eq!(
            revalidate_visual(&window, &capture, &[], &anchor, &overflow_rect, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Tampered screen_bounds
        let mut bad_bounds = matched.clone();
        bad_bounds.screen_bounds.x += 1.0;
        assert_eq!(
            revalidate_visual(&window, &capture, &[], &anchor, &bad_bounds, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Empty frame_sha256
        let mut empty_digest = matched.clone();
        empty_digest.frame_sha256.clear();
        assert_eq!(
            revalidate_visual(&window, &capture, &[], &anchor, &empty_digest, &act)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );

        // Window moved on screen without changing size
        window.bounds.x += 5.0;
        assert_eq!(
            revalidate_visual(&window, &capture, &[], &anchor, &matched, &act)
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
            revalidate_visual(&bad_scale, &capture, &[], &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        let mut bad_window = window.clone();
        bad_window.bounds.width = 64.0;
        assert_eq!(
            revalidate_visual(&bad_window, &capture, &[], &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        let mut bad_capture = capture.clone();
        bad_capture.mime_type = "image/jpeg".into();
        assert_eq!(
            revalidate_visual(&window, &bad_capture, &[], &anchor, &matched, &act)
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        let mut bad_frame_dims = capture.clone();
        bad_frame_dims.width = 63;
        assert_eq!(
            revalidate_visual(&window, &bad_frame_dims, &[], &anchor, &matched, &act)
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

        let (x, y) = revalidate_visual(&window, &capture, &[], &anchor, &expected, &act).unwrap();
        assert_eq!((x, y), (50., 64.));
    }

    #[test]
    fn scale_and_similarity_tolerance_matches_resized_dpi_frame() {
        let (mut window, mut capture, mut anchor, _frame, template) = fixture();
        // Scale frame & window up by 1.5x (DPI scale 2.0 -> 3.0, frame 64 -> 96, window 32 -> 48)
        let scaled_template =
            image::imageops::resize(&template, 12, 12, image::imageops::FilterType::Triangle);
        let mut scaled_frame = RgbaImage::from_pixel(96, 96, Rgba([0, 0, 0, 255]));
        image::imageops::replace(&mut scaled_frame, &scaled_template, 15, 18);
        // Perturb one pixel slightly to verify channel/similarity tolerance.
        let p = *scaled_frame.get_pixel(16, 19);
        scaled_frame.put_pixel(16, 19, Rgba([p[0].saturating_add(4), p[1], p[2], 255]));

        window.scale = 3.0;
        window.bounds.width = 48.0;
        window.bounds.height = 48.0;
        capture.width = 96;
        capture.height = 96;
        capture.base64 = STANDARD.encode(png(&scaled_frame));

        // Without tolerance, geometry mismatch is rejected.
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "obs-strict")
                .unwrap_err()
                .code,
            "visual_geometry_changed"
        );

        // With scale + channel tolerance, resolution and revalidation succeed.
        anchor.scale_tolerance = 0.6;
        anchor.max_channel_diff = 8;
        anchor.min_similarity = 0.95;
        let matched = resolve_visual(&window, &capture, &anchor, "obs-scaled").unwrap();
        assert_eq!(matched.matched.width, 12);
        assert_eq!(matched.matched.height, 12);
        assert_eq!(matched.matched.x, 15);
        assert_eq!(matched.matched.y, 18);
        let act = action(matched.target_id.clone());
        let (cx, cy) = revalidate_visual(&window, &capture, &[], &anchor, &matched, &act).unwrap();
        assert!(window.bounds.contains(cx, cy));
    }

    #[test]
    fn similarity_tolerance_still_rejects_duplicate_non_overlapping_matches() {
        let (window, mut capture, mut anchor, mut frame, template) = fixture();
        image::imageops::replace(&mut frame, &template, 36, 40);
        capture.base64 = STANDARD.encode(png(&frame));
        anchor.max_channel_diff = 4;
        // Forgiving six of the 64 pixels would forgive the one that is not
        // background, and then any flat area of that color would match.
        anchor.min_similarity = 0.9;
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "obs-flat")
                .unwrap_err()
                .code,
            "visual_invalid"
        );
        anchor.min_similarity = 0.99;
        assert_eq!(
            resolve_visual(&window, &capture, &anchor, "obs-dup")
                .unwrap_err()
                .code,
            "target_ambiguous"
        );
    }
}
