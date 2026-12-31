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
    process::{Child, Command, ExitStatus, Stdio},
    thread,
    time::{Duration, Instant},
};

/// Recognition is an extra on an observation the broker allows twelve seconds
/// for, so it gives up well before that.
const DEADLINE: Duration = Duration::from_secs(4);

/// Local OCR engine executing `tesseract` over stdin/stdout pipes.
#[derive(Debug, Clone)]
pub(crate) struct TesseractOcrEngine {
    binary: String,
    deadline: Duration,
}

impl Default for TesseractOcrEngine {
    fn default() -> Self {
        Self {
            binary: "tesseract".to_string(),
            deadline: DEADLINE,
        }
    }
}

impl TesseractOcrEngine {
    /// Whether the executable can be started. It is not run to completion.
    #[cfg(target_os = "linux")]
    pub(crate) fn is_available() -> bool {
        Command::new("tesseract")
            .arg("--version")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status()
            .is_ok_and(|s| s.success())
    }
}

/// Waits for `child`, or ends it at `until`.
fn wait_until(child: &mut Child, until: Instant) -> Result<ExitStatus> {
    loop {
        match child.try_wait() {
            Ok(Some(status)) => return Ok(status),
            Ok(None) if Instant::now() < until => thread::sleep(Duration::from_millis(10)),
            Ok(None) => {
                let _killed = child.kill();
                let _reaped = child.wait();
                return Err(err("ocr_timeout", "Local OCR took too long"));
            }
            Err(e) => {
                let _killed = child.kill();
                let _reaped = child.wait();
                return Err(err("ocr_failed", format!("Failed waiting for OCR: {e}")));
            }
        }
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
        let until = Instant::now() + self.deadline;
        let (Some(mut stdin), Some(stdout), Some(stderr)) =
            (child.stdin.take(), child.stdout.take(), child.stderr.take())
        else {
            return Err(err("ocr_failed", "OCR process pipes unavailable"));
        };
        // Each pipe has its own thread, so none of them can fill up and block
        // another, and ending the process at the deadline ends all three.
        let (status, written, stdout, stderr) = thread::scope(|scope| {
            let written = scope.spawn(move || stdin.write_all(&png));
            let out = scope.spawn(move || read_up_to(stdout, MAX_RESPONSE_BYTES + 1));
            let errors = scope.spawn(move || read_up_to(stderr, 8192));
            let status = wait_until(&mut child, until);
            (status, written.join(), out.join(), errors.join())
        });
        let status = status?;
        let (Ok(written), Ok(stdout), Ok(stderr)) = (written, stdout, stderr) else {
            return Err(err("ocr_failed", "A local OCR pipe thread failed"));
        };
        if !status.success() {
            return Err(ocr_exit_error(
                status.code(),
                String::from_utf8_lossy(&stderr.unwrap_or_default()).trim(),
            ));
        }
        written.map_err(|e| err("ocr_failed", format!("Failed to write to OCR: {e}")))?;
        let stdout = stdout.map_err(|e| err("ocr_failed", format!("Failed to read OCR: {e}")))?;
        if stdout.len() > MAX_RESPONSE_BYTES {
            return Err(err("ocr_failed", "Local OCR output exceeded its limit"));
        }
        let tsv = String::from_utf8(stdout)
            .map_err(|e| err("ocr_failed", format!("OCR output is not UTF-8: {e}")))?;
        Ok(parse_tesseract_tsv(&tsv))
    }
}

/// Keeps the first `limit` bytes and drains the rest.
fn read_up_to(mut pipe: impl Read, limit: usize) -> std::io::Result<Vec<u8>> {
    let mut kept = Vec::new();
    pipe.by_ref().take(limit as u64).read_to_end(&mut kept)?;
    std::io::copy(&mut pipe, &mut std::io::sink())?;
    Ok(kept)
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
fn parse_tesseract_tsv(tsv: &str) -> Vec<OcrTextBox> {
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
    use desktop_core::{Bounds, Window, ocr::mask_frame_for_ocr};
    use image::RgbaImage;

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

    fn frame() -> MaskedOcrFrame {
        let window = Window {
            bounds: Bounds {
                x: 0.0,
                y: 0.0,
                width: 40.0,
                height: 20.0,
            },
            ..Window::default()
        };
        mask_frame_for_ocr(&window, RgbaImage::new(40, 20), &[], &[]).unwrap()
    }

    #[test]
    fn missing_tesseract_binary_reports_deterministic_ocr_unavailable() {
        let engine = TesseractOcrEngine {
            binary: "nonexistent-manvi-tesseract-bin".into(),
            ..TesseractOcrEngine::default()
        };
        assert_eq!(
            engine.recognize(&frame()).unwrap_err().code,
            "ocr_unavailable"
        );
    }

    #[cfg(unix)]
    #[test]
    fn a_stuck_recognizer_is_ended_at_its_deadline() {
        use std::os::unix::fs::PermissionsExt;
        let path = std::env::temp_dir().join(format!("manvi-stuck-ocr-{}", std::process::id()));
        std::fs::write(&path, "#!/bin/sh\nexec sleep 30\n").unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o700)).unwrap();
        let engine = TesseractOcrEngine {
            binary: path.to_string_lossy().into_owned(),
            deadline: Duration::from_millis(200),
        };
        let started = Instant::now();
        let result = engine.recognize(&frame());
        std::fs::remove_file(&path).unwrap();
        assert_eq!(result.unwrap_err().code, "ocr_timeout");
        assert!(started.elapsed() < Duration::from_secs(5));
    }
}
