//! Windows Graphics Capture (WGC) with D3D11 staging readback, row-pitch
//! unpacking (`Bgra::from_rows`), empty-frame skip (`has_pixels`), and resize
//! detection (`cut_off`).
//!
//! Portable pixel unpacking, empty-frame detection, resize detection, and PNG
//! encoding compile on all host OSes so unit tests verify them everywhere.

use base64::{Engine, engine::general_purpose::STANDARD};
use desktop_core::{MAX_IMAGE_PIXELS, Result, Screenshot, err};
use image::{DynamicImage, ImageFormat, RgbaImage};
use std::io::Cursor;

/// Packed BGRA8 frame read back from a D3D11 staging texture.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Bgra {
    pub width: u32,
    pub height: u32,
    pub bytes: Vec<u8>,
}

impl Bgra {
    /// Unpacks a D3D11 mapped staging texture into tightly packed BGRA8 rows,
    /// stripping per-row `row_pitch` padding and validating bounds.
    pub fn from_rows(width: u32, height: u32, row_pitch: usize, data: &[u8]) -> Result<Self> {
        if width == 0 || height == 0 {
            return Err(err("image_limit", "WGC frame dimensions must be non-zero"));
        }
        let pixels = (width as usize)
            .checked_mul(height as usize)
            .ok_or_else(|| err("image_limit", "WGC frame dimensions overflow"))?;
        if pixels > MAX_IMAGE_PIXELS {
            return Err(err(
                "image_limit",
                "WGC frame exceeds maximum allowed pixel count",
            ));
        }
        let row_bytes = (width as usize)
            .checked_mul(4)
            .ok_or_else(|| err("image_limit", "WGC row byte length overflow"))?;
        if row_pitch < row_bytes {
            return Err(err(
                "capture_incomplete",
                format!("D3D11 row pitch ({row_pitch}) is smaller than row width ({row_bytes})"),
            ));
        }
        let required = if height == 1 {
            row_bytes
        } else {
            row_pitch
                .checked_mul((height - 1) as usize)
                .and_then(|n| n.checked_add(row_bytes))
                .ok_or_else(|| err("capture_incomplete", "D3D11 staging buffer size overflow"))?
        };
        if data.len() < required {
            return Err(err(
                "capture_incomplete",
                format!(
                    "D3D11 staging buffer ({}) is smaller than required bytes ({required})",
                    data.len()
                ),
            ));
        }
        let mut bytes = Vec::with_capacity(row_bytes * (height as usize));
        for y in 0..(height as usize) {
            let start = y * row_pitch;
            bytes.extend_from_slice(&data[start..start + row_bytes]);
        }
        Ok(Self {
            width,
            height,
            bytes,
        })
    }

    /// Returns `true` if the frame contains at least one non-zero pixel byte.
    /// WGC frequently delivers an initial all-zero frame before the first DWM
    /// composition tick; callers skip empty frames until `has_pixels()` is true.
    pub fn has_pixels(&self) -> bool {
        self.bytes.iter().any(|&b| b != 0)
    }

    /// Returns `true` if the captured frame dimensions no longer match the
    /// expected window dimensions (indicating a resize that cut off or padded
    /// the frame pool surface).
    pub fn cut_off(&self, expected_width: u32, expected_height: u32) -> bool {
        self.width != expected_width || self.height != expected_height
    }

    /// Converts packed BGRA8 to RGBA8 PNG encoded as a [`Screenshot`].
    pub fn to_png_screenshot(&self) -> Result<Screenshot> {
        let mut rgba = self.bytes.clone();
        for px in rgba.as_chunks_mut::<4>().0 {
            px.swap(0, 2);
            px[3] = 255;
        }
        let image = RgbaImage::from_raw(self.width, self.height, rgba)
            .ok_or_else(|| err("image_encoding", "Invalid WGC pixel buffer"))?;
        let mut encoded = Cursor::new(Vec::new());
        DynamicImage::ImageRgba8(image)
            .write_to(&mut encoded, ImageFormat::Png)
            .map_err(|e| err("image_encoding", e.to_string()))?;
        if encoded.get_ref().len() > 12 * 1024 * 1024 {
            return Err(err("image_limit", "Encoded screenshot exceeds limit"));
        }
        Ok(Screenshot {
            mime_type: "image/png".into(),
            base64: STANDARD.encode(encoded.into_inner()),
            width: self.width,
            height: self.height,
        })
    }
}

