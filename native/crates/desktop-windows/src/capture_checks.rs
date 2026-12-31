//! Portable non-blank pixel verification for Windows
//! `PrintWindow` captures. Kept platform-independent so unit tests execute on
//! every host OS.
use desktop_core::{Result, err};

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
    use super::verify_non_blank_rgba;
    use desktop_core::Delivery;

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
