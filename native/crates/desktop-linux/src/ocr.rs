//! Local Linux OCR engine backed by the `tesseract` CLI over stdin/stdout pipes.
//!
//! No temporary files are written to disk and no network calls are made: the
//! already-masked PNG frame is piped directly into `tesseract stdin stdout` and
//! TSV bounding boxes are read from stdout.

use desktop_core::{
    DesktopError, MAX_RESPONSE_BYTES, PixelRect, Result, err,
    ocr::{MaskedOcrFrame, OcrEngine, OcrTextBox},
};
use std::{
    io::{ErrorKind, Read, Write},
    process::{Command, Stdio},
};

/// Local OCR engine executing `tesseract` over stdin/stdout pipes.
#[derive(Debug, Clone)]
pub struct TesseractOcrEngine {
    binary: String,
}

impl Default for TesseractOcrEngine {
    fn default() -> Self {
        Self {
            binary: "tesseract".to_string(),
        }
    }
}

impl TesseractOcrEngine {
    #[cfg(test)]
    pub fn with_binary(binary: impl Into<String>) -> Self {
        Self {
            binary: binary.into(),
        }
    }

    /// Returns `true` when the `tesseract` executable is available on `PATH`.
    #[cfg(target_os = "linux")]
    pub fn is_available() -> bool {
        Command::new("tesseract")
            .arg("--version")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status()
            .is_ok_and(|s| s.success())
    }
}

impl OcrEngine for TesseractOcrEngine {
    fn recognize(&self, frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>> {
        let png = frame.to_png_bytes()?;
        let mut child = Command::new(&self.binary)
            .args(["stdin", "stdout", "--psm", "6", "tsv"])
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .map_err(|e| match e.kind() {
                ErrorKind::NotFound => err(
                    "ocr_unavailable",
                    format!(
                        "Local OCR binary '{}' is not installed or not in PATH",
                        self.binary
                    ),
                ),
                _ => err("ocr_unavailable", format!("Failed to start local OCR: {e}")),
            })?;

        let write_result = if let Some(mut stdin) = child.stdin.take() {
            stdin.write_all(&png)
        } else {
            Err(std::io::Error::new(
                ErrorKind::BrokenPipe,
                "OCR process stdin unavailable",
            ))
        };

        let mut stdout_buf = Vec::new();
        if let Some(stdout) = child.stdout.take() {
            stdout
                .take((MAX_RESPONSE_BYTES + 1) as u64)
                .read_to_end(&mut stdout_buf)
                .map_err(|e| err("ocr_failed", format!("Failed to read OCR output: {e}")))?;
        }
        let mut stderr_buf = Vec::new();
        if let Some(stderr) = child.stderr.take() {
            stderr.take(8192).read_to_end(&mut stderr_buf).ok();
        }

        let status = child
            .wait()
            .map_err(|e| err("ocr_failed", format!("Failed waiting for local OCR: {e}")))?;

        if let Err(e) = write_result {
            return Err(err(
                "ocr_failed",
                format!("Failed to write masked frame to local OCR stdin: {e}"),
            ));
        }

        if stdout_buf.len() > MAX_RESPONSE_BYTES {
            return Err(err(
                "response_limit",
                "Local OCR output exceeded bounded response size",
            ));
        }

        if !status.success() {
            let detail = String::from_utf8_lossy(&stderr_buf).trim().to_string();
            return Err(ocr_exit_error(status.code(), &detail));
        }

        let tsv = String::from_utf8(stdout_buf).map_err(|e| {
            err(
                "ocr_failed",
                format!("Local OCR produced non-UTF-8 output: {e}"),
            )
        })?;
        Ok(parse_tesseract_tsv(&tsv))
    }
}

fn ocr_exit_error(code: Option<i32>, detail: &str) -> DesktopError {
    if detail.contains("Error opening data file") || detail.contains("tessdata") {
        err(
            "ocr_unavailable",
            format!("Local tesseract language data unavailable: {detail}"),
        )
    } else {
        err(
            "ocr_failed",
            format!("Local tesseract exited with {:?}: {detail}", code),
        )
    }
}

/// Parses `tesseract ... tsv` output into word-level `OcrTextBox` entries.
///
/// Tesseract TSV columns:
/// `level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext`
pub fn parse_tesseract_tsv(tsv: &str) -> Vec<OcrTextBox> {
    let mut boxes = Vec::new();
    for (idx, line) in tsv.lines().enumerate() {
        if idx == 0 && line.starts_with("level\t") {
            continue;
        }
        let cols: Vec<&str> = line.split('\t').collect();
        if cols.len() < 12 {
            continue;
        }
        let Ok(left) = cols[6].trim().parse::<u32>() else {
            continue;
        };
        let Ok(top) = cols[7].trim().parse::<u32>() else {
            continue;
        };
        let Ok(width) = cols[8].trim().parse::<u32>() else {
            continue;
        };
        let Ok(height) = cols[9].trim().parse::<u32>() else {
            continue;
        };
        let Ok(conf) = cols[10].trim().parse::<f32>() else {
            continue;
        };
        let text = cols[11..].join("\t").trim().to_string();
        if width == 0 || height == 0 || conf < 0.0 || text.is_empty() {
            continue;
        }
        boxes.push(OcrTextBox {
            text,
            rect: PixelRect {
                x: left,
                y: top,
                width,
                height,
            },
            confidence: (conf / 100.0).clamp(0.0, 1.0),
        });
    }
    boxes
}

#[cfg(test)]
mod tests {
    use super::*;
    use base64::{Engine, engine::general_purpose::STANDARD};
    use desktop_core::{Bounds, Screenshot, Window, ocr::mask_frame_for_ocr};
    use image::{DynamicImage, ImageFormat, RgbaImage};
    use std::io::Cursor;