#[cfg(target_os = "windows")]
mod win {
    use super::*;
    use std::time::{Duration, Instant};
    use windows::{
        Graphics::{
            Capture::{Direct3D11CaptureFramePool, GraphicsCaptureItem, GraphicsCaptureSession},
            DirectX::{Direct3D11::IDirect3DDevice, DirectXPixelFormat},
        },
        Win32::{
            Foundation::HWND,
            Graphics::{
                Direct3D::{D3D_DRIVER_TYPE_HARDWARE, D3D_DRIVER_TYPE_WARP},
                Direct3D11::{
                    D3D11_CPU_ACCESS_READ, D3D11_CREATE_DEVICE_BGRA_SUPPORT, D3D11_MAP_READ,
                    D3D11_MAPPED_SUBRESOURCE, D3D11_SDK_VERSION, D3D11_TEXTURE2D_DESC,
                    D3D11_USAGE_STAGING, D3D11CreateDevice, ID3D11Device, ID3D11DeviceContext,
                    ID3D11Texture2D,
                },
                Dxgi::IDXGIDevice,
            },
            System::WinRT::{
                Direct3D11::{CreateDirect3D11DeviceFromDXGIDevice, IDirect3DDxgiInterfaceAccess},
                Graphics::Capture::IGraphicsCaptureItemInterop,
                RO_INIT_MULTITHREADED, RoInitialize,
            },
        },
        core::Interface,
    };

    fn wgc_err(e: windows::core::Error) -> desktop_core::DesktopError {
        err("capture_failed", e.to_string())
    }

    /// Probes whether Windows Graphics Capture is supported on this host.
    pub fn wgc_available() -> bool {
        let _ = unsafe { RoInitialize(RO_INIT_MULTITHREADED) };
        GraphicsCaptureSession::IsSupported().unwrap_or(false)
    }

    fn create_d3d11_device() -> Result<(ID3D11Device, ID3D11DeviceContext, IDirect3DDevice)> {
        let mut device: Option<ID3D11Device> = None;
        let mut context: Option<ID3D11DeviceContext> = None;
        let hr = unsafe {
            D3D11CreateDevice(
                None,
                D3D_DRIVER_TYPE_HARDWARE,
                windows::Win32::Foundation::HMODULE::default(),
                D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                None,
                D3D11_SDK_VERSION,
                Some(&mut device),
                None,
                Some(&mut context),
            )
        };
        if hr.is_err() {
            // Fall back to WARP software rasterizer (e.g. headless/VM ARM64 guests).
            unsafe {
                D3D11CreateDevice(
                    None,
                    D3D_DRIVER_TYPE_WARP,
                    windows::Win32::Foundation::HMODULE::default(),
                    D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                    None,
                    D3D11_SDK_VERSION,
                    Some(&mut device),
                    None,
                    Some(&mut context),
                )
                .map_err(wgc_err)?;
            }
        }
        let device =
            device.ok_or_else(|| err("capture_failed", "D3D11 device creation returned null"))?;
        let context =
            context.ok_or_else(|| err("capture_failed", "D3D11 context creation returned null"))?;
        let dxgi: IDXGIDevice = device.cast().map_err(wgc_err)?;
        let inspectable =
            unsafe { CreateDirect3D11DeviceFromDXGIDevice(&dxgi) }.map_err(wgc_err)?;
        let winrt_device: IDirect3DDevice = inspectable.cast().map_err(wgc_err)?;
        Ok((device, context, winrt_device))
    }

