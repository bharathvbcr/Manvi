#![forbid(unsafe_code)]

//! OS-neutral pure-Rust changed-region differ modeled on Freefall PR #3564.
//!
//! Compares downscaled RGB canvases per channel with threshold 6, merges disjoint
//! changes into a single bounding box, suppresses 4x48 text caret blinks, emits
//! periodic 1-second heartbeats with `changed_rect: []`, and falls back to a full
//! keyframe on first capture, resize, or >= 50% changed area.

use base64::{Engine, engine::general_purpose::STANDARD};
use desktop_core::{DesktopError, Observation, Result, err};
use image::{ImageFormat, RgbImage, imageops};
use std::io::Cursor;

pub const CAPABILITY_SCREEN_DELTA: &str = "screen.delta";
pub const CHANNEL_DIFF_THRESHOLD: u8 = 6;
pub const CARET_MAX_WIDTH: u32 = 4;
pub const CARET_MAX_HEIGHT: u32 = 48;
pub const HEARTBEAT_INTERVAL_MS: u64 = 1_000;
pub const MAX_COMPARE_DIM: u32 = 1_280;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DeltaDecision {
    /// Full frame required (first capture, resize, or >= 50% changed area).
    Keyframe {
        width: u32,
        height: u32,
        verified_t: u64,
    },
    /// Cropped changed region `[x, y, w, h]` in full-frame pixel coordinates.
    Region { rect: [u32; 4], verified_t: u64 },
    /// No significant change (or caret blink suppressed) and heartbeat not yet due.
    Unchanged { verified_t: u64 },
    /// Unchanged for >= 1000 ms: emit full frame with `changed_rect: []` and `heartbeat: true`.
    Heartbeat {
        width: u32,
        height: u32,
        verified_t: u64,
    },
}

#[derive(Debug, Clone)]
struct BaselineCanvas {
    full_width: u32,
    full_height: u32,
    scaled_width: u32,
    scaled_height: u32,
    scale: u32,
    rgb: Vec<u8>,
}

#[derive(Debug, Default)]
pub struct RegionDelta {
    baseline: Option<BaselineCanvas>,
    last_emit_ms: u64,
    last_verified_t: u64,
    /// The observation the baseline was last sent with.
    sent_as: Option<String>,
}

fn compute_scale(width: u32, height: u32) -> u32 {
    let max_dim = width.max(height);
    if max_dim <= MAX_COMPARE_DIM {
        1
    } else {
        max_dim.div_ceil(MAX_COMPARE_DIM)
    }
}

fn downscale_rgb(width: u32, height: u32, rgb: &[u8], scale: u32) -> (u32, u32, Vec<u8>) {
    if scale <= 1 {
        return (width, height, rgb.to_vec());
    }
    let sw = width.div_ceil(scale);
    let sh = height.div_ceil(scale);
    let mut out = vec![0u8; (sw as usize) * (sh as usize) * 3];
    for sy in 0..sh {
        let y0 = sy * scale;
        let y1 = (y0 + scale).min(height);
        for sx in 0..sw {
            let x0 = sx * scale;
            let x1 = (x0 + scale).min(width);
            let mut r_sum: u32 = 0;
            let mut g_sum: u32 = 0;
            let mut b_sum: u32 = 0;
            let mut count: u32 = 0;
            for y in y0..y1 {
                let row = (y as usize) * (width as usize) * 3;
                for x in x0..x1 {
                    let idx = row + (x as usize) * 3;
                    r_sum += u32::from(rgb[idx]);
                    g_sum += u32::from(rgb[idx + 1]);
                    b_sum += u32::from(rgb[idx + 2]);
                    count += 1;
                }
            }
            let dst = ((sy as usize) * (sw as usize) + (sx as usize)) * 3;
            out[dst] = (r_sum / count) as u8;
            out[dst + 1] = (g_sum / count) as u8;
            out[dst + 2] = (b_sum / count) as u8;
        }
    }
    (sw, sh, out)
}

