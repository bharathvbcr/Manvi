//! Local OCR fallback pipeline with mandatory in-memory masking of password fields
//! and host-declared protected regions.
//!
//! Security invariants:
//! - Raw screenshots are decoded strictly in memory and never persisted to disk.
//! - Password-field bounding boxes (`node.password == true`) and host-declared
//!   `protected_regions` are overwritten with opaque solid pixels in memory
//!   BEFORE any OCR engine inspects the frame.
//! - Missing or invalid bounds on a password field or protected region fail
//!   closed (`ocr_mask_bounds_missing`) rather than running OCR unmasked.
//! - Synthesized nodes are tagged with `source: Some("ocr_text")`, are read-only
//!   (`editable: false`, `actions: vec![]`), and are bounded by `MAX_NODES` and
//!   `MAX_TEXT_BYTES`.

use crate::{
    Bounds, MAX_IMAGE_PIXELS, MAX_NODES, Node, PixelRect, Result, Screenshot, Window, bounded_text,
    err,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use image::{DynamicImage, ImageFormat, ImageReader, Limits, Rgba, RgbaImage};
use std::io::Cursor;

/// Marker placed in `Node::source` for every OCR-synthesized text node.
pub const OCR_TEXT_SOURCE: &str = "ocr_text";

/// Minimum number of non-window accessibility nodes with non-empty text before
/// an accessibility tree is considered rich enough to skip OCR fallback.
const SPARSE_MIN_TEXT_NODES: usize = 2;

/// Extra 1-pixel safety margin around masked rectangles to prevent anti-aliased
/// glyphs on the border from leaking into OCR.
const MASK_SAFETY_PAD_PX: u32 = 1;

const MAX_PNG_BYTES: usize = 12 * 1024 * 1024;
const MASK_FILL: Rgba<u8> = Rgba([0, 0, 0, 255]);

/// Returns true when local OCR fallback should run: either the accessibility
/// walk was incomplete/truncated (`!complete`) or the tree is sparse (e.g., a
/// canvas-rendered or Electron surface with fewer than `SPARSE_MIN_TEXT_NODES`
/// non-window nodes carrying text).
pub fn should_run_ocr(nodes: &[Node], complete: bool) -> bool {
    if !complete {
        return true;
    }
    let text_nodes = nodes
        .iter()
        .filter(|n| n.role != "window")
        .filter(|n| {
            !n.name.trim().is_empty() || n.value.as_deref().is_some_and(|v| !v.trim().is_empty())
        })
        .count();
    text_nodes < SPARSE_MIN_TEXT_NODES
}

/// A decoded RGBA frame whose password-field rectangles and host-declared
/// protected regions have already been overwritten in memory.
///
/// OCR backends accept ONLY `&MaskedOcrFrame`, making it structurally
/// impossible to pass an unmasked `Screenshot` directly to an OCR engine.
#[derive(Debug, Clone)]
pub struct MaskedOcrFrame {
    image: RgbaImage,
    masked_rects: Vec<PixelRect>,
}

impl MaskedOcrFrame {
    pub fn width(&self) -> u32 {
        self.image.width()
    }

    pub fn height(&self) -> u32 {
        self.image.height()
    }

    pub fn image(&self) -> &RgbaImage {
        &self.image
    }

    pub fn masked_rects(&self) -> &[PixelRect] {
        &self.masked_rects
    }

    /// Encodes the already-masked frame to in-memory PNG bytes (e.g. for piping
    /// to a local OCR process over stdin without writing any file to disk).
    pub fn to_png_bytes(&self) -> Result<Vec<u8>> {
        let mut cursor = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(self.image.clone())
            .write_to(&mut cursor, ImageFormat::Png)
            .map_err(|e| err("ocr_encode", e.to_string()))?;
        Ok(cursor.into_inner())
    }
}

/// One text box returned by a local OCR engine in pixel coordinates of the
/// captured window frame.
#[derive(Debug, Clone, PartialEq)]
pub struct OcrTextBox {
    pub text: String,
    pub rect: PixelRect,
    pub confidence: f32,
}

/// Local, offline OCR engine interface. Implementations must perform strictly
/// local inference with zero external network calls and zero raw screenshot
/// persistence.
pub trait OcrEngine {
    fn recognize(&self, frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>>;
}

fn decode_screenshot_rgba(screenshot: &Screenshot) -> Result<RgbaImage> {
    if screenshot.mime_type != "image/png"
        || screenshot.width == 0
        || screenshot.height == 0
        || u64::from(screenshot.width) * u64::from(screenshot.height) > MAX_IMAGE_PIXELS as u64
    {
        return Err(err(
            "ocr_invalid_frame",
            "OCR requires a bounded PNG screenshot",
        ));
    }
    if screenshot.base64.len() > MAX_PNG_BYTES.div_ceil(3) * 4 {
        return Err(err("image_limit", "Encoded screenshot exceeds byte limit"));
    }
    let bytes = STANDARD
        .decode(&screenshot.base64)
        .map_err(|_| err("ocr_invalid_frame", "Screenshot base64 is invalid"))?;
    if bytes.len() > MAX_PNG_BYTES {
        return Err(err("image_limit", "Screenshot PNG exceeds byte limit"));
    }
    let mut reader = ImageReader::with_format(Cursor::new(&bytes), ImageFormat::Png);
    let mut limits = Limits::default();
    limits.max_image_width = Some(screenshot.width);
    limits.max_image_height = Some(screenshot.height);
    limits.max_alloc = Some(
        (u64::from(screenshot.width) * u64::from(screenshot.height) * 16)
            .saturating_add(1024 * 1024),
    );
    reader.limits(limits);
    let image = reader
        .decode()
        .map_err(|_| err("ocr_invalid_frame", "Screenshot PNG could not be decoded"))?
        .into_rgba8();
    if image.width() != screenshot.width || image.height() != screenshot.height {
        return Err(err(
            "ocr_invalid_frame",
            "Screenshot PNG dimensions differ from metadata",
        ));
    }
    Ok(image)
}

fn bounds_to_pixel_rect(
    window: &Window,
    frame_w: u32,
    frame_h: u32,
    bounds: Bounds,
) -> Option<PixelRect> {
    let sx = f64::from(frame_w) / window.bounds.width;
    let sy = f64::from(frame_h) / window.bounds.height;
    let left = ((bounds.x - window.bounds.x) * sx).floor() - f64::from(MASK_SAFETY_PAD_PX);
    let top = ((bounds.y - window.bounds.y) * sy).floor() - f64::from(MASK_SAFETY_PAD_PX);
    let right =
        ((bounds.x + bounds.width - window.bounds.x) * sx).ceil() + f64::from(MASK_SAFETY_PAD_PX);
    let bottom =
        ((bounds.y + bounds.height - window.bounds.y) * sy).ceil() + f64::from(MASK_SAFETY_PAD_PX);

    let x0 = left.clamp(0.0, f64::from(frame_w)) as u32;
    let y0 = top.clamp(0.0, f64::from(frame_h)) as u32;
    let x1 = right.clamp(0.0, f64::from(frame_w)) as u32;
    let y1 = bottom.clamp(0.0, f64::from(frame_h)) as u32;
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

fn pixel_rects_overlap(a: PixelRect, b: PixelRect) -> bool {
    let ax1 = a.x.saturating_add(a.width);
    let ay1 = a.y.saturating_add(a.height);
    let bx1 = b.x.saturating_add(b.width);
    let by1 = b.y.saturating_add(b.height);
    a.x < bx1 && b.x < ax1 && a.y < by1 && b.y < ay1
}

/// Decodes `screenshot` in memory and masks every password-field bounding box
/// and host-declared protected region before OCR can touch any pixels.
pub fn mask_frame_for_ocr(
    window: &Window,
    screenshot: &Screenshot,
    nodes: &[Node],
    protected_regions: &[Bounds],
) -> Result<MaskedOcrFrame> {
    if !window.bounds.valid() {
        return Err(err(
            "geometry_invalid",
            "OCR requires valid window bounds for coordinate masking",
        ));
    }
    let mut image = decode_screenshot_rgba(screenshot)?;
    let frame_w = image.width();
    let frame_h = image.height();

    let mut mask_bounds = Vec::new();
    for node in nodes {
        if node.password {
            let Some(bounds) = node.bounds.filter(|b| b.valid()) else {
                return Err(err(
                    "ocr_mask_bounds_missing",
                    "Password field lacks valid bounds; refusing unmasked OCR",
                ));
            };
            mask_bounds.push(bounds);
        }
    }
    for &region in protected_regions {
        if !region.valid() {
            return Err(err(
                "ocr_mask_bounds_missing",
                "Host-declared protected region has invalid bounds; refusing unmasked OCR",
            ));
        }
        mask_bounds.push(region);
    }

    let mut masked_rects = Vec::new();
    for bounds in mask_bounds {
        if let Some(rect) = bounds_to_pixel_rect(window, frame_w, frame_h, bounds) {
            for y in rect.y..rect.y + rect.height {
                for x in rect.x..rect.x + rect.width {
                    image.put_pixel(x, y, MASK_FILL);
                }
            }
            masked_rects.push(rect);
        }
    }

    Ok(MaskedOcrFrame {
        image,
        masked_rects,
    })
}

/// Converts a pixel rectangle inside the captured window frame into desktop
/// screen coordinates matching `Window::bounds`.
pub fn pixel_rect_to_screen_bounds(
    window: &Window,
    frame_w: u32,
    frame_h: u32,
    rect: PixelRect,
) -> Bounds {
    let sx = window.bounds.width / f64::from(frame_w);
    let sy = window.bounds.height / f64::from(frame_h);
    Bounds {
        x: window.bounds.x + f64::from(rect.x) * sx,
        y: window.bounds.y + f64::from(rect.y) * sy,
        width: f64::from(rect.width) * sx,
        height: f64::from(rect.height) * sy,
    }
}

/// Masks protected/password regions in memory, invokes the local OCR engine,
/// and synthesizes bounded read-only `ocr_text` nodes with desktop screen bounds.
pub fn run_ocr_fallback<E: OcrEngine>(
    engine: &E,
    window: &Window,
    screenshot: &Screenshot,
    existing_nodes: &[Node],
    protected_regions: &[Bounds],
) -> Result<Vec<Node>> {
    let masked = mask_frame_for_ocr(window, screenshot, existing_nodes, protected_regions)?;
    let boxes = engine.recognize(&masked)?;
    let budget = MAX_NODES.saturating_sub(existing_nodes.len());
    if budget == 0 {
        return Ok(Vec::new());
    }
    let parent = existing_nodes.first().map(|n| n.id.clone());
    let frame_w = masked.width();
    let frame_h = masked.height();

    let mut out = Vec::new();
    for item in boxes {
        if out.len() >= budget {
            break;
        }
        let trimmed = item.text.trim();
        if trimmed.is_empty() {
            continue;
        }
        if item.rect.width == 0
            || item.rect.height == 0
            || item.rect.x.saturating_add(item.rect.width) > frame_w
            || item.rect.y.saturating_add(item.rect.height) > frame_h
        {
            continue;
        }
        // Defense-in-depth: never emit an OCR node overlapping a masked region.
        if masked
            .masked_rects()
            .iter()
            .any(|&m| pixel_rects_overlap(item.rect, m))
        {
            continue;
        }
        let text = bounded_text(trimmed.to_owned())?;
        let bounds = pixel_rect_to_screen_bounds(window, frame_w, frame_h, item.rect);
        if !bounds.valid() {
            continue;
        }
        let idx = out.len();
        out.push(Node {
            id: format!("ocr-{idx}"),
            role: "text".into(),
            name: text,
            value: None,
            identifier: None,
            parent: parent.clone(),
            bounds: Some(bounds),
            enabled: true,
            editable: false,
            actions: Vec::new(),
            native_path: Vec::new(),
            source: Some(OCR_TEXT_SOURCE.into()),
            password: false,
        });
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{PixelPoint, VisualAnchor, resolve_visual, sha256_hex};

    fn test_window() -> Window {
        Window {
            pid: 42,
            window_id: 7,
            title: "Canvas App".into(),
            process_identity: "42:1:/app".into(),
            bounds: Bounds {
                x: 100.0,
                y: 200.0,
                width: 200.0,
                height: 100.0,
            },
            foreground: true,
            scale: 2.0,
        }
    }

    fn encode_rgba_png(img: &RgbaImage) -> (Vec<u8>, Screenshot) {
        let mut cursor = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(img.clone())
            .write_to(&mut cursor, ImageFormat::Png)
            .unwrap();
        let bytes = cursor.into_inner();
        let shot = Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(&bytes),
            width: img.width(),
            height: img.height(),
        };
        (bytes, shot)
    }

    fn sparse_window_nodes() -> Vec<Node> {
        vec![Node {
            id: "n0".into(),
            role: "window".into(),
            name: "Canvas App".into(),
            value: None,
            identifier: None,
            parent: None,
            bounds: Some(test_window().bounds),
            enabled: true,
            editable: false,
            actions: vec![],
            native_path: vec![],
            source: None,
            password: false,
        }]
    }

    struct StubOcr {
        boxes: Vec<OcrTextBox>,
    }
    impl OcrEngine for StubOcr {
        fn recognize(&self, frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>> {
            // Only return boxes whose center pixel is NOT masked black.
            Ok(self
                .boxes
                .iter()
                .filter(|b| {
                    let cx = b.rect.x + b.rect.width / 2;
                    let cy = b.rect.y + b.rect.height / 2;
                    cx < frame.width()
                        && cy < frame.height()
                        && *frame.image().get_pixel(cx, cy) != MASK_FILL
                })
                .cloned()
                .collect())
        }
    }

    struct UnavailableOcr;
    impl OcrEngine for UnavailableOcr {
        fn recognize(&self, _frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>> {
            Err(err("ocr_unavailable", "Local OCR runtime is unavailable"))
        }
    }

    #[test]
    fn should_run_ocr_triggers_on_sparse_or_incomplete_trees_only() {
        let sparse = sparse_window_nodes();
        assert!(should_run_ocr(&sparse, true));
        assert!(should_run_ocr(&sparse, false));

        let rich = vec![
            sparse[0].clone(),
            Node {
                id: "n1".into(),
                role: "button".into(),
                name: "Submit".into(),
                value: None,
                identifier: None,
                parent: Some("n0".into()),
                bounds: None,
                enabled: true,
                editable: false,
                actions: vec!["press".into()],
                native_path: vec![0],
                source: None,
                password: false,
            },
            Node {
                id: "n2".into(),
                role: "text".into(),
                name: "Balance: $42.00".into(),
                value: None,
                identifier: None,
                parent: Some("n0".into()),
                bounds: None,
                enabled: true,
                editable: false,
                actions: vec![],
                native_path: vec![1],
                source: None,
                password: false,
            },
        ];
        assert!(!should_run_ocr(&rich, true));
        assert!(should_run_ocr(&rich, false));
    }

    #[test]
    fn masks_password_and_protected_regions_in_memory_before_ocr() {
        let window = test_window();
        // Frame is 400x200 (scale 2.0 over 200x100 window).
        let img = RgbaImage::from_pixel(400, 200, Rgba([240, 240, 240, 255]));
        let (_, shot) = encode_rgba_png(&img);

        let mut nodes = sparse_window_nodes();
        nodes.push(Node {
            id: "n1".into(),
            role: "text_field".into(),
            name: "Password".into(),
            value: None,
            identifier: Some("pw".into()),
            parent: Some("n0".into()),
            // Desktop coords: x=110..160, y=210..230 => pixels: x=20..120, y=20..60
            bounds: Some(Bounds {
                x: 110.0,
                y: 210.0,
                width: 50.0,
                height: 20.0,
            }),
            enabled: true,
            editable: true,
            actions: vec![],
            native_path: vec![0],
            source: None,
            password: true,
        });
        // Host-declared protected region: x=110..160, y=250..270 => pixels: x=20..120, y=100..140
        let protected = vec![Bounds {
            x: 110.0,
            y: 250.0,
            width: 50.0,
            height: 20.0,
        }];

        let masked = mask_frame_for_ocr(&window, &shot, &nodes, &protected).unwrap();
        // Password interior pixel is masked black.
        assert_eq!(*masked.image().get_pixel(50, 40), MASK_FILL);
        // Protected region interior pixel is masked black.
        assert_eq!(*masked.image().get_pixel(50, 120), MASK_FILL);
        // Unmasked label region remains white.
        assert_eq!(
            *masked.image().get_pixel(300, 40),
            Rgba([240, 240, 240, 255])
        );

        let engine = StubOcr {
            boxes: vec![
                OcrTextBox {
                    text: "hunter2".into(),
                    rect: PixelRect {
                        x: 25,
                        y: 25,
                        width: 60,
                        height: 20,
                    },
                    confidence: 0.99,
                },
                OcrTextBox {
                    text: "SSN-123-45".into(),
                    rect: PixelRect {
                        x: 25,
                        y: 105,
                        width: 60,
                        height: 20,
                    },
                    confidence: 0.99,
                },
                OcrTextBox {
                    text: "Sign In".into(),
                    rect: PixelRect {
                        x: 260,
                        y: 20,
                        width: 80,
                        height: 30,
                    },
                    confidence: 0.98,
                },
            ],
        };

        let synthesized = run_ocr_fallback(&engine, &window, &shot, &nodes, &protected).unwrap();
        assert_eq!(synthesized.len(), 1);
        assert_eq!(synthesized[0].name, "Sign In");
        assert_eq!(synthesized[0].source.as_deref(), Some(OCR_TEXT_SOURCE));
        assert_eq!(synthesized[0].role, "text");
        assert!(!synthesized[0].editable);
        assert!(synthesized[0].actions.is_empty());
        // Screen bounds: x = 100 + 260/2 = 230, y = 200 + 20/2 = 210, w = 40, h = 15.
        assert_eq!(
            synthesized[0].bounds,
            Some(Bounds {
                x: 230.0,
                y: 210.0,
                width: 40.0,
                height: 15.0,
            })
        );
    }

    #[test]
    fn password_field_without_bounds_refuses_unmasked_ocr() {
        let window = test_window();
        let img = RgbaImage::from_pixel(400, 200, Rgba([240, 240, 240, 255]));
        let (_, shot) = encode_rgba_png(&img);
        let mut nodes = sparse_window_nodes();
        nodes.push(Node {
            id: "n1".into(),
            role: "text_field".into(),
            name: "Secret".into(),
            value: None,
            identifier: None,
            parent: Some("n0".into()),
            bounds: None,
            enabled: true,
            editable: true,
            actions: vec![],
            native_path: vec![0],
            source: None,
            password: true,
        });
        let err = mask_frame_for_ocr(&window, &shot, &nodes, &[]).unwrap_err();
        assert_eq!(err.code, "ocr_mask_bounds_missing");
    }

    #[test]
    fn unavailable_ocr_runtime_reports_deterministic_error() {
        let window = test_window();
        let img = RgbaImage::from_pixel(400, 200, Rgba([240, 240, 240, 255]));
        let (_, shot) = encode_rgba_png(&img);
        let err = run_ocr_fallback(&UnavailableOcr, &window, &shot, &sparse_window_nodes(), &[])
            .unwrap_err();
        assert_eq!(err.code, "ocr_unavailable");
    }

    #[test]
    fn ocr_fallback_preserves_exact_pixel_visual_anchor_matching() {
        let window = test_window();
        let mut img = RgbaImage::from_pixel(400, 200, Rgba([20, 20, 20, 255]));
        // Draw a unique 16x16 template at (300, 120).
        let mut tpl = RgbaImage::from_pixel(16, 16, Rgba([20, 20, 20, 255]));
        for y in 0..16 {
            for x in 0..16 {
                let c = Rgba([
                    ((x * 13 + y * 7) % 255) as u8,
                    ((x * 5 + y * 11) % 255) as u8,
                    200,
                    255,
                ]);
                tpl.put_pixel(x, y, c);
                img.put_pixel(300 + x, 120 + y, c);
            }
        }
        let (_, shot) = encode_rgba_png(&img);
        let (tpl_bytes, _) = encode_rgba_png(&tpl);
        let anchor = VisualAnchor {
            png_base64: STANDARD.encode(&tpl_bytes),
            sha256: sha256_hex(&tpl_bytes),
            width: 16,
            height: 16,
            frame_width: 400,
            frame_height: 200,
            window_width: 200.0,
            window_height: 100.0,
            scale: 2.0,
            search: PixelRect {
                x: 280,
                y: 100,
                width: 60,
                height: 60,
            },
            click: PixelPoint { x: 8, y: 8 },
        };

        // Run OCR fallback on the same screenshot (does not mutate original Screenshot).
        let engine = StubOcr {
            boxes: vec![OcrTextBox {
                text: "Canvas Label".into(),
                rect: PixelRect {
                    x: 20,
                    y: 20,
                    width: 100,
                    height: 24,
                },
                confidence: 0.95,
            }],
        };
        let ocr_nodes =
            run_ocr_fallback(&engine, &window, &shot, &sparse_window_nodes(), &[]).unwrap();
        assert_eq!(ocr_nodes.len(), 1);
        assert_eq!(ocr_nodes[0].source.as_deref(), Some(OCR_TEXT_SOURCE));

        // Exact-pixel VisualAnchor resolution still succeeds on the untouched screenshot.
        let matched = resolve_visual(&window, &shot, &anchor, "obs-1").unwrap();
        assert_eq!(matched.matched.x, 300);
        assert_eq!(matched.matched.y, 120);
    }
}