    /// Captures a single non-empty frame of `handle` via Windows Graphics Capture
    /// and D3D11 staging texture readback, skipping empty frames and handling
    /// resize (`cut_off`) by recreating the frame pool once.
    pub fn capture_window_wgc(
        handle: HWND,
        expected_width: u32,
        expected_height: u32,
    ) -> Result<Screenshot> {
        let _ = unsafe { RoInitialize(RO_INIT_MULTITHREADED) };
        if !GraphicsCaptureSession::IsSupported().unwrap_or(false) {
            return Err(err(
                "capture_unavailable",
                "Windows Graphics Capture is not supported in this session",
            ));
        }
        let (d3d_device, d3d_context, winrt_device) = create_d3d11_device()?;
        let interop = windows::core::factory::<GraphicsCaptureItem, IGraphicsCaptureItemInterop>()
            .map_err(wgc_err)?;
        let item: GraphicsCaptureItem =
            unsafe { interop.CreateForWindow(handle) }.map_err(wgc_err)?;
        let mut size = item.Size().map_err(wgc_err)?;
        if size.Width <= 0 || size.Height <= 0 {
            return Err(err(
                "image_limit",
                "WGC item reported non-positive dimensions",
            ));
        }

        let pool = Direct3D11CaptureFramePool::CreateFreeThreaded(
            &winrt_device,
            DirectXPixelFormat::B8G8R8A8UIntNormalized,
            2,
            size,
        )
        .map_err(wgc_err)?;
        let session = pool.CreateCaptureSession(&item).map_err(wgc_err)?;
        let _ = session.SetIsBorderRequired(false);
        let _ = session.SetIsCursorCaptureEnabled(false);
        session.StartCapture().map_err(wgc_err)?;

        let deadline = Instant::now() + Duration::from_secs(3);
        let mut resized = false;
        let result = loop {
            if Instant::now() >= deadline {
                break Err(err(
                    "capture_timeout",
                    "Timed out waiting for a non-empty WGC frame",
                ));
            }
            let Ok(frame) = pool.TryGetNextFrame() else {
                std::thread::sleep(Duration::from_millis(10));
                continue;
            };
            let content_size = frame.ContentSize().map_err(wgc_err)?;
            let frame_w = u32::try_from(content_size.Width).unwrap_or(0);
            let frame_h = u32::try_from(content_size.Height).unwrap_or(0);
            if frame_w == 0 || frame_h == 0 {
                let _ = frame.Close();
                continue;
            }
            if content_size.Width != size.Width || content_size.Height != size.Height {
                size = content_size;
                let _ = pool.Recreate(
                    &winrt_device,
                    DirectXPixelFormat::B8G8R8A8UIntNormalized,
                    2,
                    size,
                );
                let _ = frame.Close();
                resized = true;
                continue;
            }
            let surface = frame.Surface().map_err(wgc_err)?;
            let access: IDirect3DDxgiInterfaceAccess = surface.cast().map_err(wgc_err)?;
            let texture: ID3D11Texture2D = unsafe { access.GetInterface() }.map_err(wgc_err)?;

            let mut desc = D3D11_TEXTURE2D_DESC::default();
            unsafe { texture.GetDesc(&mut desc) };
            let staging_desc = D3D11_TEXTURE2D_DESC {
                Width: desc.Width,
                Height: desc.Height,
                MipLevels: 1,
                ArraySize: 1,
                Format: desc.Format,
                SampleDesc: desc.SampleDesc,
                Usage: D3D11_USAGE_STAGING,
                BindFlags: 0,
                CPUAccessFlags: D3D11_CPU_ACCESS_READ.0 as u32,
                MiscFlags: 0,
            };
            let mut staging: Option<ID3D11Texture2D> = None;
            unsafe {
                d3d_device
                    .CreateTexture2D(&staging_desc, None, Some(&mut staging))
                    .map_err(wgc_err)?;
            }
            let staging = staging.ok_or_else(|| {
                err(
                    "capture_failed",
                    "D3D11 staging texture creation returned null",
                )
            })?;
            unsafe {
                d3d_context.CopyResource(&staging, &texture);
            }
            let mut mapped = D3D11_MAPPED_SUBRESOURCE::default();
            unsafe {
                d3d_context
                    .Map(&staging, 0, D3D11_MAP_READ, 0, Some(&mut mapped))
                    .map_err(wgc_err)?;
            }
            let row_pitch = mapped.RowPitch as usize;
            let total_bytes = row_pitch.saturating_mul(desc.Height as usize);
            let bgra = if mapped.pData.is_null() {
                Err(err(
                    "capture_failed",
                    "D3D11 mapped staging pointer was null",
                ))
            } else {
                // SAFETY: `mapped.pData` is valid for `row_pitch * desc.Height` bytes until `Unmap`.
                let slice =
                    unsafe { std::slice::from_raw_parts(mapped.pData.cast::<u8>(), total_bytes) };
                Bgra::from_rows(
                    frame_w.min(desc.Width),
                    frame_h.min(desc.Height),
                    row_pitch,
                    slice,
                )
            };
            unsafe {
                d3d_context.Unmap(&staging, 0);
            }
            let _ = frame.Close();

            let bgra = bgra?;
            if !bgra.has_pixels() {
                continue;
            }
            if !resized
                && expected_width > 0
                && expected_height > 0
                && bgra.cut_off(expected_width, expected_height)
            {
                resized = true;
                let _ = pool.Recreate(
                    &winrt_device,
                    DirectXPixelFormat::B8G8R8A8UIntNormalized,
                    2,
                    size,
                );
                continue;
            }
            break bgra.to_png_screenshot();
        };

        let _ = session.Close();
        let _ = pool.Close();
        result
    }
}

