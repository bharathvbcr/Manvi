//! Windows Graphics Capture (WGC) with D3D11 staging readback. The portable
//! parts (row-pitch unpacking, empty-frame and resize detection, PNG encoding)
//! are `desktop_core::BgraFrame`, where every host tests them.
use desktop_core::{BgraFrame, Result, err};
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
pub(crate) fn wgc_available() -> bool {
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
    let inspectable = unsafe { CreateDirect3D11DeviceFromDXGIDevice(&dxgi) }.map_err(wgc_err)?;
    let winrt_device: IDirect3DDevice = inspectable.cast().map_err(wgc_err)?;
    Ok((device, context, winrt_device))
}

/// Captures a single non-empty frame of `handle` via Windows Graphics Capture
/// and D3D11 staging texture readback, skipping empty frames and handling
/// resize (`cut_off`) by recreating the frame pool once.
pub(crate) fn capture_window_wgc(
    handle: HWND,
    expected_width: u32,
    expected_height: u32,
) -> Result<BgraFrame> {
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
    let item: GraphicsCaptureItem = unsafe { interop.CreateForWindow(handle) }.map_err(wgc_err)?;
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
            BgraFrame::from_rows(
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
        // The expected size is the window's; a frame of another size shows a
        // resize in progress and cannot be matched to the accessibility tree.
        if bgra.cut_off(expected_width, expected_height) {
            if resized {
                break Err(err(
                    "capture_incomplete",
                    format!(
                        "WGC frame is {}x{} but the window is {expected_width}x{expected_height}",
                        bgra.width, bgra.height
                    ),
                ));
            }
            resized = true;
            let _ = pool.Recreate(
                &winrt_device,
                DirectXPixelFormat::B8G8R8A8UIntNormalized,
                2,
                size,
            );
            continue;
        }
        break Ok(bgra);
    };

    let _ = session.Close();
    let _ = pool.Close();
    result
}
