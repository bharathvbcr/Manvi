//! PipeWire frame slot, bounds-checked `MemFd` readback without `MAP_BUFFERS`,
//! and linear/tiled DMA-BUF fallback negotiation.
//!
//! Portable validation and pixel conversion compile on all host OSes so unit
//! tests verify `MemFd` bounds safety and DMA-BUF negotiation everywhere.

use base64::{Engine, engine::general_purpose::STANDARD};
use desktop_core::{MAX_IMAGE_PIXELS, Result, Screenshot, err};
use image::{DynamicImage, ImageFormat, RgbaImage};
use std::io::Cursor;

/// DRM fourcc linear modifier (`DRM_FORMAT_MOD_LINEAR`).
pub const DRM_FORMAT_MOD_LINEAR: u64 = 0;
/// DRM fourcc invalid modifier (`DRM_FORMAT_MOD_INVALID`).
pub const DRM_FORMAT_MOD_INVALID: u64 = 0x00ff_ffff_ffff_ffff;

/// Pixel layout of a PipeWire video frame.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PixelFormat {
    Bgra,
    Bgrx,
    Rgba,
    Rgbx,
}

/// Validated byte layout for reading a PipeWire `MemFd` buffer with `pread`
/// (without `PW_STREAM_FLAG_MAP_BUFFERS`).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct MemFdLayout {
    pub offset: u64,
    pub stride: usize,
    pub width: u32,
    pub height: u32,
    pub required_bytes: usize,
}

/// Validates PipeWire `MemFd` chunk offset, size, stride, and dimensions before
/// invoking `pread`. Prevents integer overflow, negative/under-sized strides,
/// and out-of-bounds reads without mapping buffers into the process address space.
pub fn validate_memfd_bounds(
    offset: u32,
    size: u32,
    stride: i32,
    width: u32,
    height: u32,
    max_pixels: usize,
) -> Result<MemFdLayout> {
    if width == 0 || height == 0 {
        return Err(err(
            "pipewire_bounds",
            "PipeWire frame dimensions must be non-zero",
        ));
    }
    let pixels = (width as usize)
        .checked_mul(height as usize)
        .ok_or_else(|| err("image_limit", "PipeWire frame dimensions overflow"))?;
    if pixels > max_pixels {
        return Err(err(
            "image_limit",
            "PipeWire frame exceeds maximum allowed pixel count",
        ));
    }
    if stride <= 0 {
        return Err(err(
            "pipewire_bounds",
            "PipeWire frame stride must be positive",
        ));
    }
    let stride_usize = stride as usize;
    let row_bytes = (width as usize)
        .checked_mul(4)
        .ok_or_else(|| err("pipewire_bounds", "PipeWire row byte length overflow"))?;
    if stride_usize < row_bytes {
        return Err(err(
            "pipewire_bounds",
            format!("PipeWire stride ({stride_usize}) is smaller than row width ({row_bytes})"),
        ));
    }
    let required_bytes = stride_usize
        .checked_mul(height as usize)
        .ok_or_else(|| err("pipewire_bounds", "PipeWire buffer byte size overflow"))?;
    if (size as usize) < required_bytes {
        return Err(err(
            "pipewire_bounds",
            format!(
                "PipeWire MemFd chunk size ({size}) is smaller than required bytes ({required_bytes})"
            ),
        ));
    }
    let offset_u64 = u64::from(offset);
    offset_u64
        .checked_add(required_bytes as u64)
        .ok_or_else(|| err("pipewire_bounds", "PipeWire MemFd offset + size overflow"))?;

    Ok(MemFdLayout {
        offset: offset_u64,
        stride: stride_usize,
        width,
        height,
        required_bytes,
    })
}

/// Strategy negotiated for PipeWire DMA-BUF buffers.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DmaBufStrategy {
    /// Direct linear DMA-BUF readback (`DRM_FORMAT_MOD_LINEAR`).
    LinearDmaBuf,
    /// Tiled DMA-BUF fallback (requires EGL/GBM detiling or compositor copy).
    TiledDmaBuf { modifier: u64 },
    /// Fall back to `MemFd` `pread` without `MAP_BUFFERS`.
    MemFdPread,
}

/// Selects the safest supported readback path given the compositor's advertised
/// DRM format modifiers. Prefers linear DMA-BUF when advertised, falls back to
/// tiled DMA-BUF when only tiled modifiers exist, and falls back to `MemFd`
/// `pread` when no valid DMA-BUF modifier is available.
pub fn negotiate_dmabuf_readback(modifiers: &[u64]) -> DmaBufStrategy {
    if modifiers.contains(&DRM_FORMAT_MOD_LINEAR) {
        return DmaBufStrategy::LinearDmaBuf;
    }
    if let Some(&tiled) = modifiers
        .iter()
        .find(|&&m| m != DRM_FORMAT_MOD_INVALID && m != DRM_FORMAT_MOD_LINEAR)
    {
        return DmaBufStrategy::TiledDmaBuf { modifier: tiled };
    }
    DmaBufStrategy::MemFdPread
}