impl RegionDelta {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn reset(&mut self) {
        self.baseline = None;
        self.last_emit_ms = 0;
        self.last_verified_t = 0;
        self.sent_as = None;
    }

    /// Starts over with a keyframe unless the client holds the frame this side
    /// compares against. A reply the client never applied (it gave up waiting,
    /// or the reply was refused) otherwise leaves a stale patch on its screen.
    pub fn expect_baseline(&mut self, client_base: Option<&str>) {
        if self.sent_as.is_none() || self.sent_as.as_deref() != client_base {
            self.reset();
        }
    }

    #[cfg(test)]
    pub fn last_verified_t(&self) -> u64 {
        self.last_verified_t
    }

    /// Compares an RGB8 frame (`width * height * 3` bytes) against the previous
    /// baseline canvas and returns the delta decision.
    pub fn diff_rgb(
        &mut self,
        width: u32,
        height: u32,
        rgb: &[u8],
        now_ms: u64,
    ) -> Result<DeltaDecision> {
        if width == 0 || height == 0 {
            return Err(err("invalid_image", "Frame dimensions must be positive"));
        }
        let expected_len = (width as usize)
            .checked_mul(height as usize)
            .and_then(|n| n.checked_mul(3))
            .ok_or_else(|| err("invalid_image", "Frame byte length overflow"))?;
        if rgb.len() != expected_len {
            return Err(err(
                "invalid_image",
                "RGB buffer length does not match frame dimensions",
            ));
        }

        let scale = compute_scale(width, height);
        let (sw, sh, scaled) = downscale_rgb(width, height, rgb, scale);

        let needs_reset = match &self.baseline {
            None => true,
            Some(prev) => {
                prev.full_width != width
                    || prev.full_height != height
                    || prev.scaled_width != sw
                    || prev.scaled_height != sh
                    || prev.scale != scale
            }
        };

        if needs_reset {
            self.baseline = Some(BaselineCanvas {
                full_width: width,
                full_height: height,
                scaled_width: sw,
                scaled_height: sh,
                scale,
                rgb: scaled,
            });
            self.last_emit_ms = now_ms;
            self.last_verified_t = now_ms;
            return Ok(DeltaDecision::Keyframe {
                width,
                height,
                verified_t: now_ms,
            });
        }

        let prev = self.baseline.as_ref().expect("baseline checked above");
        let mut min_x = u32::MAX;
        let mut min_y = u32::MAX;
        let mut max_x = 0u32;
        let mut max_y = 0u32;
        let mut changed = false;

        for y in 0..sh {
            let row = (y as usize) * (sw as usize) * 3;
            for x in 0..sw {
                let idx = row + (x as usize) * 3;
                if scaled[idx].abs_diff(prev.rgb[idx]) > CHANNEL_DIFF_THRESHOLD
                    || scaled[idx + 1].abs_diff(prev.rgb[idx + 1]) > CHANNEL_DIFF_THRESHOLD
                    || scaled[idx + 2].abs_diff(prev.rgb[idx + 2]) > CHANNEL_DIFF_THRESHOLD
                {
                    changed = true;
                    min_x = min_x.min(x);
                    min_y = min_y.min(y);
                    max_x = max_x.max(x);
                    max_y = max_y.max(y);
                }
            }
        }

        if !changed {
            return Ok(self.unchanged_or_heartbeat(width, height, scaled, now_ms));
        }

        let fx = min_x.saturating_mul(scale);
        let fy = min_y.saturating_mul(scale);
        let fx_end = (max_x.saturating_add(1).saturating_mul(scale)).min(width);
        let fy_end = (max_y.saturating_add(1).saturating_mul(scale)).min(height);
        let fw = fx_end.saturating_sub(fx);
        let fh = fy_end.saturating_sub(fy);

        // Suppress isolated text-caret blinks (<= 4x48 px) without replacing the
        // baseline canvas so the subsequent blink-off frame also compares unchanged.
        if fw <= CARET_MAX_WIDTH && fh <= CARET_MAX_HEIGHT {
            return Ok(self.unchanged_or_heartbeat(width, height, scaled, now_ms));
        }

        self.last_emit_ms = now_ms;
        self.last_verified_t = now_ms;

        let changed_area = u64::from(fw).saturating_mul(u64::from(fh));
        let total_area = u64::from(width).saturating_mul(u64::from(height));
        if changed_area.saturating_mul(2) >= total_area {
            if let Some(base) = &mut self.baseline {
                base.rgb = scaled;
            }
            return Ok(DeltaDecision::Keyframe {
                width,
                height,
                verified_t: now_ms,
            });
        }

        // The client receives only this rectangle. Differences outside it, each
        // below the threshold, must stay measured against what the client has,
        // or a slow fade is never sent.
        if let Some(base) = &mut self.baseline {
            for y in min_y..=max_y {
                let row = (y as usize) * (sw as usize);
                let span = (row + min_x as usize) * 3..(row + max_x as usize + 1) * 3;
                base.rgb[span.clone()].copy_from_slice(&scaled[span]);
            }
        }

        Ok(DeltaDecision::Region {
            rect: [fx, fy, fw, fh],
            verified_t: now_ms,
        })
    }

