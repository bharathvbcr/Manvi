//! Local text recognition for windows whose accessibility tree says little: a
//! canvas, a remote desktop, some Electron surfaces.
//!
//! - It runs inside the helper, on pixels in memory. Nothing is written to disk
//!   and nothing is sent anywhere.
//! - An engine is only ever given a [`MaskedOcrFrame`], whose password fields
//!   and host-declared protected regions are already black.
//! - What it finds is appended as nodes marked [`OCR_TEXT_SOURCE`]. They are not
//!   accessibility elements: they take no part in the state fingerprint, and the
//!   only action on them is an approved click, dispatched as a visual target so
//!   that the pixels are checked again first.
use crate::{
    Bounds, MAX_NODES, Node, PixelPoint, PixelRect, Result, Screenshot, VisualAnchor, VisualMatch,
    Window, bounded_text, encode_screenshot, err, mask_password_fields, privacy::mask_regions,
    resolve_visual, sha256_hex, visual::decode_frame,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use image::RgbaImage;

/// `Node::source` of a node found by text recognition.
pub const OCR_TEXT_SOURCE: &str = "ocr_text";

/// With fewer nodes than this carrying text, a tree is considered sparse.
const SPARSE_MIN_TEXT_NODES: usize = 2;

/// Sizes a visual anchor may have; see `VisualAnchor::validate`.
const ANCHOR_SIDE: std::ops::RangeInclusive<u32> = 8..=128;

/// True when the walk was cut short or the tree carries next to no text.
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

/// The accessibility nodes of an observation, without recognized text. This is
/// what a later walk can be compared with.
pub fn accessibility_nodes(nodes: &[Node]) -> Vec<Node> {
    nodes
        .iter()
        .filter(|n| n.source.is_none())
        .cloned()
        .collect()
}

/// An image whose password fields and protected regions are black. It can only
/// be made by masking, so an engine cannot be handed raw pixels.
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

    /// The masked frame as PNG bytes, for an engine that reads an image file
    /// format from memory or a pipe.
    pub fn to_png_bytes(&self) -> Result<Vec<u8>> {
        let shot = encode_screenshot(self.width(), self.height(), self.image.as_raw().clone())?;
        STANDARD
            .decode(shot.base64)
            .map_err(|e| err("ocr_failed", e.to_string()))
    }
}

/// One piece of text found by an engine, in pixels of the frame.
#[derive(Debug, Clone, PartialEq)]
pub struct OcrTextBox {
    pub text: String,
    pub rect: PixelRect,
    pub confidence: f32,
}

/// A recognizer that works on this machine only.
pub trait OcrEngine {
    fn recognize(&self, frame: &MaskedOcrFrame) -> Result<Vec<OcrTextBox>>;
}

/// Masks `image` for recognition. A protected region that is not a rectangle
/// protects nothing, so it refuses instead.
pub fn mask_frame_for_ocr(
    window: &Window,
    mut image: RgbaImage,
    nodes: &[Node],
    protected_regions: &[Bounds],
) -> Result<MaskedOcrFrame> {
    if !window.bounds.valid() || protected_regions.iter().any(|r| !r.valid()) {
        return Err(err(
            "mask_bounds_missing",
            "A protected region has no usable bounds, so its pixels cannot be hidden",
        ));
    }
    let mut masked_rects = mask_password_fields(window, &mut image, nodes)?;
    masked_rects.extend(mask_regions(
        window,
        &mut image,
        protected_regions.iter().copied(),
    )?);
    Ok(MaskedOcrFrame {
        image,
        masked_rects,
    })
}

/// Where a rectangle of the frame is on the desktop.
fn pixel_rect_to_screen_bounds(window: &Window, frame: &RgbaImage, rect: PixelRect) -> Bounds {
    let sx = window.bounds.width / f64::from(frame.width());
    let sy = window.bounds.height / f64::from(frame.height());
    Bounds {
        x: window.bounds.x + f64::from(rect.x) * sx,
        y: window.bounds.y + f64::from(rect.y) * sy,
        width: f64::from(rect.width) * sx,
        height: f64::from(rect.height) * sy,
    }
}

fn overlaps(a: PixelRect, b: PixelRect) -> bool {
    a.x < b.x.saturating_add(b.width)
        && b.x < a.x.saturating_add(a.width)
        && a.y < b.y.saturating_add(b.height)
        && b.y < a.y.saturating_add(a.height)
}

