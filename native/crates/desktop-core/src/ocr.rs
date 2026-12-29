//! Optional read-only OCR provider contract for sparse-tree fallback.
//!
//! Concrete OCR engines live outside `desktop-core` and `manvi-desktop` so
//! heavy vision or ML runtimes are never coupled into the default broker binary.
use crate::{Bounds, Result, Screenshot, Window, bounded_text, err};
use serde::{Deserialize, Serialize};

/// A single recognized text span in desktop window coordinates.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct OcrTextSpan {
    pub text: String,
    pub bounds: Bounds,
    pub confidence: f32,
}

/// Optional read-only OCR provider for sparse-tree fallback.
pub trait OcrProvider: Send + Sync {
    /// Human-readable provider identifier (for diagnostics only).
    fn name(&self) -> &str;

    /// Extract read-only text spans from a scoped window screenshot.
    fn extract_text(&self, screenshot: &Screenshot, window: &Window) -> Result<Vec<OcrTextSpan>>;
}

/// Default no-op provider when no OCR engine is attached.
#[derive(Debug, Default, Clone, Copy)]
pub struct NullOcrProvider;

impl OcrProvider for NullOcrProvider {
    fn name(&self) -> &str {
        "none"
    }

    fn extract_text(&self, _screenshot: &Screenshot, _window: &Window) -> Result<Vec<OcrTextSpan>> {
        Ok(Vec::new())
    }
}

/// Run an optional read-only OCR provider and validate all returned spans
/// against the core text and geometry bounds.
pub fn extract_ocr_fallback(
    provider: Option<&dyn OcrProvider>,
    screenshot: &Screenshot,
    window: &Window,
) -> Result<Vec<OcrTextSpan>> {
    let Some(provider) = provider else {
        return Ok(Vec::new());
    };
    let spans = provider.extract_text(screenshot, window)?;
    let mut validated = Vec::with_capacity(spans.len());
    for span in spans {
        let text = bounded_text(span.text)?;
        if !span.bounds.valid() {
            return Err(err(
                "ocr_invalid_bounds",
                "OCR provider returned invalid span bounds",
            ));
        }
        if !span.confidence.is_finite() || !(0.0..=1.0).contains(&span.confidence) {
            return Err(err(
                "ocr_invalid_confidence",
                "OCR provider returned out-of-range confidence",
            ));
        }
        validated.push(OcrTextSpan {
            text,
            bounds: span.bounds,
            confidence: span.confidence,
        });
    }
    Ok(validated)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::MAX_TEXT_BYTES;

    fn sample_window() -> Window {
        Window {
            pid: 42,
            window_id: 7,
            title: "Demo".into(),
            process_identity: "42:1:/demo".into(),
            bounds: Bounds {
                x: 0.0,
                y: 0.0,
                width: 400.0,
                height: 300.0,
            },
            foreground: true,
            scale: 1.0,
        }
    }

    fn sample_shot() -> Screenshot {
        Screenshot {
            mime_type: "image/png".into(),
            base64: "AAAA".into(),
            width: 400,
            height: 300,
        }
    }

    struct StubOcr {
        spans: Vec<OcrTextSpan>,
    }

    impl OcrProvider for StubOcr {
        fn name(&self) -> &str {
            "stub"
        }

        fn extract_text(
            &self,
            _screenshot: &Screenshot,
            _window: &Window,
        ) -> Result<Vec<OcrTextSpan>> {
            Ok(self.spans.clone())
        }
    }

    #[test]
    fn null_and_absent_ocr_providers_return_empty() {
        let w = sample_window();
        let s = sample_shot();
        assert!(extract_ocr_fallback(None, &s, &w).unwrap().is_empty());
        let null = NullOcrProvider;
        assert_eq!(null.name(), "none");
        assert!(
            extract_ocr_fallback(Some(&null), &s, &w)
                .unwrap()
                .is_empty()
        );
    }

    #[test]
    fn ocr_fallback_validates_text_bounds_and_confidence() {
        let w = sample_window();
        let s = sample_shot();
        let valid = StubOcr {
            spans: vec![OcrTextSpan {
                text: "Balance".into(),
                bounds: Bounds {
                    x: 10.0,
                    y: 20.0,
                    width: 80.0,
                    height: 18.0,
                },
                confidence: 0.98,
            }],
        };
        let out = extract_ocr_fallback(Some(&valid), &s, &w).unwrap();
        assert_eq!(out.len(), 1);
        assert_eq!(out[0].text, "Balance");

        let bad_bounds = StubOcr {
            spans: vec![OcrTextSpan {
                text: "X".into(),
                bounds: Bounds {
                    x: 0.0,
                    y: 0.0,
                    width: 0.0,
                    height: 10.0,
                },
                confidence: 0.9,
            }],
        };
        assert_eq!(
            extract_ocr_fallback(Some(&bad_bounds), &s, &w)
                .unwrap_err()
                .code,
            "ocr_invalid_bounds"
        );

        let bad_conf = StubOcr {
            spans: vec![OcrTextSpan {
                text: "X".into(),
                bounds: Bounds {
                    x: 1.0,
                    y: 1.0,
                    width: 10.0,
                    height: 10.0,
                },
                confidence: 1.5,
            }],
        };
        assert_eq!(
            extract_ocr_fallback(Some(&bad_conf), &s, &w)
                .unwrap_err()
                .code,
            "ocr_invalid_confidence"
        );

        let oversized = StubOcr {
            spans: vec![OcrTextSpan {
                text: "a".repeat(MAX_TEXT_BYTES + 1),
                bounds: Bounds {
                    x: 1.0,
                    y: 1.0,
                    width: 10.0,
                    height: 10.0,
                },
                confidence: 0.5,
            }],
        };
        assert_eq!(
            extract_ocr_fallback(Some(&oversized), &s, &w)
                .unwrap_err()
                .code,
            "attribute_limit"
        );
    }
}