/// Single-frame slot holding the latest decoded RGBA frame from PipeWire.
#[derive(Debug, Clone, Default)]
pub struct FrameSlot {
    pub width: u32,
    pub height: u32,
    pub strategy: Option<DmaBufStrategy>,
    pub rgba: Vec<u8>,
}

impl FrameSlot {
    pub fn new() -> Self {
        Self::default()
    }

    /// Updates the slot from a strided raw buffer (e.g. `pread` from `MemFd` or
    /// detiled DMA-BUF rows) and converts BGRA/BGRx/RGBA/RGBx to packed RGBA8.
    pub fn update_from_rows(
        &mut self,
        width: u32,
        height: u32,
        stride: usize,
        format: PixelFormat,
        strategy: DmaBufStrategy,
        raw: &[u8],
    ) -> Result<()> {
        let layout = validate_memfd_bounds(
            0,
            u32::try_from(raw.len())
                .map_err(|_| err("pipewire_bounds", "PipeWire buffer exceeds u32 length"))?,
            i32::try_from(stride)
                .map_err(|_| err("pipewire_bounds", "PipeWire stride exceeds i32 range"))?,
            width,
            height,
            MAX_IMAGE_PIXELS,
        )?;
        let row_bytes = (layout.width as usize) * 4;
        let mut rgba = Vec::with_capacity(row_bytes * (layout.height as usize));
        for y in 0..(layout.height as usize) {
            let start = y * layout.stride;
            let row = &raw[start..start + row_bytes];
            for px in row.as_chunks::<4>().0 {
                match format {
                    PixelFormat::Bgra | PixelFormat::Bgrx => {
                        rgba.extend_from_slice(&[px[2], px[1], px[0], 255]);
                    }
                    PixelFormat::Rgba | PixelFormat::Rgbx => {
                        rgba.extend_from_slice(&[px[0], px[1], px[2], 255]);
                    }
                }
            }
        }
        self.width = layout.width;
        self.height = layout.height;
        self.strategy = Some(strategy);
        self.rgba = rgba;
        Ok(())
    }

    pub fn to_screenshot(&self) -> Result<Screenshot> {
        if self.width == 0 || self.height == 0 || self.rgba.is_empty() {
            return Err(err("capture_failed", "PipeWire frame slot is empty"));
        }
        let image = RgbaImage::from_raw(self.width, self.height, self.rgba.clone())
            .ok_or_else(|| err("image_encoding", "Invalid PipeWire pixel buffer"))?;
        let mut encoded = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(image)
            .write_to(&mut encoded, ImageFormat::Png)
            .map_err(|e| err("image_encoding", e.to_string()))?;
        if encoded.get_ref().len() > 12 * 1024 * 1024 {
            return Err(err("image_limit", "Encoded screenshot exceeds byte limit"));
        }
        Ok(Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(encoded.into_inner()),
            width: self.width,
            height: self.height,
        })
    }
}

#[cfg(target_os = "linux")]
mod linux {
    use super::*;
    use std::os::fd::RawFd;
    use std::path::PathBuf;

    /// Reads a PipeWire `MemFd` buffer using bounds-checked `libc::pread` without
    /// mapping the buffer (`MAP_BUFFERS` is never used).
    pub fn read_memfd_frame(fd: RawFd, layout: &MemFdLayout) -> Result<Vec<u8>> {
        if fd < 0 {
            return Err(err("pipewire_bounds", "Invalid PipeWire MemFd descriptor"));
        }
        let mut buf = vec![0u8; layout.required_bytes];
        let mut read_total = 0usize;
        while read_total < layout.required_bytes {
            let remaining = layout.required_bytes - read_total;
            let file_offset = layout
                .offset
                .checked_add(read_total as u64)
                .ok_or_else(|| err("pipewire_bounds", "PipeWire pread offset overflow"))?;
            let off_t = libc::off_t::try_from(file_offset)
                .map_err(|_| err("pipewire_bounds", "PipeWire pread offset exceeds off_t"))?;
            // SAFETY: `buf` is uniquely owned and `read_total + remaining == buf.len()`.
            let n =
                unsafe { libc::pread(fd, buf[read_total..].as_mut_ptr().cast(), remaining, off_t) };
            if n < 0 {
                let io_err = std::io::Error::last_os_error();
                if io_err.kind() == std::io::ErrorKind::Interrupted {
                    continue;
                }
                return Err(err(
                    "pipewire_read",
                    format!("PipeWire MemFd pread failed: {io_err}"),
                ));
            }
            if n == 0 {
                return Err(err(
                    "capture_incomplete",
                    "PipeWire MemFd reached EOF before reading full frame",
                ));
            }
            read_total += n as usize;
        }
        Ok(buf)
    }

    /// Checks whether a PipeWire daemon socket is reachable in the current user session.
    pub fn pipewire_available() -> bool {
        let socket_name = std::env::var("PIPEWIRE_REMOTE").unwrap_or_else(|_| "pipewire-0".into());
        if let Ok(runtime_dir) = std::env::var("XDG_RUNTIME_DIR") {
            let path = PathBuf::from(runtime_dir).join(&socket_name);
            if path.exists() {
                return true;
            }
        }
        PathBuf::from(&socket_name).exists()
    }
}