    fn unchanged_or_heartbeat(
        &mut self,
        width: u32,
        height: u32,
        scaled: Vec<u8>,
        now_ms: u64,
    ) -> DeltaDecision {
        self.last_verified_t = now_ms;
        if now_ms.saturating_sub(self.last_emit_ms) >= HEARTBEAT_INTERVAL_MS {
            self.last_emit_ms = now_ms;
            // A heartbeat carries the whole frame, so that is what is held now.
            if let Some(base) = &mut self.baseline {
                base.rgb = scaled;
            }
            DeltaDecision::Heartbeat {
                width,
                height,
                verified_t: now_ms,
            }
        } else {
            DeltaDecision::Unchanged { verified_t: now_ms }
        }
    }

    /// Applies `RegionDelta` to a full `Observation` captured by a platform helper,
    /// returning the wire `Observation` to send to a `screen.delta`-enabled client.
    pub fn encode_observation(&mut self, full: &Observation, now_ms: u64) -> Result<Observation> {
        // Without pixels there is nothing to compare: pass the observation on
        // unmarked rather than claiming an unchanged frame.
        let Some(mut shot) = full.screenshot.clone() else {
            self.reset();
            return Ok(full.clone());
        };
        let raw_png = STANDARD
            .decode(&shot.base64)
            .map_err(|e| DesktopError::new("invalid_image", e.to_string()))?;
        let decoded = image::load_from_memory(&raw_png)
            .map_err(|e| DesktopError::new("invalid_image", e.to_string()))?;
        let rgba = decoded.to_rgba8();
        let width = rgba.width();
        let height = rgba.height();
        let rgb = decoded.to_rgb8();

        let decision = self.diff_rgb(width, height, rgb.as_raw(), now_ms)?;
        let mut wire = full.clone();
        shot.width = width;
        shot.height = height;

        match decision {
            DeltaDecision::Keyframe {
                width,
                height,
                verified_t,
            } => {
                shot.delta_rect = None;
                wire.changed_rect = Some(vec![0, 0, width, height]);
                wire.verified_t = Some(verified_t);
                wire.heartbeat = false;
            }
            DeltaDecision::Heartbeat { verified_t, .. } => {
                shot.delta_rect = None;
                wire.changed_rect = Some(Vec::new());
                wire.verified_t = Some(verified_t);
                wire.heartbeat = true;
            }
            DeltaDecision::Unchanged { verified_t } => {
                shot.base64.clear();
                shot.delta_rect = None;
                wire.changed_rect = Some(Vec::new());
                wire.verified_t = Some(verified_t);
                wire.heartbeat = false;
            }
            DeltaDecision::Region { rect, verified_t } => {
                let [x, y, w, h] = rect;
                let cropped = imageops::crop_imm(&rgba, x, y, w, h).to_image();
                let mut encoded = Cursor::new(Vec::new());
                cropped
                    .write_to(&mut encoded, ImageFormat::Png)
                    .map_err(|e| DesktopError::new("image_encoding", e.to_string()))?;
                shot.base64 = STANDARD.encode(encoded.into_inner());
                shot.delta_rect = Some(rect);
                wire.changed_rect = Some(rect.to_vec());
                wire.verified_t = Some(verified_t);
                wire.heartbeat = false;
            }
        }
        wire.screenshot = Some(shot);
        self.sent_as = Some(full.observation_id.clone());
        Ok(wire)
    }
}

