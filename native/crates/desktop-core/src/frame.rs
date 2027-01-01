#![forbid(unsafe_code)]

//! Non-panicking BGRA frame readback, validation, cropping, and RGBA
//! conversion (ported from Freefall `clients/windows/src/frame.rs`).

use crate::{MAX_IMAGE_PIXELS, PixelRect, Result, Screenshot, err};
use base64::{Engine, engine::general_purpose::STANDARD};
use image::{DynamicImage, ImageFormat, RgbaImage};
use std::io::Cursor;

/// Largest encoded screenshot a helper may return.
pub const MAX_SCREENSHOT_BYTES: usize = 12 * 1024 * 1024;

/// Validated BGRA8 pixel frame produced by OS screen capture readback.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BgraFrame {
    pub width: u32,
    pub height: u32,
    pub data: Vec<u8>,
}

impl BgraFrame {
    /// Validates a raw BGRA readback buffer without panicking on zero
    /// dimensions, arithmetic overflow, oversized frames, short row counts,
    /// or truncated pixel buffers.
    pub fn from_readback(width: u32, height: u32, data: Vec<u8>, rows_read: u32) -> Result<Self> {
        if width == 0 || height == 0 {
            return Err(err(
                "image_limit",
                "Capture frame dimensions must be non-zero",
            ));
        }
        let pixels = (width as usize)
            .checked_mul(height as usize)
            .ok_or_else(|| err("image_limit", "Capture frame pixel count overflow"))?;
        if pixels > MAX_IMAGE_PIXELS {
            return Err(err(
                "image_limit",
                format!("Capture frame exceeds maximum pixel limit ({MAX_IMAGE_PIXELS})"),
            ));
        }
        if rows_read < height {
            return Err(err(
                "capture_failed",
                format!("Capture readback returned {rows_read} of {height} pixel rows"),
            ));
        }
        let expected_bytes = pixels
            .checked_mul(4)
            .ok_or_else(|| err("image_limit", "Capture frame byte length overflow"))?;
        if data.len() < expected_bytes {
            return Err(err(
                "capture_failed",
                format!(
                    "Capture readback buffer truncated: got {} bytes, expected {expected_bytes}",
                    data.len()
                ),
            ));
        }
        Ok(Self {
            width,
            height,
            data,
        })
    }

    /// Crops `rect` from this frame, returning a structured error on empty or
    /// out-of-bounds rectangles rather than panicking.
    pub fn crop(&self, rect: PixelRect) -> Result<Self> {
        if rect.width == 0 || rect.height == 0 {
            return Err(err("capture_failed", "Crop rectangle must be non-empty"));
        }
        let x1 = rect
            .x
            .checked_add(rect.width)
            .ok_or_else(|| err("capture_failed", "Crop rectangle X bounds overflow"))?;
        let y1 = rect
            .y
            .checked_add(rect.height)
            .ok_or_else(|| err("capture_failed", "Crop rectangle Y bounds overflow"))?;
        if x1 > self.width || y1 > self.height {
            return Err(err(
                "capture_failed",
                format!(
                    "Crop rectangle ({}, {}, {}x{}) exceeds frame ({}x{})",
                    rect.x, rect.y, rect.width, rect.height, self.width, self.height
                ),
            ));
        }
        let src_stride = (self.width as usize)
            .checked_mul(4)
            .ok_or_else(|| err("image_limit", "Source stride overflow"))?;
        let dst_row_bytes = (rect.width as usize)
            .checked_mul(4)
            .ok_or_else(|| err("image_limit", "Destination row overflow"))?;
        let dst_total = dst_row_bytes
            .checked_mul(rect.height as usize)
            .ok_or_else(|| err("image_limit", "Destination buffer overflow"))?;
        let mut out = Vec::with_capacity(dst_total);
        for row in rect.y..y1 {
            let start = (row as usize)
                .checked_mul(src_stride)
                .and_then(|r| r.checked_add((rect.x as usize).checked_mul(4)?))
                .ok_or_else(|| err("capture_failed", "Crop row offset overflow"))?;
            let end = start
                .checked_add(dst_row_bytes)
                .filter(|&e| e <= self.data.len())
                .ok_or_else(|| err("capture_failed", "Crop row exceeds source buffer"))?;
            out.extend_from_slice(&self.data[start..end]);
        }
        Ok(Self {
            width: rect.width,
            height: rect.height,
            data: out,
        })
    }