#[cfg(target_os = "linux")]
pub use linux::{pipewire_available, read_memfd_frame};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validate_memfd_bounds_accepts_valid_strided_layout() {
        let layout = validate_memfd_bounds(64, 4 * 16, 16, 3, 4, MAX_IMAGE_PIXELS)
            .expect("valid strided MemFd layout");
        assert_eq!(layout.offset, 64);
        assert_eq!(layout.stride, 16);
        assert_eq!(layout.required_bytes, 64);
    }

    #[test]
    fn validate_memfd_bounds_rejects_invalid_stride_size_and_dimensions() {
        assert_eq!(
            validate_memfd_bounds(0, 100, 16, 0, 4, MAX_IMAGE_PIXELS)
                .unwrap_err()
                .code,
            "pipewire_bounds"
        );
        assert_eq!(
            validate_memfd_bounds(0, 100, -16, 4, 4, MAX_IMAGE_PIXELS)
                .unwrap_err()
                .code,
            "pipewire_bounds"
        );
        // Stride smaller than width * 4 (4 * 4 = 16 > 12).
        assert_eq!(
            validate_memfd_bounds(0, 100, 12, 4, 4, MAX_IMAGE_PIXELS)
                .unwrap_err()
                .code,
            "pipewire_bounds"
        );
        // Chunk size smaller than stride * height (16 * 4 = 64 > 63).
        assert_eq!(
            validate_memfd_bounds(0, 63, 16, 4, 4, MAX_IMAGE_PIXELS)
                .unwrap_err()
                .code,
            "pipewire_bounds"
        );
        // Exceeds MAX_IMAGE_PIXELS.
        assert_eq!(
            validate_memfd_bounds(0, u32::MAX, 40_000, 10_000, 1_000, MAX_IMAGE_PIXELS)
                .unwrap_err()
                .code,
            "image_limit"
        );
    }

    #[test]
    fn negotiate_dmabuf_prefers_linear_then_tiled_then_memfd() {
        assert_eq!(
            negotiate_dmabuf_readback(&[0x0100_0000_0000_0001, DRM_FORMAT_MOD_LINEAR]),
            DmaBufStrategy::LinearDmaBuf
        );
        assert_eq!(
            negotiate_dmabuf_readback(&[DRM_FORMAT_MOD_INVALID, 0x0100_0000_0000_0001]),
            DmaBufStrategy::TiledDmaBuf {
                modifier: 0x0100_0000_0000_0001
            }
        );
        assert_eq!(
            negotiate_dmabuf_readback(&[DRM_FORMAT_MOD_INVALID]),
            DmaBufStrategy::MemFdPread
        );
        assert_eq!(negotiate_dmabuf_readback(&[]), DmaBufStrategy::MemFdPread);
    }

    #[test]
    fn frame_slot_converts_strided_bgra_to_png() {
        // 2x2 image with stride 12 (4 bytes padding per row), BGRA pixel [10, 20, 30, 0].
        let mut raw = vec![0u8; 24];
        for row in 0..2 {
            let base = row * 12;
            raw[base..base + 4].copy_from_slice(&[10, 20, 30, 0]);
            raw[base + 4..base + 8].copy_from_slice(&[40, 50, 60, 0]);
        }
        let mut slot = FrameSlot::new();
        slot.update_from_rows(
            2,
            2,
            12,
            PixelFormat::Bgra,
            DmaBufStrategy::MemFdPread,
            &raw,
        )
        .expect("strided BGRA update");
        assert_eq!(&slot.rgba[0..4], &[30, 20, 10, 255]);
        assert_eq!(&slot.rgba[4..8], &[60, 50, 40, 255]);
        let shot = slot.to_screenshot().expect("PNG encode");
        assert_eq!(shot.width, 2);
        assert_eq!(shot.height, 2);
        assert_eq!(shot.mime_type, "image/png");
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn read_memfd_frame_reads_exact_slice_via_pread() {
        use std::io::Write;
        use std::os::fd::AsRawFd;
        let mut file = std::fs::File::options()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(std::env::temp_dir().join(format!("manvi_pw_test_{}.bin", std::process::id())))
            .expect("temp file");
        let mut data = vec![0xAAu8; 16]; // 16-byte offset prefix
        data.extend_from_slice(&[1, 2, 3, 4, 5, 6, 7, 8]); // 2x1 BGRA
        file.write_all(&data).expect("write");
        let layout = validate_memfd_bounds(16, 8, 8, 2, 1, MAX_IMAGE_PIXELS).unwrap();
        let read = read_memfd_frame(file.as_raw_fd(), &layout).expect("pread");
        assert_eq!(read, &[1, 2, 3, 4, 5, 6, 7, 8]);
        let _ = std::fs::remove_file(
            std::env::temp_dir().join(format!("manvi_pw_test_{}.bin", std::process::id())),
        );
    }
}