#[cfg(target_os = "windows")]
pub use win::{capture_window_wgc, wgc_available};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bgra_from_rows_strips_d3d11_row_pitch_padding() {
        // 2x2 image, row_pitch = 16 bytes (8 bytes pixel data + 8 bytes padding).
        let mut staging = vec![0xFFu8; 32];
        // Row 0: [B=10, G=20, R=30, A=255], [B=40, G=50, R=60, A=255]
        staging[0..8].copy_from_slice(&[10, 20, 30, 255, 40, 50, 60, 255]);
        // Row 1 at offset 16: [B=70, G=80, R=90, A=255], [B=1, G=2, R=3, A=255]
        staging[16..24].copy_from_slice(&[70, 80, 90, 255, 1, 2, 3, 255]);

        let frame = Bgra::from_rows(2, 2, 16, &staging).expect("row-pitch unpack");
        assert_eq!(frame.width, 2);
        assert_eq!(frame.height, 2);
        assert_eq!(
            frame.bytes,
            vec![
                10, 20, 30, 255, 40, 50, 60, 255, 70, 80, 90, 255, 1, 2, 3, 255
            ]
        );
        assert!(frame.has_pixels());
        assert!(!frame.cut_off(2, 2));
        assert!(frame.cut_off(3, 2));
        let shot = frame.to_png_screenshot().expect("PNG encode");
        assert_eq!(shot.width, 2);
        assert_eq!(shot.height, 2);
    }

    #[test]
    fn bgra_detects_empty_frame_and_rejects_invalid_row_pitch() {
        let empty = Bgra::from_rows(2, 2, 8, &[0u8; 16]).expect("empty frame unpack");
        assert!(!empty.has_pixels());

        // Row pitch smaller than width * 4.
        assert_eq!(
            Bgra::from_rows(4, 2, 12, &[0u8; 32]).unwrap_err().code,
            "capture_incomplete"
        );
        // Truncated staging buffer.
        assert_eq!(
            Bgra::from_rows(2, 2, 16, &[0u8; 20]).unwrap_err().code,
            "capture_incomplete"
        );
        // Zero dimension.
        assert_eq!(
            Bgra::from_rows(0, 2, 16, &[0u8; 32]).unwrap_err().code,
            "image_limit"
        );
    }
}
