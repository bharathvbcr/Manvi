//! Native local macOS OCR engine using Apple's Vision framework (`VNRecognizeTextRequest`).
//!
//! Runs strictly in-process on the already-masked `MaskedOcrFrame` PNG bytes
//! with zero disk writes and zero network calls.

use desktop_core::PixelRect;

/// Converts a Vision normalized bounding box (origin at bottom-left, `[0, 1]`)
/// into top-left pixel coordinates within a `(frame_w, frame_h)` image.
pub(crate) fn vision_norm_rect_to_pixel_rect(
    x: f64,
    y: f64,
    width: f64,
    height: f64,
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
    let nx = x.clamp(0.0, 1.0);
    let ny_top = (1.0 - (y + height)).clamp(0.0, 1.0);
    let px = (nx * f64::from(frame_w)).round() as u32;
    let py = (ny_top * f64::from(frame_h)).round() as u32;
    let pw = (width.clamp(0.0, 1.0) * f64::from(frame_w))
        .round()
        .min(f64::from(frame_w.saturating_sub(px))) as u32;
    let ph = (height.clamp(0.0, 1.0) * f64::from(frame_h))
        .round()
        .min(f64::from(frame_h.saturating_sub(py))) as u32;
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

#[cfg(target_os = "macos")]
mod native {
    use super::vision_norm_rect_to_pixel_rect;
    use desktop_core::{
        Result, err,
        ocr::{MaskedOcrFrame, OcrEngine, OcrTextBox},
    };
    use objc2::{
        msg_send,
        rc::{Allocated, Retained},
        runtime::{AnyClass, AnyObject, Bool},
    };
    use objc2_core_foundation::CGRect;
    use objc2_foundation::{NSArray, NSData, NSDictionary, NSError, NSString};

    #[link(name = "Vision", kind = "framework")]
    unsafe extern "C" {}

    /// Local macOS Vision OCR engine backed by `VNRecognizeTextRequest`.
    #[derive(Debug, Default, Clone, Copy)]
    pub(crate) struct VisionOcrEngine;

    impl VisionOcrEngine {
        pub(crate) fn is_available() -> bool {
            AnyClass::get(c"VNRecognizeTextRequest").is_some()
                && AnyClass::get(c"VNImageRequestHandler").is_some()
        }
    }

    impl OcrEngine for VisionOcrEngine {
        fn recognize(&self, frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>> {
            let req_cls = AnyClass::get(c"VNRecognizeTextRequest").ok_or_else(|| {
                err(
                    "ocr_unavailable",
                    "macOS Vision VNRecognizeTextRequest class is unavailable",
                )
            })?;
            let handler_cls = AnyClass::get(c"VNImageRequestHandler").ok_or_else(|| {
                err(
                    "ocr_unavailable",
                    "macOS Vision VNImageRequestHandler class is unavailable",
                )
            })?;

            let png = frame.to_png_bytes()?;
            let data = NSData::with_bytes(&png);
            let options = NSDictionary::<NSString, AnyObject>::new();

            unsafe {
                let request: Retained<AnyObject> = msg_send![req_cls, new];
                // VNRequestTextRecognitionLevelAccurate = 0
                let _: () = msg_send![&request, setRecognitionLevel: 0isize];
                let _: () = msg_send![&request, setUsesLanguageCorrection: Bool::YES];

                let handler_alloc: Allocated<AnyObject> = msg_send![handler_cls, alloc];
                let handler: Option<Retained<AnyObject>> = msg_send![
                    handler_alloc,
                    initWithData: &*data,
                    options: &*options
                ];
                let handler = handler.ok_or_else(|| {
                    err(
                        "ocr_failed",
                        "Vision VNImageRequestHandler failed to initialize from masked PNG",
                    )
                })?;

                let requests = NSArray::from_retained_slice(std::slice::from_ref(&request));
                let mut ns_err: *mut NSError = std::ptr::null_mut();
                let ok: Bool = msg_send![
                    &handler,
                    performRequests: &*requests,
                    error: &mut ns_err
                ];
                if !ok.as_bool() {
                    let detail = ns_err
                        .as_ref()
                        .map(|e| e.localizedDescription().to_string())
                        .unwrap_or_else(|| "Vision text recognition failed".to_string());
                    return Err(err("ocr_failed", detail));
                }

                let results: Option<Retained<NSArray<AnyObject>>> = msg_send![&request, results];
                let mut boxes = Vec::new();
                if let Some(observations) = results {
                    for obs in observations.iter() {
                        let candidates: Option<Retained<NSArray<AnyObject>>> =
                            msg_send![&obs, topCandidates: 1usize];
                        let Some(candidates) = candidates else {
                            continue;
                        };
                        let Some(top) = candidates.firstObject() else {
                            continue;
                        };
                        let text: Option<Retained<NSString>> = msg_send![&top, string];
                        let Some(text) = text else {
                            continue;
                        };
                        let confidence: f32 = msg_send![&top, confidence];
                        let bbox: CGRect = msg_send![&obs, boundingBox];
                        if let Some(rect) = vision_norm_rect_to_pixel_rect(
                            bbox.origin.x,
                            bbox.origin.y,
                            bbox.size.width,
                            bbox.size.height,
                            frame.width(),
                            frame.height(),
                        ) {
                            boxes.push(OcrTextBox {
                                text: text.to_string(),
                                rect,
                                confidence: confidence.clamp(0.0, 1.0),
                            });
                        }
                    }
                }
                Ok(boxes)
            }
        }
    }
}

#[cfg(target_os = "macos")]
pub(crate) use native::VisionOcrEngine;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn vision_bottom_left_normalized_box_converts_to_top_left_pixels() {
        // Vision box near the top-left of a 1000x500 image: x=0.1, y=0.8, w=0.2, h=0.1
        // Top-left y = 1.0 - (0.8 + 0.1) = 0.1 -> 50px
        let rect = vision_norm_rect_to_pixel_rect(0.1, 0.8, 0.2, 0.1, 1000, 500).unwrap();
        assert_eq!(
            rect,
            PixelRect {
                x: 100,
                y: 50,
                width: 200,
                height: 50,
            }
        );
    }

    #[test]
    fn vision_invalid_or_empty_boxes_are_rejected() {
        assert!(vision_norm_rect_to_pixel_rect(0.1, 0.1, 0.0, 0.1, 100, 100).is_none());
        assert!(vision_norm_rect_to_pixel_rect(f64::NAN, 0.1, 0.2, 0.1, 100, 100).is_none());
        assert!(vision_norm_rect_to_pixel_rect(0.1, 0.1, 0.2, 0.1, 0, 100).is_none());
    }
}
