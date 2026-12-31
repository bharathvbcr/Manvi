//! The guide highlight on Windows: a layered topmost window that input passes
//! through and captures leave out.
use desktop_core::{Bounds, DesktopError, OverlaySurface, Result, err, serve_overlay};
use windows::{
    Win32::{
        Foundation::{COLORREF, HWND, LPARAM, LRESULT, RECT, WPARAM},
        Graphics::Gdi::{
            CreatePen, CreateSolidBrush, DT_NOPREFIX, DT_SINGLELINE, DeleteObject, DrawTextW,
            FillRect, GetDC, GetStockObject, NULL_BRUSH, PS_INSIDEFRAME, Rectangle, ReleaseDC,
            SelectObject, SetBkMode, SetTextColor, TRANSPARENT,
        },
        UI::{
            HiDpi::{DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, SetThreadDpiAwarenessContext},
            WindowsAndMessaging::{
                CreateWindowExW, DefWindowProcW, DestroyWindow, DispatchMessageW, GWL_EXSTYLE,
                GetClassNameW, GetWindowLongPtrW, HWND_TOPMOST, LWA_COLORKEY, MSG, PM_REMOVE,
                PeekMessageW, RegisterClassW, SWP_NOACTIVATE, SWP_SHOWWINDOW,
                SetLayeredWindowAttributes, SetWindowDisplayAffinity, SetWindowPos,
                WDA_EXCLUDEFROMCAPTURE, WNDCLASSW, WS_EX_LAYERED, WS_EX_NOACTIVATE,
                WS_EX_TOOLWINDOW, WS_EX_TOPMOST, WS_EX_TRANSPARENT, WS_POPUP,
            },
        },
    },
    core::{PCWSTR, w},
};

const CLASS_NAME: PCWSTR = w!("ManviGuideOverlay");
const LABEL_HEIGHT: i32 = 22;
/// Painted where the window is to be see-through.
const COLOR_KEY: COLORREF = COLORREF(0x00FF_00FF);
const AMBER: COLORREF = COLORREF(0x0000_B3FF);

fn native(e: windows::core::Error) -> DesktopError {
    err("native_api", e.to_string())
}

/// Whether `window` is a guide highlight: it hides nothing from input or from a
/// capture, so it does not cover the attached window.
pub(crate) fn is_guide_overlay(window: HWND) -> bool {
    let mut name = [0u16; 32];
    let through = (WS_EX_LAYERED | WS_EX_TRANSPARENT).0 as isize;
    unsafe {
        let length = GetClassNameW(window, &mut name) as usize;
        name.get(..length) == Some(CLASS_NAME.as_wide())
            && GetWindowLongPtrW(window, GWL_EXSTYLE) & through == through
    }
}

unsafe extern "system" fn window_proc(
    window: HWND,
    message: u32,
    wparam: WPARAM,
    lparam: LPARAM,
) -> LRESULT {
    unsafe { DefWindowProcW(window, message, wparam, lparam) }
}

struct LayeredOverlay {
    window: HWND,
}

impl LayeredOverlay {
    fn new() -> Result<Self> {
        unsafe {
            let class = WNDCLASSW {
                lpfnWndProc: Some(window_proc),
                lpszClassName: CLASS_NAME,
                ..Default::default()
            };
            // Fails when it is registered already, and creation tells the rest.
            let _atom = RegisterClassW(&class);
            let window = CreateWindowExW(
                WS_EX_LAYERED
                    | WS_EX_TRANSPARENT
                    | WS_EX_TOPMOST
                    | WS_EX_TOOLWINDOW
                    | WS_EX_NOACTIVATE,
                CLASS_NAME,
                PCWSTR::null(),
                WS_POPUP,
                0,
                0,
                1,
                1,
                None,
                None,
                None,
                None,
            )
            .map_err(native)?;
            let overlay = Self { window };
            SetLayeredWindowAttributes(window, COLOR_KEY, 255, LWA_COLORKEY).map_err(native)?;
            // An overlay that captures could see would become part of what the
            // session observes.
            SetWindowDisplayAffinity(window, WDA_EXCLUDEFROMCAPTURE).map_err(native)?;
            Ok(overlay)
        }
    }

    fn show(&self, bounds: Bounds, label: &str) -> Result<()> {
        let label_height = if label.is_empty() { 0 } else { LABEL_HEIGHT };
        let width = bounds.width.round().max(4.0) as i32;
        let height = bounds.height.round().max(4.0) as i32 + label_height;
        unsafe {
            SetWindowPos(
                self.window,
                Some(HWND_TOPMOST),
                bounds.x.round() as i32,
                bounds.y.round() as i32 - label_height,
                width,
                height,
                SWP_NOACTIVATE | SWP_SHOWWINDOW,
            )
            .map_err(native)?;
            let dc = GetDC(Some(self.window));
            if dc.is_invalid() {
                return Err(err("native_api", "Cannot draw the guide overlay"));
            }
            let fill = |rect: RECT, color: COLORREF| {
                let brush = CreateSolidBrush(color);
                FillRect(dc, &rect, brush);
                let _deleted = DeleteObject(brush.into());
            };
            let all = RECT {
                left: 0,
                top: 0,
                right: width,
                bottom: height,
            };
            fill(all, COLOR_KEY);
            // Without the null brush the frame would be filled in, and hide the
            // control it points at.
            let pen = CreatePen(PS_INSIDEFRAME, 3, AMBER);
            let old_pen = SelectObject(dc, pen.into());
            let old_brush = SelectObject(dc, GetStockObject(NULL_BRUSH));
            let _drawn = Rectangle(dc, 0, label_height, width, height);
            SelectObject(dc, old_brush);
            SelectObject(dc, old_pen);
            let _deleted = DeleteObject(pen.into());
            if label_height > 0 {
                let mut bar = RECT {
                    bottom: label_height,
                    ..all
                };
                fill(bar, AMBER);
                SetBkMode(dc, TRANSPARENT);
                SetTextColor(dc, COLORREF(0x0011_1111));
                bar.left = 4;
                bar.top = 2;
                let mut text: Vec<u16> = label.encode_utf16().take(128).collect();
                DrawTextW(dc, &mut text, &mut bar, DT_NOPREFIX | DT_SINGLELINE);
            }
            ReleaseDC(Some(self.window), dc);
        }
        Ok(())
    }
}

impl Drop for LayeredOverlay {
    fn drop(&mut self) {
        let _gone = unsafe { DestroyWindow(self.window) };
    }
}

#[derive(Default)]
struct Surface(Option<LayeredOverlay>);

impl OverlaySurface for Surface {
    fn show(&mut self, bounds: Bounds, label: &str) -> Result<()> {
        if self.0.is_none() {
            self.0 = Some(LayeredOverlay::new()?);
        }
        match &self.0 {
            Some(overlay) => overlay.show(bounds, label),
            None => Ok(()),
        }
    }

    fn clear(&mut self) {
        self.0 = None;
    }

    /// Other programs broadcast messages and wait for every window to answer.
    fn pump(&mut self) {
        let mut message = MSG::default();
        unsafe {
            while PeekMessageW(&mut message, None, 0, 0, PM_REMOVE).as_bool() {
                DispatchMessageW(&message);
            }
        }
    }
}

pub fn run_overlay_worker() -> Result<()> {
    unsafe {
        SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
    }
    serve_overlay(&mut Surface::default(), std::io::stdin(), std::io::stdout())
}