/// Masks, recognizes, and returns what was found as read-only nodes. A box an
/// engine got wrong (empty, outside the frame, over a mask, without a sane
/// confidence, or with oversized text) is left out.
pub fn run_ocr_fallback(
    engine: &dyn OcrEngine,
    window: &Window,
    image: RgbaImage,
    existing_nodes: &[Node],
    protected_regions: &[Bounds],
) -> Result<Vec<Node>> {
    let budget = MAX_NODES.saturating_sub(existing_nodes.len());
    if budget == 0 {
        return Ok(Vec::new());
    }
    let masked = mask_frame_for_ocr(window, image, existing_nodes, protected_regions)?;
    let boxes = engine.recognize(&masked)?;
    let parent = existing_nodes.first().map(|n| n.id.clone());
    Ok(boxes
        .into_iter()
        .filter(|b| {
            b.rect.inside(masked.width(), masked.height())
                && (0.0..=1.0).contains(&b.confidence)
                && !masked.masked_rects.iter().any(|&m| overlaps(b.rect, m))
        })
        .filter_map(|b| {
            let text = bounded_text(b.text.trim().to_owned()).ok()?;
            (!text.is_empty()).then_some((text, b.rect))
        })
        .take(budget)
        .enumerate()
        .map(|(index, (text, rect))| Node {
            id: format!("ocr-{index}"),
            role: "text".into(),
            name: text,
            parent: parent.clone(),
            bounds: Some(pixel_rect_to_screen_bounds(window, &masked.image, rect)),
            enabled: true,
            source: Some(OCR_TEXT_SOURCE.into()),
            ..Node::default()
        })
        .collect())
}

