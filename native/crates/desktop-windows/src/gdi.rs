//! PrintWindow capture, used where Windows Graphics Capture is not supported.
use desktop_core::{BgraFrame, MAX_IMAGE_PIXELS, Result, err};
use std::mem::size_of;
use windows::Win32::{
    Foundation::HWND,
    Graphics::Gdi::{
        BI_RGB, BITMAPINFO, BITMAPINFOHEADER, CreateCompatibleBitmap, CreateCompatibleDC,
        DIB_RGB_COLORS, DeleteDC, DeleteObject, GetDC, GetDIBits, HBITMAP, HDC, HGDIOBJ, ReleaseDC,
        SelectObject,
    },
    Storage::Xps::{PRINT_WINDOW_FLAGS, PrintWindow},
};

struct Bitmap {
    window: HWND,
    dc: HDC,
    memory: HDC,
    bitmap: HBITMAP,
    previous: HGDIOBJ,
}
impl Drop for Bitmap {
    fn drop(&mut self) {
        unsafe {
            SelectObject(self.memory, self.previous);
            let _released_bitmap = DeleteObject(self.bitmap.into());
            let _released_dc = DeleteDC(self.memory);
            let _released_window = ReleaseDC(Some(self.window), self.dc);
        }
    }
}

/// Draws `width` x `height` pixels of the whole window, invisible borders included.
pub(crate) fn print_window(handle: HWND, width: i32, height: i32) -> Result<BgraFrame> {
    if width <= 0 || height <= 0 || width as usize * height as usize > MAX_IMAGE_PIXELS {
        return Err(err("image_limit", "Invalid screenshot dimensions"));
    }
    unsafe {
        let dc = GetDC(Some(handle));
        if dc.is_invalid() {
            return Err(err("capture_failed", "Could not acquire target window DC"));
        }
        let memory = CreateCompatibleDC(Some(dc));
        if memory.is_invalid() {
            ReleaseDC(Some(handle), dc);
            return Err(err("capture_failed", "Could not create capture DC"));
        }
        let bitmap = CreateCompatibleBitmap(dc, width, height);
        if bitmap.is_invalid() {
            let _released = DeleteDC(memory);
            ReleaseDC(Some(handle), dc);
            return Err(err("capture_failed", "Could not create capture bitmap"));
        }
        let previous = SelectObject(memory, bitmap.into());
        let guard = Bitmap {
            window: handle,
            dc,
            memory,
            bitmap,
            previous,
        };
        if !PrintWindow(handle, memory, PRINT_WINDOW_FLAGS(2)).as_bool() {
            return Err(err(
                "capture_failed",
                "PrintWindow failed for the attached window",
            ));
        }
        SelectObject(memory, previous);
        let mut info = BITMAPINFO {
            bmiHeader: BITMAPINFOHEADER {
                biSize: size_of::<BITMAPINFOHEADER>() as u32,
                biWidth: width,
                biHeight: -height,
                biPlanes: 1,
                biBitCount: 32,
                biCompression: BI_RGB.0,
                ..Default::default()
            },
            ..Default::default()
        };
        let mut pixels = vec![0u8; width as usize * height as usize * 4];
        let rows_read = GetDIBits(
            guard.dc,
            bitmap,
            0,
            height as u32,
            Some(pixels.as_mut_ptr().cast()),
            &mut info,
            DIB_RGB_COLORS,
        );
        BgraFrame::from_readback(width as u32, height as u32, pixels, rows_read.max(0) as u32)
    }
}
