//! Native local Windows OCR engine using `Windows.Media.Ocr`.
//!
//! Operates strictly in memory on the already-masked `MaskedOcrFrame` RGBA buffer
//! with zero disk writes and zero external network calls.

use desktop_core::PixelRect;

/// Converts a `Windows.Foundation.Rect` (top-left pixel coordinates) into a
/// clamped `PixelRect` within `(frame_w, frame_h)`.
pub(crate) fn winrt_rect_to_pixel_rect(
    x: f32,
    y: f32,
    width: f32,
    height: f32,
    frame_w: u32,
    frame_h: u32,
) -> Option<PixelRect> {
    if frame_w == 0
        || frame_h == 0
        || !x.is_finite()
        || !y.is_finite()
        || !width.is_finite()
        || !height.is_finite()
        || width <= 0.0
        || height <= 0.0
    {
        return None;
    }
    let px = x.max(0.0).floor() as u32;
    let py = y.max(0.0).floor() as u32;
    if px >= frame_w || py >= frame_h {
        return None;
    }
    let pw = (width.ceil() as u32).min(frame_w.saturating_sub(px));
    let ph = (height.ceil() as u32).min(frame_h.saturating_sub(py));
    if pw == 0 || ph == 0 {
        return None;
    }
    Some(PixelRect {
        x: px,
        y: py,
        width: pw,
        height: ph,
    })
}

#[cfg(target_os = "windows")]
mod native {
    use super::winrt_rect_to_pixel_rect;
    use desktop_core::{
        Result, err,
        ocr::{MaskedOcrFrame, OcrEngine, OcrTextBox},
    };
    use windows::{
        Graphics::Imaging::{BitmapAlphaMode, BitmapPixelFormat, SoftwareBitmap},
        Media::Ocr::OcrEngine as WinOcrEngine,
        Security::Cryptography::CryptographicBuffer,
    };

    /// Local Windows OCR engine backed by `Windows.Media.Ocr.OcrEngine`.
    #[derive(Debug, Default, Clone, Copy)]
    pub(crate) struct WindowsOcrEngine;

    impl WindowsOcrEngine {
        pub(crate) fn is_available() -> bool {
            WinOcrEngine::TryCreateFromUserProfileLanguages().is_ok()
        }
    }

    impl OcrEngine for WindowsOcrEngine {
        fn recognize(&self, frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>> {
            let engine = WinOcrEngine::TryCreateFromUserProfileLanguages().map_err(|e| {
                err(
                    "ocr_unavailable",
                    format!("Windows.Media.Ocr engine unavailable: {e}"),
                )
            })?;
            let img = frame.image();
            let width = img.width();
            let height = img.height();
            let mut bgra = Vec::with_capacity((width as usize) * (height as usize) * 4);
            for pixel in img.pixels() {
                bgra.extend_from_slice(&[pixel[2], pixel[1], pixel[0], pixel[3]]);
            }
            let buffer = CryptographicBuffer::CreateFromByteArray(&bgra).map_err(|e| {
                err(
                    "ocr_failed",
                    format!("Failed to allocate WinRT OCR buffer: {e}"),
                )
            })?;
            let bitmap = SoftwareBitmap::CreateCopyWithAlphaFromBuffer(
                &buffer,
                BitmapPixelFormat::Bgra8,
                width as i32,
                height as i32,
                BitmapAlphaMode::Premultiplied,
            )
            .map_err(|e| {
                err(
                    "ocr_failed",
                    format!("Failed to create SoftwareBitmap: {e}"),
                )
            })?;
            let result = engine
                .RecognizeAsync(&bitmap)
                .map_err(|e| err("ocr_failed", format!("Windows OCR invocation failed: {e}")))?
                .join()
                .map_err(|e| err("ocr_failed", format!("Windows OCR await failed: {e}")))?;
            let lines = result.Lines().map_err(|e| {
                err(
                    "ocr_failed",
                    format!("Failed to read Windows OCR lines: {e}"),
                )
            })?;
            let mut boxes = Vec::new();
            for line in lines {
                let Ok(words) = line.Words() else {
                    continue;
                };
                for word in words {
                    let Ok(text) = word.Text() else {
                        continue;
                    };
                    let Ok(rect) = word.BoundingRect() else {
                        continue;
                    };
                    if let Some(px) = winrt_rect_to_pixel_rect(
                        rect.X,
                        rect.Y,
                        rect.Width,
                        rect.Height,
                        width,
                        height,
                    ) {
                        boxes.push(OcrTextBox {
                            text: text.to_string_lossy(),
                            rect: px,
                            confidence: 1.0,
                        });
                    }
                }
            }
            Ok(boxes)
        }
    }
}

#[cfg(target_os = "windows")]
pub(crate) use native::WindowsOcrEngine;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn winrt_rect_converts_and_clamps_to_frame_pixels() {
        let rect = winrt_rect_to_pixel_rect(12.2, 24.8, 80.3, 19.1, 200, 100).unwrap();
        assert_eq!(
            rect,
            PixelRect {
                x: 12,
                y: 24,
                width: 81,
                height: 20,
            }
        );
        // Clamped at right/bottom edge
        let clamped = winrt_rect_to_pixel_rect(190.0, 90.0, 50.0, 50.0, 200, 100).unwrap();
        assert_eq!(
            clamped,
            PixelRect {
                x: 190,
                y: 90,
                width: 10,
                height: 10,
            }
        );
    }

    #[test]
    fn winrt_rect_rejects_empty_or_out_of_bounds() {
        assert!(winrt_rect_to_pixel_rect(0.0, 0.0, 0.0, 10.0, 100, 100).is_none());
        assert!(winrt_rect_to_pixel_rect(150.0, 0.0, 10.0, 10.0, 100, 100).is_none());
        assert!(winrt_rect_to_pixel_rect(f32::NAN, 0.0, 10.0, 10.0, 100, 100).is_none());
    }
}