    /// Unpacks a mapped staging texture whose rows are `row_pitch` bytes apart
    /// into tightly packed BGRA8 rows.
    pub fn from_rows(width: u32, height: u32, row_pitch: usize, data: &[u8]) -> Result<Self> {
        let pixels = (width as usize).checked_mul(height as usize);
        if width == 0 || height == 0 || pixels.is_none_or(|n| n > MAX_IMAGE_PIXELS) {
            return Err(err("image_limit", "Capture frame dimensions are invalid"));
        }
        let row_bytes = width as usize * 4;
        if row_pitch < row_bytes {
            return Err(err(
                "capture_incomplete",
                format!("Row pitch ({row_pitch}) is smaller than row width ({row_bytes})"),
            ));
        }
        // The last row need not carry its padding.
        let required = row_pitch
            .checked_mul(height as usize - 1)
            .and_then(|n| n.checked_add(row_bytes))
            .ok_or_else(|| err("capture_incomplete", "Staging buffer size overflow"))?;
        if data.len() < required {
            return Err(err(
                "capture_incomplete",
                format!(
                    "Staging buffer ({}) is smaller than required bytes ({required})",
                    data.len()
                ),
            ));
        }
        let mut packed = Vec::with_capacity(row_bytes * height as usize);
        for y in 0..height as usize {
            let start = y * row_pitch;
            packed.extend_from_slice(&data[start..start + row_bytes]);
        }
        Ok(Self {
            width,
            height,
            data: packed,
        })
    }

    /// False for the all-zero frame a capture session delivers before the first
    /// composition; callers wait for a frame with pixels.
    pub fn has_pixels(&self) -> bool {
        self.data.iter().any(|&b| b != 0)
    }

    /// True when the frame is not the size of the window it should show, as
    /// after a resize that cut off or padded the capture surface.
    pub fn cut_off(&self, expected_width: u32, expected_height: u32) -> bool {
        self.width != expected_width || self.height != expected_height
    }

    /// Converts this validated BGRA frame into an opaque RGBA8 pixel buffer.
    pub fn to_rgba(&self) -> Result<Vec<u8>> {
        let expected = (self.width as usize)
            .checked_mul(self.height as usize)
            .and_then(|px| px.checked_mul(4))
            .ok_or_else(|| err("image_limit", "RGBA conversion size overflow"))?;
        if self.data.len() < expected {
            return Err(err(
                "capture_failed",
                "BGRA frame buffer shorter than dimensions",
            ));
        }
        let mut rgba = Vec::with_capacity(expected);
        for px in self.data[..expected].as_chunks::<4>().0 {
            rgba.extend_from_slice(&[px[2], px[1], px[0], 255]);
        }
        Ok(rgba)
    }
}