    #[test]
    fn parse_tesseract_tsv_extracts_valid_word_boxes() {
        let sample = "\
level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext
1\t1\t0\t0\t0\t0\t0\t0\t400\t300\t-1\t
5\t1\t1\t1\t1\t1\t10\t20\t60\t18\t96.5\tSubmit
5\t1\t1\t1\t1\t2\t80\t20\t40\t18\t-1\tIgnored
5\t1\t1\t1\t1\t3\t130\t20\t0\t18\t90.0\tZeroWidth
5\t1\t1\t1\t1\t4\t140\t20\t50\t18\t88.0\t   
5\t1\t1\t1\t1\t5\t200\t25\t70\t20\t91.2\tCancel
";
        let boxes = parse_tesseract_tsv(sample);
        assert_eq!(boxes.len(), 2);
        assert_eq!(boxes[0].text, "Submit");
        assert_eq!(
            (
                boxes[0].rect.x,
                boxes[0].rect.y,
                boxes[0].rect.width,
                boxes[0].rect.height
            ),
            (10, 20, 60, 18)
        );
        assert!((boxes[0].confidence - 0.965).abs() < 0.001);
        assert_eq!(boxes[1].text, "Cancel");
        assert_eq!(
            (
                boxes[1].rect.x,
                boxes[1].rect.y,
                boxes[1].rect.width,
                boxes[1].rect.height
            ),
            (200, 25, 70, 20)
        );
    }

    #[test]
    fn missing_tesseract_binary_reports_deterministic_ocr_unavailable() {
        let window = Window {
            pid: 1,
            window_id: 1,
            title: "test".into(),
            process_identity: "test".into(),
            bounds: Bounds {
                x: 0.0,
                y: 0.0,
                width: 40.0,
                height: 20.0,
            },
            foreground: true,
            scale: 1.0,
        };
        let mut png = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(RgbaImage::new(40, 20))
            .write_to(&mut png, ImageFormat::Png)
            .unwrap();
        let screenshot = Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(png.into_inner()),
            width: 40,
            height: 20,
        };
        let frame = mask_frame_for_ocr(&window, &screenshot, &[], &[]).unwrap();
        let engine = TesseractOcrEngine::with_binary("nonexistent-manvi-tesseract-bin");
        let err = engine.recognize(&frame).unwrap_err();
        assert_eq!(err.code, "ocr_unavailable");
    }
}