/// Encodes an `RgbImage` to PNG bytes (used by the continuous capture worker).
pub fn encode_rgb_png(img: &RgbImage) -> Result<Vec<u8>> {
    let mut buf = Cursor::new(Vec::new());
    img.write_to(&mut buf, ImageFormat::Png)
        .map_err(|e| DesktopError::new("image_encoding", e.to_string()))?;
    Ok(buf.into_inner())
}

/// Crops `[x, y, w, h]` from an `RgbImage` and encodes only that region to PNG bytes.
pub fn encode_rgb_region_png(img: &RgbImage, rect: [u32; 4]) -> Result<Vec<u8>> {
    let [x, y, w, h] = rect;
    let cropped = imageops::crop_imm(img, x, y, w, h).to_image();
    encode_rgb_png(&cropped)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn solid_rgb(width: u32, height: u32, color: [u8; 3]) -> Vec<u8> {
        let mut buf = vec![0u8; (width as usize) * (height as usize) * 3];
        for px in buf.as_chunks_mut::<3>().0 {
            px.copy_from_slice(&color);
        }
        buf
    }

    fn paint_rect(buf: &mut [u8], width: u32, x0: u32, y0: u32, w: u32, h: u32, color: [u8; 3]) {
        for y in y0..(y0 + h) {
            for x in x0..(x0 + w) {
                let idx = ((y as usize) * (width as usize) + (x as usize)) * 3;
                buf[idx..idx + 3].copy_from_slice(&color);
            }
        }
    }

    #[test]
    fn first_frame_is_keyframe_and_identical_frame_skips_until_heartbeat() {
        let mut delta = RegionDelta::new();
        let frame = solid_rgb(100, 100, [40, 50, 60]);

        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 1_000).unwrap(),
            DeltaDecision::Keyframe {
                width: 100,
                height: 100,
                verified_t: 1_000,
            }
        );

        // Unchanged within 1 second -> skipped, verified_t advances.
        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 1_500).unwrap(),
            DeltaDecision::Unchanged { verified_t: 1_500 }
        );
        assert_eq!(delta.last_verified_t(), 1_500);

        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 1_999).unwrap(),
            DeltaDecision::Unchanged { verified_t: 1_999 }
        );

        // At 1000 ms elapsed -> heartbeat with full frame.
        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 2_000).unwrap(),
            DeltaDecision::Heartbeat {
                width: 100,
                height: 100,
                verified_t: 2_000,
            }
        );

        // Immediately after heartbeat -> unchanged again.
        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 2_100).unwrap(),
            DeltaDecision::Unchanged { verified_t: 2_100 }
        );
    }

    #[test]
    fn per_channel_threshold_six_ignores_small_noise_and_detects_seven() {
        let mut delta = RegionDelta::new();
        let base = solid_rgb(100, 100, [100, 100, 100]);
        delta.diff_rgb(100, 100, &base, 100).unwrap();

        // Diff of 6 on every channel is ignored (<= threshold 6).
        let mut noise = base.clone();
        paint_rect(&mut noise, 100, 10, 10, 20, 20, [106, 94, 106]);
        assert_eq!(
            delta.diff_rgb(100, 100, &noise, 200).unwrap(),
            DeltaDecision::Unchanged { verified_t: 200 }
        );

        // Diff of 7 on a single channel triggers a Region delta.
        let mut changed = base.clone();
        paint_rect(&mut changed, 100, 10, 10, 20, 20, [100, 107, 100]);
        assert_eq!(
            delta.diff_rgb(100, 100, &changed, 300).unwrap(),
            DeltaDecision::Region {
                rect: [10, 10, 20, 20],
                verified_t: 300,
            }
        );
    }

    #[test]
    fn caret_blink_four_by_forty_eight_is_suppressed() {
        let mut delta = RegionDelta::new();
        let base = solid_rgb(200, 200, [20, 20, 20]);
        delta.diff_rgb(200, 200, &base, 100).unwrap();

        // 4x48 caret blink -> suppressed, baseline untouched.
        let mut caret = base.clone();
        paint_rect(&mut caret, 200, 50, 50, 4, 48, [255, 255, 255]);
        assert_eq!(
            delta.diff_rgb(200, 200, &caret, 200).unwrap(),
            DeltaDecision::Unchanged { verified_t: 200 }
        );

        // Blink back off -> still unchanged.
        assert_eq!(
            delta.diff_rgb(200, 200, &base, 300).unwrap(),
            DeltaDecision::Unchanged { verified_t: 300 }
        );

        // 5x48 is larger than caret threshold -> detected.
        let mut wider = base.clone();
        paint_rect(&mut wider, 200, 50, 50, 5, 48, [255, 255, 255]);
        assert_eq!(
            delta.diff_rgb(200, 200, &wider, 400).unwrap(),
            DeltaDecision::Region {
                rect: [50, 50, 5, 48],
                verified_t: 400,
            }
        );
    }

    #[test]
    fn disjoint_changes_merge_into_single_bounding_box() {
        let mut delta = RegionDelta::new();
        let base = solid_rgb(200, 200, [10, 10, 10]);
        delta.diff_rgb(200, 200, &base, 100).unwrap();

        let mut two_spots = base.clone();
        paint_rect(&mut two_spots, 200, 10, 20, 10, 10, [200, 200, 200]);
        paint_rect(&mut two_spots, 200, 50, 60, 10, 10, [200, 200, 200]);

        // Merged bounding box spans x: 10..60 (w=50), y: 20..70 (h=50).
        // Area = 2500 / 40000 = 6.25% (< 50%).
        assert_eq!(
            delta.diff_rgb(200, 200, &two_spots, 200).unwrap(),
            DeltaDecision::Region {
                rect: [10, 20, 50, 50],
                verified_t: 200,
            }
        );
    }

    #[test]
    fn fifty_percent_changed_area_falls_back_to_keyframe() {
        let mut delta = RegionDelta::new();
        let base = solid_rgb(100, 100, [0, 0, 0]);
        delta.diff_rgb(100, 100, &base, 100).unwrap();

        // Exactly 50% area (50x100 = 5000 out of 10000) -> Keyframe fallback.
        let mut half = base.clone();
        paint_rect(&mut half, 100, 0, 0, 50, 100, [255, 255, 255]);
        assert_eq!(
            delta.diff_rgb(100, 100, &half, 200).unwrap(),
            DeltaDecision::Keyframe {
                width: 100,
                height: 100,
                verified_t: 200,
            }
        );
    }

    #[test]
    fn resize_resets_to_full_keyframe() {
        let mut delta = RegionDelta::new();
        let small = solid_rgb(100, 100, [10, 20, 30]);
        delta.diff_rgb(100, 100, &small, 100).unwrap();

        let resized = solid_rgb(120, 100, [10, 20, 30]);
        assert_eq!(
            delta.diff_rgb(120, 100, &resized, 200).unwrap(),
            DeltaDecision::Keyframe {
                width: 120,
                height: 100,
                verified_t: 200,
            }
        );
    }

    #[test]
    fn a_slow_fade_outside_a_sent_region_is_still_sent() {
        let mut delta = RegionDelta::new();
        let mut frame = solid_rgb(200, 200, [100, 100, 100]);
        delta.diff_rgb(200, 200, &frame, 100).unwrap();
        // Below the threshold in one corner while another corner is sent.
        paint_rect(&mut frame, 200, 150, 150, 20, 20, [105, 105, 105]);
        paint_rect(&mut frame, 200, 0, 0, 20, 20, [200, 0, 0]);
        assert_eq!(
            delta.diff_rgb(200, 200, &frame, 200).unwrap(),
            DeltaDecision::Region {
                rect: [0, 0, 20, 20],
                verified_t: 200,
            }
        );
        // Ten levels from what the client has, five from the previous frame.
        paint_rect(&mut frame, 200, 150, 150, 20, 20, [110, 110, 110]);
        assert_eq!(
            delta.diff_rgb(200, 200, &frame, 300).unwrap(),
            DeltaDecision::Region {
                rect: [150, 150, 20, 20],
                verified_t: 300,
            }
        );
    }

    #[test]
    fn a_heartbeat_becomes_the_baseline() {
        let mut delta = RegionDelta::new();
        let mut frame = solid_rgb(200, 200, [100, 100, 100]);
        delta.diff_rgb(200, 200, &frame, 100).unwrap();
        paint_rect(&mut frame, 200, 50, 50, 20, 20, [106, 106, 106]);
        assert!(matches!(
            delta.diff_rgb(200, 200, &frame, 1_200).unwrap(),
            DeltaDecision::Heartbeat { .. }
        ));
        // Seven levels from the first keyframe, one from the heartbeat.
        paint_rect(&mut frame, 200, 50, 50, 20, 20, [107, 107, 107]);
        assert_eq!(
            delta.diff_rgb(200, 200, &frame, 1_300).unwrap(),
            DeltaDecision::Unchanged { verified_t: 1_300 }
        );
    }

    #[test]
    fn a_client_without_the_last_sent_frame_gets_a_keyframe() {
        let png =
            encode_rgb_png(&RgbImage::from_raw(100, 100, solid_rgb(100, 100, [9, 9, 9])).unwrap())
                .unwrap();
        let mut observed = Observation {
            observation_id: "o1".into(),
            ..Observation::default()
        };
        observed.screenshot = Some(desktop_core::Screenshot {
            base64: STANDARD.encode(png),
            ..desktop_core::Screenshot::default()
        });
        let mut delta = RegionDelta::new();
        delta.expect_baseline(None);
        let first = delta.encode_observation(&observed, 100).unwrap();
        assert!(first.pixels().is_some());

        // The client applied o1: nothing changed, nothing is sent.
        observed.observation_id = "o2".into();
        delta.expect_baseline(Some("o1"));
        let same = delta.encode_observation(&observed, 200).unwrap();
        assert!(same.pixels().is_none());

        // The client never saw o2, or holds nothing at all.
        for base in [Some("o1"), None] {
            delta.expect_baseline(base);
            let full = delta.encode_observation(&observed, 300).unwrap();
            assert_eq!(full.changed_rect, Some(vec![0, 0, 100, 100]));
            assert!(full.pixels().is_some());
        }
    }

    #[test]
    fn changes_the_client_did_not_receive_still_add_up() {
        let mut delta = RegionDelta::new();
        let mut frame = solid_rgb(100, 100, [100, 100, 100]);
        delta.diff_rgb(100, 100, &frame, 100).unwrap();

        // One area drifts by less than the threshold while another really changes.
        paint_rect(&mut frame, 100, 60, 60, 20, 20, [105, 100, 100]);
        paint_rect(&mut frame, 100, 0, 0, 10, 10, [200, 100, 100]);
        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 200).unwrap(),
            DeltaDecision::Region {
                rect: [0, 0, 10, 10],
                verified_t: 200,
            }
        );
        // The same drift again is ten away from the pixels the client holds.
        paint_rect(&mut frame, 100, 60, 60, 20, 20, [110, 100, 100]);
        assert_eq!(
            delta.diff_rgb(100, 100, &frame, 300).unwrap(),
            DeltaDecision::Region {
                rect: [60, 60, 20, 20],
                verified_t: 300,
            }
        );
    }
}