/// The one PNG encoder for captured windows.
pub fn encode_screenshot(width: u32, height: u32, rgba: Vec<u8>) -> Result<Screenshot> {
    let image = RgbaImage::from_raw(width, height, rgba)
        .ok_or_else(|| err("image_encoding", "Invalid pixel buffer"))?;
    let mut encoded = Cursor::new(Vec::new());
    DynamicImage::ImageRgba8(image)
        .write_to(&mut encoded, ImageFormat::Png)
        .map_err(|e| err("image_encoding", e.to_string()))?;
    if encoded.get_ref().len() > MAX_SCREENSHOT_BYTES {
        return Err(err("image_limit", "Encoded screenshot exceeds byte limit"));
    }
    Ok(Screenshot {
        mime_type: "image/png".into(),
        base64: STANDARD.encode(encoded.into_inner()),
        width,
        height,
        delta_rect: None,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn from_rows_strips_row_pitch_padding() {
        // 2x2 image, row pitch 16: 8 bytes of pixels and 8 bytes of padding.
        let mut staging = vec![0xFFu8; 32];
        staging[0..8].copy_from_slice(&[10, 20, 30, 255, 40, 50, 60, 255]);
        staging[16..24].copy_from_slice(&[70, 80, 90, 255, 1, 2, 3, 255]);
        let frame = BgraFrame::from_rows(2, 2, 16, &staging).expect("row-pitch unpack");
        assert_eq!(
            frame.data,
            [
                10, 20, 30, 255, 40, 50, 60, 255, 70, 80, 90, 255, 1, 2, 3, 255
            ]
        );
        assert!(frame.has_pixels());
        assert!(!frame.cut_off(2, 2));
        assert!(frame.cut_off(3, 2));
        let shot = encode_screenshot(2, 2, frame.to_rgba().unwrap()).expect("PNG encode");
        assert_eq!((shot.width, shot.height), (2, 2));
        // The last row may end without padding.
        assert!(BgraFrame::from_rows(2, 2, 16, &staging[..24]).is_ok());
    }

    #[test]
    fn from_rows_detects_empty_and_rejects_short_buffers() {
        let empty = BgraFrame::from_rows(2, 2, 8, &[0u8; 16]).expect("empty frame unpack");
        assert!(!empty.has_pixels());
        for (w, h, pitch, len, code) in [
            (4, 2, 12, 32, "capture_incomplete"),
            (2, 2, 16, 20, "capture_incomplete"),
            (0, 2, 16, 32, "image_limit"),
            (u32::MAX, u32::MAX, usize::MAX, 0, "image_limit"),
        ] {
            let failure = BgraFrame::from_rows(w, h, pitch, &vec![0u8; len]).unwrap_err();
            assert_eq!(failure.code, code);
        }
    }

    #[test]
    fn short_readback_returns_err_instead_of_panicking() {
        // Short row count
        let err = BgraFrame::from_readback(4, 4, vec![0u8; 64], 2).unwrap_err();
        assert_eq!(err.code, "capture_failed");

        // Short byte buffer
        let err = BgraFrame::from_readback(4, 4, vec![0u8; 12], 4).unwrap_err();
        assert_eq!(err.code, "capture_failed");

        // Zero dimensions
        let err = BgraFrame::from_readback(0, 4, vec![], 4).unwrap_err();
        assert_eq!(err.code, "image_limit");

        // Overflow dimensions
        let err = BgraFrame::from_readback(u32::MAX, u32::MAX, vec![], u32::MAX).unwrap_err();
        assert_eq!(err.code, "image_limit");
    }

    #[test]
    fn crop_and_to_rgba_work_and_reject_out_of_bounds() {
        // 2x2 BGRA frame
        let bgra = vec![
            10, 20, 30, 0, // (0,0)
            40, 50, 60, 0, // (1,0)
            70, 80, 90, 0, // (0,1)
            100, 110, 120, 0, // (1,1)
        ];
        let frame = BgraFrame::from_readback(2, 2, bgra, 2).unwrap();
        let cropped = frame
            .crop(PixelRect {
                x: 1,
                y: 1,
                width: 1,
                height: 1,
            })
            .unwrap();
        assert_eq!(cropped.to_rgba().unwrap(), vec![120, 110, 100, 255]);

        let oob = frame
            .crop(PixelRect {
                x: 1,
                y: 1,
                width: 2,
                height: 1,
            })
            .unwrap_err();
        assert_eq!(oob.code, "capture_failed");
    }
}
