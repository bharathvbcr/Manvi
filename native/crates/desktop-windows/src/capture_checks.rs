//! Portable window occlusion and non-blank pixel verification for Windows
//! `PrintWindow` captures. Kept platform-independent so unit tests execute on
//! every host OS.
use desktop_core::{Bounds, Result, err};

/// Returns true when two valid screen-space rectangles have a positive-area
/// intersection. Touching edges do not count as overlap.
pub(crate) fn rects_overlap(a: Bounds, b: Bounds) -> bool {
    a.valid()
        && b.valid()
        && a.x < b.x + b.width
        && b.x < a.x + a.width
        && a.y < b.y + b.height
        && b.y < a.y + a.height
}

/// Verifies that no visible window stacked above `target` overlaps its screen
/// rectangle.
pub(crate) fn verify_unobscured(target: Bounds, above_windows: &[Bounds]) -> Result<()> {
    if !target.valid() {
        return Err(err("geometry_invalid", "Target window bounds are invalid"));
    }
    if above_windows.iter().any(|&b| rects_overlap(target, b)) {
        return Err(err(
            "window_occluded",
            "Windows cannot prove an unobscured capture while another visible window overlaps the target",
        ));
    }
    Ok(())
}

/// Verifies that an RGBA pixel buffer is non-empty and not a uniform blank
/// frame (such as an all-black or all-white `PrintWindow` fallback from an
/// unrendered or hardware-only surface).
pub(crate) fn verify_non_blank_rgba(rgba: &[u8]) -> Result<()> {
    if rgba.len() < 4 || !rgba.len().is_multiple_of(4) {
        return Err(err(
            "capture_blank",
            "PrintWindow capture returned an empty or malformed pixel buffer",
        ));
    }
    let first = &rgba[..3];
    let has_variance = rgba
        .as_chunks::<4>()
        .0
        .iter()
        .skip(1)
        .any(|px| &px[..3] != first);
    if !has_variance {
        return Err(err(
            "capture_blank",
            "PrintWindow capture produced a uniform blank frame with no pixel variance",
        ));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::{rects_overlap, verify_non_blank_rgba, verify_unobscured};
    use desktop_core::{Bounds, Delivery};

    fn rect(x: f64, y: f64, width: f64, height: f64) -> Bounds {
        Bounds {
            x,
            y,
            width,
            height,
        }
    }

    #[test]
    fn unobscured_accepts_disjoint_and_edge_touching_windows_including_negative_origins() {
        let target = rect(-1920.0, 100.0, 800.0, 600.0);
        let above = [
            // Touching right edge
            rect(-1120.0, 100.0, 400.0, 600.0),
            // Touching bottom edge
            rect(-1920.0, 700.0, 800.0, 200.0),
            // Disjoint on primary monitor
            rect(0.0, 0.0, 1280.0, 720.0),
            // Degenerate zero-area window ignored
            rect(-1500.0, 200.0, 0.0, 100.0),
        ];
        verify_unobscured(target, &above).unwrap();
    }

    #[test]
    fn unobscured_rejects_partial_and_full_overlap_with_not_sent_delivery() {
        let target = rect(100.0, 100.0, 800.0, 600.0);
        let partial = [rect(850.0, 650.0, 200.0, 200.0)];
        let err = verify_unobscured(target, &partial).unwrap_err();
        assert_eq!(err.code, "window_occluded");
        assert_eq!(err.delivery, Delivery::NotSent);

        let full = [rect(0.0, 0.0, 1920.0, 1080.0)];
        assert_eq!(
            verify_unobscured(target, &full).unwrap_err().code,
            "window_occluded"
        );
        assert!(rects_overlap(
            rect(-500.0, -300.0, 400.0, 300.0),
            rect(-200.0, -100.0, 300.0, 300.0)
        ));
    }

    #[test]
    fn unobscured_rejects_invalid_target_bounds() {
        let err = verify_unobscured(rect(0.0, 0.0, 0.0, 100.0), &[]).unwrap_err();
        assert_eq!(err.code, "geometry_invalid");
        assert_eq!(err.delivery, Delivery::NotSent);
    }

    #[test]
    fn non_blank_check_rejects_empty_all_black_all_white_and_solid_frames() {
        for frame in [
            vec![],
            vec![0, 0, 0],
            vec![0, 0, 0, 255],
            [0u8, 0, 0, 255].repeat(64),
            [255u8, 255, 255, 255].repeat(64),
            [42u8, 84, 126, 255].repeat(64),
        ] {
            let err = verify_non_blank_rgba(&frame).unwrap_err();
            assert_eq!(err.code, "capture_blank");
            assert_eq!(err.delivery, Delivery::NotSent);
        }
    }

    #[test]
    fn non_blank_check_accepts_frames_with_rgb_variance() {
        let mut pixels = [24u8, 24, 24, 255].repeat(64);
        // One rendered widget pixel differs in RGB.
        pixels[40] = 240;
        pixels[41] = 240;
        pixels[42] = 240;
        verify_non_blank_rgba(&pixels).unwrap();
    }
}