/// Turns a click on recognized text into a visual target: the pixels around the
/// middle of the text, at exactly the place they were seen. The usual visual
/// checks (whole frame unchanged, foreground window, input recipient) then
/// apply, instead of a click on coordinates nothing vouches for.
pub fn click_target(
    window: &Window,
    screenshot: &Screenshot,
    node: &Node,
    observation_id: &str,
) -> Result<(VisualMatch, VisualAnchor)> {
    let frame = decode_frame(screenshot)?;
    let (width, height) = frame.dimensions();
    let rect = node
        .bounds
        .and_then(|b| crate::privacy::overlap_to_pixel_rect(window, b, width, height))
        .ok_or_else(|| err("geometry_unavailable", "Recognized text has no bounds"))?;
    let side = |length: u32| length.clamp(*ANCHOR_SIDE.start(), *ANCHOR_SIDE.end());
    let (w, h) = (side(rect.width), side(rect.height));
    if w > width || h > height {
        return Err(err("outside_target", "The window image is too small"));
    }
    let middle = (rect.x + rect.width / 2, rect.y + rect.height / 2);
    let x = middle.0.saturating_sub(w / 2).min(width - w);
    let y = middle.1.saturating_sub(h / 2).min(height - h);
    let crop = image::imageops::crop_imm(&frame, x, y, w, h).to_image();
    let shot = encode_screenshot(w, h, crop.into_raw())?;
    let png = STANDARD
        .decode(&shot.base64)
        .map_err(|e| err("image_encoding", e.to_string()))?;
    let anchor = VisualAnchor {
        sha256: sha256_hex(png),
        png_base64: shot.base64,
        width: w,
        height: h,
        frame_width: width,
        frame_height: height,
        window_width: window.bounds.width,
        window_height: window.bounds.height,
        scale: window.scale,
        search: PixelRect {
            x,
            y,
            width: w,
            height: h,
        },
        click: PixelPoint {
            x: middle.0 - x,
            y: middle.1 - y,
        },
        scale_tolerance: 0.0,
        max_channel_diff: 0,
        min_similarity: 0.0,
    };
    let mut visual = resolve_visual(window, screenshot, &anchor, observation_id)?;
    // The action names the text node, and that is what was approved.
    visual.target_id = node.id.clone();
    Ok((visual, anchor))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Action, ActionKind, Effect, revalidate_visual};
    use image::{DynamicImage, ImageFormat, Rgba};
    use std::io::Cursor;

    const BLACK: Rgba<u8> = Rgba([0, 0, 0, 255]);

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
            delta_rect: None,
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
            handle: crate::NodeHandle::os_path(vec![]),
            ..Node::default()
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
                        && *frame.image().get_pixel(cx, cy) != BLACK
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
                handle: crate::NodeHandle::os_path(vec![0]),
                ..Node::default()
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
                handle: crate::NodeHandle::os_path(vec![1]),
                ..Node::default()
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
            handle: crate::NodeHandle::os_path(vec![0]),
            password: true,
            ..Node::default()
        });
        // Host-declared protected region: x=110..160, y=250..270 => pixels: x=20..120, y=100..140
        let protected = vec![Bounds {
            x: 110.0,
            y: 250.0,
            width: 50.0,
            height: 20.0,
        }];

        let masked = mask_frame_for_ocr(&window, img.clone(), &nodes, &protected).unwrap();
        // Password interior pixel is masked black.
        assert_eq!(*masked.image().get_pixel(50, 40), BLACK);
        // Protected region interior pixel is masked black.
        assert_eq!(*masked.image().get_pixel(50, 120), BLACK);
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

        let synthesized =
            run_ocr_fallback(&engine, &window, img.clone(), &nodes, &protected).unwrap();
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
            handle: crate::NodeHandle::os_path(vec![0]),
            password: true,
            ..Node::default()
        });
        let err = mask_frame_for_ocr(&window, img.clone(), &nodes, &[]).unwrap_err();
        assert_eq!(err.code, "mask_bounds_missing");
    }

    #[test]
    fn unavailable_ocr_runtime_reports_deterministic_error() {
        let window = test_window();
        let img = RgbaImage::from_pixel(400, 200, Rgba([240, 240, 240, 255]));
        let err = run_ocr_fallback(
            &UnavailableOcr,
            &window,
            img.clone(),
            &sparse_window_nodes(),
            &[],
        )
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
            scale_tolerance: 0.0,
            max_channel_diff: 0,
            min_similarity: 0.0,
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
            run_ocr_fallback(&engine, &window, img.clone(), &sparse_window_nodes(), &[]).unwrap();
        assert_eq!(ocr_nodes.len(), 1);
        assert_eq!(ocr_nodes[0].source.as_deref(), Some(OCR_TEXT_SOURCE));

        // Exact-pixel VisualAnchor resolution still succeeds on the untouched screenshot.
        let matched = resolve_visual(&window, &shot, &anchor, "obs-1").unwrap();
        assert_eq!(matched.matched.x, 300);
        assert_eq!(matched.matched.y, 120);
    }

    #[test]
    fn boxes_an_engine_got_wrong_are_left_out() {
        let img = RgbaImage::from_pixel(400, 200, Rgba([240, 240, 240, 255]));
        let good = OcrTextBox {
            text: " Balance ".into(),
            rect: PixelRect {
                x: 10,
                y: 10,
                width: 40,
                height: 12,
            },
            confidence: 0.9,
        };
        let wrong = |change: fn(&mut OcrTextBox)| {
            let mut b = good.clone();
            change(&mut b);
            b
        };
        let engine = StubOcr {
            boxes: vec![
                wrong(|b| b.rect.width = 0),
                wrong(|b| b.rect.x = 390),
                wrong(|b| b.confidence = f32::NAN),
                wrong(|b| b.confidence = 1.5),
                wrong(|b| b.text = "  ".into()),
                wrong(|b| b.text = "a".repeat(crate::MAX_TEXT_BYTES + 1)),
                good.clone(),
            ],
        };
        let found =
            run_ocr_fallback(&engine, &test_window(), img, &sparse_window_nodes(), &[]).unwrap();
        assert_eq!(found.len(), 1);
        assert_eq!(
            (found[0].id.as_str(), found[0].name.as_str()),
            ("ocr-0", "Balance")
        );
    }

    #[test]
    fn clicking_recognized_text_checks_the_pixels_again() {
        let window = test_window();
        let mut img = RgbaImage::from_pixel(400, 200, Rgba([240, 240, 240, 255]));
        for x in 100..340 {
            img.put_pixel(x, 40 + x % 9, BLACK);
        }
        let (_, shot) = encode_rgba_png(&img);
        // Wider than an anchor may be, as a whole recognized line often is.
        let node = Node {
            id: "ocr-0".into(),
            bounds: Some(Bounds {
                x: 150.0,
                y: 218.0,
                width: 120.0,
                height: 8.0,
            }),
            source: Some(OCR_TEXT_SOURCE.into()),
            ..Node::default()
        };
        let (visual, anchor) = click_target(&window, &shot, &node, "obs-1").unwrap();
        let action = Action {
            action_id: "a".into(),
            observation_id: "obs-1".into(),
            target_id: "ocr-0".into(),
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
            effect: Effect::Change,
            approval_id: None,
            recovery_scope: None,
            sensitive: false,
        };
        // The middle of the text, in desktop coordinates.
        let at = revalidate_visual(&window, &shot, &[], &anchor, &visual, &action).unwrap();
        assert_eq!(at, (210.0, 222.0));
        // The dialog is now another one, though accessibility sees nothing.
        img.put_pixel(200, 150, BLACK);
        let (_, changed) = encode_rgba_png(&img);
        assert_eq!(
            revalidate_visual(&window, &changed, &[], &anchor, &visual, &action)
                .unwrap_err()
                .code,
            "visual_state_changed"
        );
    }
}
