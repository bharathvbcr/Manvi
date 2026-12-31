//! UI Automation and GDI are isolated in a helper because providers may block.
use base64::{Engine, engine::general_purpose::STANDARD};
use desktop_core::{
    Action, ActionKind, Attach, Bounds, Delivery, DesktopError, MAX_DEPTH, MAX_IMAGE_PIXELS,
    MAX_NODES, MAX_TEXT_BYTES, Node, NodeHandle, OBSERVE_SETTLE_MS, Observation,
    ObservationTimings, OverlayFrame, READBACK_POLL_INTERVAL_MS, READBACK_WINDOW_MS,
    ReadbackSource, Receipt, ReceiptTimings, ResolvedTarget, Result, Screenshot, SessionMode,
    Surface, VisualAnchor, VisualMatch, Window, WorkerRequest, bounded_utf16_text, elapsed_ms, err,
    is_no_element, now_ms, poll_action_readback, revalidate_visual, same_target, serve_overlays,
    state_difference, state_fingerprint, validate_state,
};
use image::{DynamicImage, ImageFormat, RgbaImage};
use serde_json::{Value, json};
use std::{
    ffi::c_void,
    io::{self, Cursor},
    mem::size_of,
    sync::mpsc,
    thread,
    time::{Duration, Instant},
};
use windows::{
    Win32::{
        Foundation::{COLORREF, CloseHandle, FILETIME, HWND, LPARAM, LRESULT, POINT, RECT, WPARAM},
        Graphics::Gdi::{
            BI_RGB, BITMAPINFO, BITMAPINFOHEADER, CreateCompatibleBitmap, CreateCompatibleDC,
            CreatePen, CreateSolidBrush, DIB_RGB_COLORS, DeleteDC, DeleteObject, DrawTextW,
            FillRect, GetDC, GetDIBits, GetMonitorInfoW, HBITMAP, HDC, HGDIOBJ,
            MONITOR_DEFAULTTONEAREST, MONITORINFO, MonitorFromRect, PS_SOLID, Rectangle, ReleaseDC,
            SelectObject, SetBkMode, SetTextColor, TRANSPARENT,
        },
        Storage::Xps::{PRINT_WINDOW_FLAGS, PrintWindow},
        System::{
            Com::{
                CLSCTX_INPROC_SERVER, COINIT_MULTITHREADED, CoCreateInstance, CoInitializeEx,
                CoUninitialize,
            },
            Threading::{
                GetCurrentThreadId, GetProcessTimes, OpenProcess, PROCESS_NAME_WIN32,
                PROCESS_QUERY_LIMITED_INFORMATION, QueryFullProcessImageNameW,
            },
        },
        UI::{
            Accessibility::{
                CUIAutomation8, IUIAutomation, IUIAutomation2, IUIAutomationElement,
                IUIAutomationInvokePattern, IUIAutomationScrollPattern, IUIAutomationTogglePattern,
                IUIAutomationTreeWalker, IUIAutomationValuePattern, ScrollAmount_NoAmount,
                ScrollAmount_SmallDecrement, ScrollAmount_SmallIncrement,
                ToggleState_Indeterminate, ToggleState_On, UIA_ButtonControlTypeId,
                UIA_CheckBoxControlTypeId, UIA_ComboBoxControlTypeId, UIA_EditControlTypeId,
                UIA_InvokePatternId, UIA_MenuBarControlTypeId, UIA_MenuControlTypeId,
                UIA_MenuItemControlTypeId, UIA_RadioButtonControlTypeId, UIA_ScrollPatternId,
                UIA_TabControlTypeId, UIA_TabItemControlTypeId, UIA_TextControlTypeId,
                UIA_TogglePatternId, UIA_ValuePatternId, UIA_WindowControlTypeId,
            },
            HiDpi::{
                DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, GetDpiForWindow,
                SetThreadDpiAwarenessContext,
            },
            Input::KeyboardAndMouse::{
                INPUT, INPUT_0, INPUT_KEYBOARD, INPUT_MOUSE, KEYBDINPUT, KEYEVENTF_EXTENDEDKEY,
                KEYEVENTF_KEYUP, KEYEVENTF_UNICODE, MOUSEEVENTF_ABSOLUTE, MOUSEEVENTF_LEFTDOWN,
                MOUSEEVENTF_LEFTUP, MOUSEEVENTF_MOVE, MOUSEEVENTF_VIRTUALDESK, MOUSEEVENTF_WHEEL,
                MOUSEINPUT, SendInput, VIRTUAL_KEY,
            },
            WindowsAndMessaging::{
                CreateWindowExW, DefWindowProcW, DestroyWindow, DispatchMessageW, EnumWindows,
                GA_ROOT, GetAncestor, GetForegroundWindow, GetMessageW, GetSystemMetrics,
                GetWindowRect, GetWindowTextW, GetWindowThreadProcessId, HWND_TOPMOST, IsIconic,
                IsWindowVisible, LWA_COLORKEY, MSG, PM_NOREMOVE, PeekMessageW, PostThreadMessageW,
                RegisterClassW, SM_CXVIRTUALSCREEN, SM_CYVIRTUALSCREEN, SM_XVIRTUALSCREEN,
                SM_YVIRTUALSCREEN, SW_SHOWNOACTIVATE, SWP_NOACTIVATE, SWP_SHOWWINDOW,
                SetForegroundWindow, SetLayeredWindowAttributes, SetWindowDisplayAffinity,
                SetWindowPos, ShowWindow, WDA_EXCLUDEFROMCAPTURE, WM_APP, WM_QUIT, WM_USER,
                WNDCLASSW, WS_EX_LAYERED, WS_EX_NOACTIVATE, WS_EX_TOOLWINDOW, WS_EX_TOPMOST,
                WS_EX_TRANSPARENT, WS_POPUP, WindowFromPoint,
            },
        },
    },
    core::{BOOL, BSTR, Interface, PCWSTR},
};

fn native(e: windows::core::Error) -> DesktopError {
    err("native_api", e.to_string())
}
/// A tree-walker lookup, with "no such element" told apart from a failure.
/// See [`is_no_element`].
fn walked(
    lookup: windows::core::Result<IUIAutomationElement>,
) -> Result<Option<IUIAutomationElement>> {
    match lookup {
        Ok(element) => Ok(Some(element)),
        Err(e) if is_no_element(e.code().0) => Ok(None),
        Err(e) => Err(native(e)),
    }
}
fn hwnd(id: u64) -> Result<HWND> {
    let value = usize::try_from(id).map_err(|_| {
        err(
            "invalid_window",
            "Window handle does not fit this architecture",
        )
    })?;
    if value == 0 {
        return Err(err("invalid_window", "Window handle is null"));
    }
    Ok(HWND(value as *mut c_void))
}
fn identity(pid: u32) -> Result<String> {
    unsafe {
        let process = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid).map_err(native)?;
        let result = (|| -> Result<String> {
            let (mut creation, mut exit, mut kernel, mut user) = (
                FILETIME::default(),
                FILETIME::default(),
                FILETIME::default(),
                FILETIME::default(),
            );
            GetProcessTimes(process, &mut creation, &mut exit, &mut kernel, &mut user)
                .map_err(native)?;
            let mut name = vec![0u16; 32_768];
            let mut length = name.len() as u32;
            QueryFullProcessImageNameW(
                process,
                PROCESS_NAME_WIN32,
                windows::core::PWSTR(name.as_mut_ptr()),
                &mut length,
            )
            .map_err(native)?;
            let created =
                (u64::from(creation.dwHighDateTime) << 32) | u64::from(creation.dwLowDateTime);
            Ok(format!(
                "{pid}:{created}:{}",
                String::from_utf16_lossy(&name[..length as usize])
            ))
        })();
        CloseHandle(process).map_err(native)?;
        result
    }
}
fn window_info(handle: HWND) -> Result<Window> {
    unsafe {
        let mut pid = 0;
        GetWindowThreadProcessId(handle, Some(&mut pid));
        if pid == 0 || !IsWindowVisible(handle).as_bool() || IsIconic(handle).as_bool() {
            return Err(err(
                "window_missing",
                "Window is hidden, minimized, or unavailable",
            ));
        }
        let mut rect = RECT::default();
        GetWindowRect(handle, &mut rect).map_err(native)?;
        let mut title = vec![0u16; 8192];
        let length = GetWindowTextW(handle, &mut title);
        if length == 8191 {
            return Err(err("attribute_limit", "Window title is truncated"));
        }
        Ok(Window {
            pid,
            window_id: handle.0 as usize as u64,
            title: String::from_utf16_lossy(&title[..length.max(0) as usize]),
            process_identity: identity(pid)?,
            bounds: Bounds {
                x: rect.left as f64,
                y: rect.top as f64,
                width: (rect.right - rect.left) as f64,
                height: (rect.bottom - rect.top) as f64,
            },
            foreground: GetForegroundWindow() == handle,
            scale: f64::from(GetDpiForWindow(handle)) / 96.0,
        })
    }
}
unsafe extern "system" fn collect_window(handle: HWND, param: LPARAM) -> BOOL {
    // EnumWindows invokes synchronously; the Vec outlives this callback.
    let handles = unsafe { &mut *(param.0 as *mut Vec<HWND>) };
    if handles.len() < 8192 {
        handles.push(handle);
        true.into()
    } else {
        false.into()
    }
}
fn attach(payload: &Attach) -> Result<Window> {
    if let Some(id) = payload.window_id {
        let window = window_info(hwnd(id)?)?;
        if window.pid != payload.pid {
            return Err(err("pid_mismatch", "Window belongs to another application"));
        }
        return Ok(window);
    }
    let mut handles = Vec::<HWND>::new();
    unsafe {
        EnumWindows(
            Some(collect_window),
            LPARAM((&mut handles as *mut Vec<HWND>) as isize),
        )
        .map_err(native)?;
    }
    let mut candidates = Vec::new();
    for handle in handles {
        let mut pid = 0;
        unsafe {
            GetWindowThreadProcessId(handle, Some(&mut pid));
        }
        if pid == payload.pid
            && let Ok(window) = window_info(handle)
        {
            candidates.push(window);
        }
    }
    if candidates.len() != 1 {
        return Err(err(
            if candidates.is_empty() {
                "window_missing"
            } else {
                "window_ambiguous"
            },
            "Attach requires one exact visible application window",
        ));
    }
    Ok(candidates.remove(0))
}
struct Apartment;
impl Drop for Apartment {
    fn drop(&mut self) {
        unsafe {
            CoUninitialize();
        }
    }
}
struct Automation {
    client: IUIAutomation,
    walker: IUIAutomationTreeWalker,
    _apartment: Apartment,
}
impl Automation {
    fn new() -> Result<Self> {
        unsafe {
            CoInitializeEx(None, COINIT_MULTITHREADED)
                .ok()
                .map_err(native)?;
            let apartment = Apartment;
            let timeout_client: IUIAutomation2 =
                CoCreateInstance(&CUIAutomation8, None, CLSCTX_INPROC_SERVER).map_err(native)?;
            timeout_client.SetConnectionTimeout(750).map_err(native)?;
            timeout_client.SetTransactionTimeout(1500).map_err(native)?;
            let client: IUIAutomation = timeout_client.cast().map_err(native)?;
            let walker = client.ControlViewWalker().map_err(native)?;
            Ok(Self {
                client,
                walker,
                _apartment: apartment,
            })
        }
    }
    fn root(&self, window: &Window) -> Result<IUIAutomationElement> {
        unsafe {
            self.client
                .ElementFromHandle(hwnd(window.window_id)?)
                .map_err(native)
        }
    }
    fn children(&self, element: &IUIAutomationElement) -> Result<Vec<IUIAutomationElement>> {
        unsafe {
            let mut children = Vec::new();
            let mut child = walked(self.walker.GetFirstChildElement(element))?;
            while let Some(current) = child {
                if children.len() >= MAX_NODES {
                    return Err(err("node_limit", "Child array exceeds limit"));
                }
                child = walked(self.walker.GetNextSiblingElement(&current))?;
                children.push(current);
            }
            Ok(children)
        }
    }
    fn describe(
        &self,
        element: &IUIAutomationElement,
        path: Vec<u32>,
        id: String,
        parent: Option<String>,
    ) -> Result<Node> {
        unsafe {
            let control = element.CurrentControlType().map_err(native)?;
            let role = if control == UIA_ButtonControlTypeId {
                "button"
            } else if control == UIA_EditControlTypeId {
                "text_field"
            } else if control == UIA_TextControlTypeId {
                "text"
            } else if control == UIA_CheckBoxControlTypeId {
                "checkbox"
            } else if control == UIA_RadioButtonControlTypeId {
                "radio"
            } else if control == UIA_ComboBoxControlTypeId {
                "combo_box"
            } else if control == UIA_WindowControlTypeId {
                "window"
            } else if control == UIA_MenuControlTypeId || control == UIA_MenuBarControlTypeId {
                "menu"
            } else if control == UIA_MenuItemControlTypeId {
                "menu_item"
            } else if control == UIA_TabControlTypeId {
                "tab_list"
            } else if control == UIA_TabItemControlTypeId {
                "tab"
            } else {
                "group"
            };
            let secure = element.CurrentIsPassword().map_err(native)?.as_bool();
            let focused = element.CurrentHasKeyboardFocus().map_err(native)?.as_bool();
            let toggle_state = element
                .GetCurrentPatternAs::<IUIAutomationTogglePattern>(UIA_TogglePatternId)
                .ok()
                .and_then(|p| p.CurrentToggleState().ok())
                .map(|s| {
                    if s == ToggleState_On {
                        "on".into()
                    } else if s == ToggleState_Indeterminate {
                        "mixed".into()
                    } else {
                        "off".into()
                    }
                });
            let name = bounded_utf16_text(&element.CurrentName().map_err(native)?)?;
            let identifier = bounded_utf16_text(&element.CurrentAutomationId().map_err(native)?)?;
            let rect = element.CurrentBoundingRectangle().map_err(native)?;
            let value_pattern = element
                .GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                .ok();
            let editable = match &value_pattern {
                Some(p) => !p.CurrentIsReadOnly().map_err(native)?.as_bool(),
                None => false,
            };
            let value = if secure {
                None
            } else {
                value_pattern
                    .as_ref()
                    .map(|p| {
                        p.CurrentValue()
                            .map_err(native)
                            .and_then(|v| bounded_utf16_text(&v))
                    })
                    .transpose()?
            };
            let mut actions = Vec::new();
            if element
                .GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
                .is_ok()
            {
                actions.push("press".into());
            }
            if editable {
                actions.extend(["set_value".into(), "type_text".into()]);
            }
            Ok(Node {
                id,
                role: role.into(),
                name,
                value,
                identifier: if identifier.is_empty() {
                    None
                } else {
                    Some(identifier)
                },
                parent,
                bounds: Some(Bounds {
                    x: rect.left as f64,
                    y: rect.top as f64,
                    width: (rect.right - rect.left) as f64,
                    height: (rect.bottom - rect.top) as f64,
                }),
                enabled: element.CurrentIsEnabled().map_err(native)?.as_bool(),
                editable,
                actions,
                handle: NodeHandle::os_path(path),
                toggle_state,
                focused,
                secure,
            })
        }
    }
    fn walk(
        &self,
        element: &IUIAutomationElement,
        path: Vec<u32>,
        parent: Option<String>,
        nodes: &mut Vec<Node>,
        complete: &mut bool,
    ) -> Result<()> {
        if path.len() > MAX_DEPTH || nodes.len() >= MAX_NODES {
            *complete = false;
            return Ok(());
        }
        let id = format!("n{}", nodes.len());
        nodes.push(self.describe(element, path.clone(), id.clone(), parent)?);
        for (index, child) in self.children(element)?.into_iter().enumerate() {
            let mut next = path.clone();
            next.push(index as u32);
            self.walk(&child, next, Some(id.clone()), nodes, complete)?;
            if !*complete {
                break;
            }
        }
        Ok(())
    }
    fn tree(&self, window: &Window) -> Result<(Vec<Node>, bool)> {
        let root = self.root(window)?;
        let mut nodes = Vec::new();
        let mut complete = true;
        self.walk(&root, vec![], None, &mut nodes, &mut complete)?;
        Ok((nodes, complete))
    }
    fn target(&self, window: &Window, node: &Node) -> Result<IUIAutomationElement> {
        let path = node.handle.as_os_path().ok_or_else(|| {
            err(
                "invalid_target",
                "Windows desktop target requires an os_path handle",
            )
        })?;
        let mut element = self.root(window)?;
        for index in path {
            element = self
                .children(&element)?
                .into_iter()
                .nth(*index as usize)
                .ok_or_else(|| err("target_missing", "Target path disappeared"))?;
        }
        let fresh = self.describe(
            &element,
            path.to_vec(),
            node.id.clone(),
            node.parent.clone(),
        )?;
        if !same_target(node, &fresh) {
            return Err(err(
                "target_changed",
                "Target identity, geometry, or enabled state changed",
            ));
        }
        Ok(element)
    }
}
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
fn capture(window: &Window) -> Result<Screenshot> {
    unsafe {
        let width = window.bounds.width as i32;
        let height = window.bounds.height as i32;
        if width <= 0
            || height <= 0
            || (width as usize)
                .checked_mul(height as usize)
                .is_none_or(|n| n > MAX_IMAGE_PIXELS)
        {
            return Err(err("image_limit", "Invalid screenshot dimensions"));
        }
        let handle = hwnd(window.window_id)?;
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
        if GetDIBits(
            guard.dc,
            bitmap,
            0,
            height as u32,
            Some(pixels.as_mut_ptr().cast()),
            &mut info,
            DIB_RGB_COLORS,
        ) != height
        {
            return Err(err(
                "capture_failed",
                "Capture returned incomplete pixel rows",
            ));
        }
        for pixel in pixels.as_chunks_mut::<4>().0 {
            pixel.swap(0, 2);
            pixel[3] = 255;
        }
        let image = RgbaImage::from_raw(width as u32, height as u32, pixels)
            .ok_or_else(|| err("image_encoding", "Invalid capture buffer"))?;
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
            width: width as u32,
            height: height as u32,
            delta_rect: None,
        })
    }
}
fn send(events: &[INPUT]) -> Result<()> {
    let sent = unsafe { SendInput(events, size_of::<INPUT>() as i32) };
    if sent != events.len() as u32 {
        return Err(err(
            "input_failed",
            format!(
                "Inserted {sent} of {} input events; delivery is uncertain",
                events.len()
            ),
        )
        .uncertain());
    }
    Ok(())
}
fn pointer_events(x: f64, y: f64, kind: &ActionKind, scroll_y: Option<i32>) -> Result<Vec<INPUT>> {
    if !matches!(kind, ActionKind::Click | ActionKind::Scroll) {
        return Err(err("invalid_action", "Pointer event kind required"));
    }
    unsafe {
        let left = GetSystemMetrics(SM_XVIRTUALSCREEN);
        let top = GetSystemMetrics(SM_YVIRTUALSCREEN);
        let width = GetSystemMetrics(SM_CXVIRTUALSCREEN);
        let height = GetSystemMetrics(SM_CYVIRTUALSCREEN);
        if width <= 1 || height <= 1 {
            return Err(err(
                "geometry_invalid",
                "Virtual desktop dimensions invalid",
            ));
        }
        let dx = (((x - left as f64) * 65535.) / (width - 1) as f64).round() as i32;
        let dy = (((y - top as f64) * 65535.) / (height - 1) as f64).round() as i32;
        let event = |flags, data| INPUT {
            r#type: INPUT_MOUSE,
            Anonymous: INPUT_0 {
                mi: MOUSEINPUT {
                    dx,
                    dy,
                    mouseData: data,
                    dwFlags: flags,
                    time: 0,
                    dwExtraInfo: 0,
                },
            },
        };
        let mut events = vec![event(
            MOUSEEVENTF_MOVE | MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK,
            0,
        )];
        if matches!(kind, ActionKind::Click) {
            events.push(event(MOUSEEVENTF_LEFTDOWN, 0));
            events.push(event(MOUSEEVENTF_LEFTUP, 0));
        } else {
            events.push(event(
                MOUSEEVENTF_WHEEL,
                (scroll_y.unwrap_or(0) * 120) as u32,
            ));
        }
        Ok(events)
    }
}

fn visual_recipient(window: &Window, x: f64, y: f64) -> Result<()> {
    let expected = hwnd(window.window_id)?;
    unsafe {
        if GetForegroundWindow() != expected {
            return Err(err(
                "foreground_mismatch",
                "Visual click requires the exact foreground window",
            ));
        }
        let hit = WindowFromPoint(POINT {
            x: x as i32,
            y: y as i32,
        });
        let mut pid = 0;
        GetWindowThreadProcessId(hit, Some(&mut pid));
        if hit.0.is_null() || pid != window.pid || GetAncestor(hit, GA_ROOT) != expected {
            return Err(err(
                "target_occluded",
                "Visual click would reach another application or window",
            ));
        }
    }
    Ok(())
}

#[allow(clippy::too_many_arguments)]
fn visual_act(
    automation: &Automation,
    window: &Window,
    visual: &VisualMatch,
    anchor: &VisualAnchor,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    mode: SessionMode,
) -> Result<Receipt> {
    if mode == SessionMode::Guide {
        return Err(err(
            "mode_violation",
            "Guide sessions cannot dispatch input actions",
        ));
    }
    if mode == SessionMode::Background {
        return Err(err(
            "foreground_mismatch",
            "Visual actions require foreground drive mode",
        ));
    }
    let fresh = window_info(hwnd(window.window_id)?)?;
    if fresh.process_identity != window.process_identity
        || !fresh.bounds.near(window.bounds, 0.0)
        || fresh.scale != window.scale
        || (mode == SessionMode::Drive && !fresh.foreground)
    {
        return Err(err(
            "window_changed",
            "Visual window identity, geometry, scale or foreground changed",
        ));
    }
    let (nodes, complete) = automation.tree(&fresh)?;
    if !complete {
        return Err(err(
            "tree_incomplete",
            "Visual action requires a complete observation",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let image = capture(&fresh)?;
    let (x, y) = revalidate_visual(&fresh, &image, anchor, visual, action)?;
    let dispatched_at_ms = now_ms();
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action, dispatched_at_ms, false));
    }
    visual_recipient(&fresh, x, y)?;
    let events = pointer_events(x, y, &ActionKind::Click, None)?;
    let dispatch_started = Instant::now();
    send(&events[..1])?;
    let after_move = window_info(hwnd(window.window_id)?).map_err(DesktopError::uncertain)?;
    if after_move.process_identity != fresh.process_identity
        || !after_move.bounds.near(fresh.bounds, 0.0)
    {
        return Err(err(
            "window_changed",
            "Visual window changed after pointer movement",
        )
        .uncertain());
    }
    let image = capture(&after_move).map_err(DesktopError::uncertain)?;
    revalidate_visual(&after_move, &image, anchor, visual, action)
        .map_err(DesktopError::uncertain)?;
    visual_recipient(&after_move, x, y).map_err(DesktopError::uncertain)?;
    send(&events[1..])?;
    let mut rb_source = WinReadbackSource {
        automation,
        window: after_move.clone(),
    };
    // Dispatch latency excludes the bounded readback poll that follows it.
    let dispatch_ms = elapsed_ms(dispatch_started);
    let readback = poll_action_readback(
        &mut rb_source,
        &nodes,
        None,
        action,
        READBACK_WINDOW_MS,
        READBACK_POLL_INTERVAL_MS,
    );
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: readback.changed,
        // No hardware admission guard on this platform; nothing is observed.
        pointer_motion: false,
        timings: Some(ReceiptTimings {
            worker_spawn_ms: None,
            dispatch_ms: Some(dispatch_ms),
        }),
        readback: Some(readback),
    })
}

struct WinReadbackSource<'a> {
    automation: &'a Automation,
    window: Window,
}

impl ReadbackSource for WinReadbackSource<'_> {
    fn window_title(&mut self) -> Result<String> {
        let fresh = window_info(hwnd(self.window.window_id)?)?;
        self.window = fresh;
        Ok(self.window.title.clone())
    }
    fn tree(&mut self) -> Result<Vec<Node>> {
        let (nodes, _) = self.automation.tree(&self.window)?;
        Ok(nodes)
    }
    fn now_ms(&self) -> u64 {
        now_ms()
    }
    fn pause_ms(&mut self, ms: u64) {
        thread::sleep(Duration::from_millis(ms));
    }
}

fn try_uia_background_scroll(
    automation: &Automation,
    element: &IUIAutomationElement,
    scroll_y: i32,
) -> Result<bool> {
    if scroll_y == 0 {
        return Ok(false);
    }
    let amount = if scroll_y < 0 {
        ScrollAmount_SmallIncrement
    } else {
        ScrollAmount_SmallDecrement
    };
    let steps = scroll_y.unsigned_abs().min(20);
    let mut cursor = Some(element.clone());
    for _ in 0..8 {
        let Some(current) = cursor else {
            break;
        };
        unsafe {
            if let Ok(scroll) =
                current.GetCurrentPatternAs::<IUIAutomationScrollPattern>(UIA_ScrollPatternId)
                && scroll
                    .CurrentVerticallyScrollable()
                    .map(|b| b.as_bool())
                    .unwrap_or(false)
            {
                for _ in 0..steps {
                    scroll
                        .Scroll(ScrollAmount_NoAmount, amount)
                        .map_err(|e| native(e).uncertain())?;
                }
                return Ok(true);
            }
            cursor = walked(automation.walker.GetParentElement(&current))?;
        }
    }
    Ok(false)
}

/// Accessibility-only input for background sessions; anything that needs the
/// foreground is refused.
fn background_input(
    automation: &Automation,
    element: &IUIAutomationElement,
    target: &Node,
    action: &Action,
) -> Result<()> {
    match action.kind {
        ActionKind::TypeText => {
            // A secure field does not report its real value, so appending to what
            // it reports would replace the text already in it.
            if target.secure {
                return Err(err(
                    "foreground_mismatch",
                    "Background typing cannot append to a secure field; use set_value",
                ));
            }
            unsafe {
                let pattern = element
                    .GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                    .map_err(|_| {
                        err(
                            "foreground_mismatch",
                            "Background typing requires UIA ValuePattern support",
                        )
                    })?;
                if pattern.CurrentIsReadOnly().map_err(native)?.as_bool() {
                    return Err(err(
                        "foreground_mismatch",
                        "Background typing target is read-only",
                    ));
                }
                let existing = bounded_utf16_text(&pattern.CurrentValue().map_err(native)?)?;
                let addition = action
                    .text
                    .as_deref()
                    .ok_or_else(|| err("invalid_action", "Text required"))?;
                let combined = format!("{existing}{addition}");
                if combined.len() > MAX_TEXT_BYTES {
                    return Err(err("attribute_limit", "Combined text exceeds byte limit"));
                }
                pattern
                    .SetValue(&BSTR::from(combined.as_str()))
                    .map_err(|e| native(e).uncertain())
            }
        }
        ActionKind::Scroll => {
            if try_uia_background_scroll(automation, element, action.scroll_y.unwrap_or(0))? {
                Ok(())
            } else {
                Err(err(
                    "foreground_mismatch",
                    "Background scroll requires UIA ScrollPattern support",
                ))
            }
        }
        _ => Err(err(
            "foreground_mismatch",
            "Physical input is unavailable in background mode",
        )),
    }
}

#[allow(clippy::too_many_arguments)]
fn act(
    automation: &Automation,
    window: &Window,
    target: &Node,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    mode: SessionMode,
) -> Result<Receipt> {
    if mode == SessionMode::Guide {
        return Err(err(
            "mode_violation",
            "Guide sessions cannot dispatch input actions",
        ));
    }
    action.validate()?;
    let fresh = window_info(hwnd(window.window_id)?)?;
    if fresh.pid != window.pid
        || fresh.process_identity != window.process_identity
        || !fresh.bounds.near(window.bounds, 1.0)
    {
        return Err(err(
            "window_changed",
            "Attached window changed; observe again",
        ));
    }
    let (nodes, complete) = automation.tree(&fresh)?;
    if !complete {
        return Err(err(
            "tree_incomplete",
            "Cannot act on incomplete accessibility tree",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let element = automation.target(&fresh, target)?;
    let dispatched_at_ms = now_ms();
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action, dispatched_at_ms, false));
    }
    let dispatch_started = Instant::now();
    unsafe {
        match action.kind {
            ActionKind::Press => element
                .GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
                .map_err(native)?
                .Invoke()
                .map_err(|e| native(e).uncertain())?,
            ActionKind::SetValue => {
                let text = BSTR::from(
                    action
                        .text
                        .as_deref()
                        .ok_or_else(|| err("invalid_action", "Text required"))?,
                );
                element
                    .GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                    .map_err(native)?
                    .SetValue(&text)
                    .map_err(|e| native(e).uncertain())?;
            }
            ActionKind::TypeText
            | ActionKind::Click
            | ActionKind::Scroll
            | ActionKind::KeyChord
                if mode == SessionMode::Background =>
            {
                background_input(automation, &element, target, action)?;
            }
            ActionKind::TypeText | ActionKind::Click | ActionKind::Scroll => {
                if !fresh.foreground || GetForegroundWindow() != hwnd(window.window_id)? {
                    return Err(err(
                        "foreground_mismatch",
                        "Physical input requires the exact foreground window",
                    ));
                }
                if matches!(action.kind, ActionKind::TypeText) {
                    if !element.CurrentHasKeyboardFocus().map_err(native)?.as_bool() {
                        return Err(err(
                            "focus_required",
                            "Typing requires the target field already focused",
                        ));
                    }
                    let text = action
                        .text
                        .as_deref()
                        .ok_or_else(|| err("invalid_action", "Text required"))?;
                    let mut events = Vec::new();
                    for unit in text.encode_utf16() {
                        for flags in [KEYEVENTF_UNICODE, KEYEVENTF_UNICODE | KEYEVENTF_KEYUP] {
                            events.push(INPUT {
                                r#type: INPUT_KEYBOARD,
                                Anonymous: INPUT_0 {
                                    ki: KEYBDINPUT {
                                        wVk: VIRTUAL_KEY(0),
                                        wScan: unit,
                                        dwFlags: flags,
                                        time: 0,
                                        dwExtraInfo: 0,
                                    },
                                },
                            });
                        }
                    }
                    send(&events)?;
                } else {
                    let b = target
                        .bounds
                        .ok_or_else(|| err("geometry_unavailable", "Target has no bounds"))?;
                    let x = action.x.unwrap_or(b.x + b.width / 2.);
                    let y = action.y.unwrap_or(b.y + b.height / 2.);
                    if !b.contains(x, y) || !fresh.bounds.contains(x, y) {
                        return Err(err("outside_target", "Physical point is outside target"));
                    }
                    let hit = automation
                        .client
                        .ElementFromPoint(POINT {
                            x: x as i32,
                            y: y as i32,
                        })
                        .map_err(native)?;
                    if !automation
                        .client
                        .CompareElements(&element, &hit)
                        .map_err(native)?
                        .as_bool()
                    {
                        return Err(err(
                            "target_occluded",
                            "Input hit test reaches another element",
                        ));
                    }
                    send(&pointer_events(x, y, &action.kind, action.scroll_y)?)?;
                }
            }
            ActionKind::KeyChord => {
                if !fresh.foreground || GetForegroundWindow() != hwnd(window.window_id)? {
                    return Err(err(
                        "foreground_mismatch",
                        "Physical key chord requires the exact foreground window",
                    ));
                }
                let key_token = action.key.as_deref().ok_or_else(|| {
                    err(
                        "invalid_action",
                        "Key chord requires a normalized key token",
                    )
                })?;
                let key_vk = windows_key_vk(key_token)?;
                let mut mod_vks = Vec::new();
                // '+' shares the '=' key, one shift level up.
                if key_token == "+"
                    && !action
                        .modifiers
                        .iter()
                        .flatten()
                        .any(|modifier| modifier == "shift")
                {
                    mod_vks.push(windows_modifier_vk("shift")?);
                }
                for m in action.modifiers.as_deref().unwrap_or(&[]) {
                    mod_vks.push(windows_modifier_vk(m)?);
                }
                let mut events = Vec::with_capacity((mod_vks.len() + 1) * 2);
                for &vk in &mod_vks {
                    events.push(windows_key_input(vk, Default::default()));
                }
                events.push(windows_key_input(key_vk, Default::default()));
                events.push(windows_key_input(key_vk, KEYEVENTF_KEYUP));
                for &vk in mod_vks.iter().rev() {
                    events.push(windows_key_input(vk, KEYEVENTF_KEYUP));
                }
                if let Err(failure) = send(&events) {
                    // A partial insertion must not leave the keyboard held down.
                    let _ = send(&events[events.len() - mod_vks.len() - 1..]);
                    return Err(failure);
                }
            }
        }
    }
    let mut rb_source = WinReadbackSource {
        automation,
        window: fresh.clone(),
    };
    // Dispatch latency excludes the bounded readback poll that follows it.
    let dispatch_ms = elapsed_ms(dispatch_started);
    let readback = poll_action_readback(
        &mut rb_source,
        &nodes,
        Some(target),
        action,
        READBACK_WINDOW_MS,
        READBACK_POLL_INTERVAL_MS,
    );
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: readback.changed,
        // No hardware admission guard on this platform; nothing is observed.
        pointer_motion: false,
        timings: Some(ReceiptTimings {
            worker_spawn_ms: None,
            dispatch_ms: Some(dispatch_ms),
        }),
        readback: Some(readback),
    })
}

fn focus_window(window: &Window) -> Result<Window> {
    let fresh = window_info(hwnd(window.window_id)?)?;
    if fresh.process_identity != window.process_identity {
        return Err(err(
            "process_changed",
            "Application process identity changed",
        ));
    }
    if !unsafe { SetForegroundWindow(hwnd(window.window_id)?) }.as_bool() {
        return Err(err(
            "foreground_denied",
            "Windows declined foreground activation",
        ));
    }
    let focused = window_info(hwnd(window.window_id)?)?;
    if !focused.foreground {
        return Err(err(
            "foreground_denied",
            "Exact attached window did not become foreground",
        ));
    }
    Ok(focused)
}
pub fn execute(request: WorkerRequest) -> Result<Value> {
    unsafe {
        SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
    }
    if request.op == "probe" {
        let _automation = Automation::new()?;
        return Ok(
            json!({"protocol_version":1,"action_readback":true,"sensitive_action_hint":true,"platform":"windows","architecture":std::env::consts::ARCH,"accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"gdi_print_window","scope":"window","state":"not_tested"},"external_input":{"implementation":"unavailable","continuous":false,"qualification":"not_tested"},"qualification":"not_tested"}),
        );
    }
    let automation = Automation::new()?;
    match request.op.as_str() {
        "attach" => {
            let payload = request
                .attach
                .ok_or_else(|| err("invalid_request", "Attach payload required"))?;
            let window = attach(&payload)?;
            automation.root(&window)?;
            let window = if payload.focus {
                focus_window(&window)?
            } else {
                window
            };
            serde_json::to_value(window).map_err(|e| err("serialization", e.to_string()))
        }
        "focus" => {
            let window = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            serde_json::to_value(focus_window(&window)?)
                .map_err(|e| err("serialization", e.to_string()))
        }

        "observe" => {
            let expected = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let mut window = window_info(hwnd(expected.window_id)?)?;
            if window.process_identity != expected.process_identity {
                return Err(err(
                    "process_changed",
                    "Application process identity changed",
                ));
            }
            let tree_at_ms = now_ms();
            let walk1_started = Instant::now();
            let (nodes, complete) = automation.tree(&window)?;
            let tree_walk_1_ms = elapsed_ms(walk1_started);
            let settle_started = Instant::now();
            thread::sleep(Duration::from_millis(OBSERVE_SETTLE_MS));
            let settle_pause_ms = elapsed_ms(settle_started);
            let capture_started = Instant::now();
            let screenshot = capture(&window)?;
            let screenshot_capture_ms = elapsed_ms(capture_started);
            let after = window_info(hwnd(window.window_id)?)?;
            if after.process_identity != window.process_identity
                || !after.bounds.near(window.bounds, 0.0)
                || after.scale != window.scale
            {
                return Err(err(
                    "observation_inconsistent",
                    "Window geometry changed between accessibility and image capture",
                ));
            }
            let walk2_started = Instant::now();
            let (stable_nodes, stable_complete) = automation.tree(&window)?;
            let tree_walk_2_ms = elapsed_ms(walk2_started);
            if complete != stable_complete
                || state_fingerprint(&nodes)? != state_fingerprint(&stable_nodes)?
            {
                return Err(err(
                    "observation_inconsistent",
                    format!(
                        "Accessibility state changed between two scoped captures: {}",
                        state_difference(&nodes, &stable_nodes)
                    ),
                ));
            }
            window.foreground = after.foreground;
            serde_json::to_value(Observation {
                observation_id: String::new(),
                epoch: 0,
                captured_at_ms: now_ms(),
                tree_at_ms,
                surface: Surface::from(window),
                nodes,
                screenshot: Some(screenshot),
                complete,
                input_stamp: None,
                // No hardware admission guard on this platform.
                pointer_motion: false,
                truncated_reason: if complete {
                    None
                } else {
                    Some("node_or_depth_limit".into())
                },
                changed_rect: None,
                verified_t: None,
                heartbeat: false,
                timings: Some(ObservationTimings {
                    worker_spawn_ms: None,
                    tree_walk_1_ms: Some(tree_walk_1_ms),
                    settle_pause_ms: Some(settle_pause_ms),
                    screenshot_capture_ms: Some(screenshot_capture_ms),
                    tree_walk_2_ms: Some(tree_walk_2_ms),
                    sanitize_frame_ms: None,
                    resolve_ms: None,
                }),
            })
            .map_err(|e| err("serialization", e.to_string()))
        }
        "act" => {
            let window = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let action = request
                .action
                .ok_or_else(|| err("invalid_request", "Action required"))?;
            let target = request
                .target
                .ok_or_else(|| err("invalid_request", "Target required"))?;
            let expected_nodes = request
                .expected_nodes
                .ok_or_else(|| err("invalid_request", "Expected nodes required"))?;
            let expected_state = request
                .expected_state
                .ok_or_else(|| err("invalid_request", "Expected observation state required"))?;
            let receipt = match target {
                ResolvedTarget::Semantic { node } => act(
                    &automation,
                    &window,
                    &node,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    request.mode,
                )?,
                ResolvedTarget::Visual { visual } => visual_act(
                    &automation,
                    &window,
                    &visual,
                    &request
                        .visual_anchor
                        .ok_or_else(|| err("invalid_request", "Visual anchor required"))?,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    request.mode,
                )?,
            };
            serde_json::to_value(receipt).map_err(|e| err("serialization", e.to_string()))
        }
        _ => Err(err("unknown_operation", "Unknown native helper operation")),
    }
}

unsafe extern "system" fn overlay_wnd_proc(
    window: HWND,
    message: u32,
    wparam: WPARAM,
    lparam: LPARAM,
) -> LRESULT {
    unsafe { DefWindowProcW(window, message, wparam, lparam) }
}

/// The top and bottom of the monitor that shows most of `bounds`. A monitor above
/// the primary one has negative coordinates.
fn monitor_span(bounds: &Bounds) -> (i32, i32) {
    let rect = RECT {
        left: bounds.x.round() as i32,
        top: bounds.y.round() as i32,
        right: (bounds.x + bounds.width).round() as i32,
        bottom: (bounds.y + bounds.height).round() as i32,
    };
    let mut info = MONITORINFO {
        cbSize: size_of::<MONITORINFO>() as u32,
        ..Default::default()
    };
    unsafe {
        let monitor = MonitorFromRect(&rect, MONITOR_DEFAULTTONEAREST);
        if GetMonitorInfoW(monitor, &mut info).as_bool() {
            return (info.rcMonitor.top, info.rcMonitor.bottom);
        }
        let top = GetSystemMetrics(SM_YVIRTUALSCREEN);
        (top, top + GetSystemMetrics(SM_CYVIRTUALSCREEN))
    }
}

struct LayeredOverlay {
    hwnd: HWND,
}

impl LayeredOverlay {
    fn new() -> Result<Self> {
        let class_name: Vec<u16> = "ManviGuideOverlay\0".encode_utf16().collect();
        unsafe {
            let wc = WNDCLASSW {
                lpfnWndProc: Some(overlay_wnd_proc),
                lpszClassName: PCWSTR(class_name.as_ptr()),
                ..Default::default()
            };
            let _ = RegisterClassW(&wc);
            let hwnd = CreateWindowExW(
                WS_EX_LAYERED
                    | WS_EX_TRANSPARENT
                    | WS_EX_TOPMOST
                    | WS_EX_TOOLWINDOW
                    | WS_EX_NOACTIVATE,
                PCWSTR(class_name.as_ptr()),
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
            // Color key pure magenta (0x00FF00FF) as fully transparent interior.
            let overlay = Self { hwnd };
            SetLayeredWindowAttributes(hwnd, COLORREF(0x00FF_00FF), 255, LWA_COLORKEY)
                .map_err(native)?;
            // Exclude overlay from screen capture so Observe never sees it.
            SetWindowDisplayAffinity(hwnd, WDA_EXCLUDEFROMCAPTURE).map_err(native)?;
            Ok(overlay)
        }
    }

    fn show(&self, frame: &OverlayFrame) -> Result<()> {
        let OverlayFrame { label, rgb, .. } = frame;
        let [r, g, b] = rgb.map(u32::from);
        let mut tint = COLORREF(b << 16 | g << 8 | r);
        if tint == COLORREF(0x00FF_00FF) {
            // The window's transparent color key.
            tint = COLORREF(0x00FE_00FF);
        }
        let ink = COLORREF(if r * 3 + g * 6 + b > 1_280 {
            0x0011_1111
        } else {
            0x00FF_FFFF
        });
        const LABEL_HEIGHT: i32 = 22;
        let label_h = if label.is_empty() { 0 } else { LABEL_HEIGHT };
        let (top, bottom) = monitor_span(&frame.bounds);
        let layout = frame.layout(LABEL_HEIGHT, top, bottom);
        let (w, h) = (layout.width, layout.height);
        unsafe {
            SetWindowPos(
                self.hwnd,
                Some(HWND_TOPMOST),
                layout.x,
                layout.y,
                w,
                h,
                SWP_NOACTIVATE | SWP_SHOWWINDOW,
            )
            .map_err(native)?;
            let _ = ShowWindow(self.hwnd, SW_SHOWNOACTIVATE);
            let dc = GetDC(Some(self.hwnd));
            if !dc.is_invalid() {
                let key_brush = CreateSolidBrush(COLORREF(0x00FF_00FF));
                let full = RECT {
                    left: 0,
                    top: 0,
                    right: w,
                    bottom: h,
                };
                FillRect(dc, &full, key_brush);
                let _ = DeleteObject(key_brush.into());
                let pen = CreatePen(PS_SOLID, 3, tint);
                let old_pen = SelectObject(dc, pen.into());
                let _ = Rectangle(
                    dc,
                    1,
                    layout.box_y + 1,
                    w - 1,
                    layout.box_y + layout.box_height - 1,
                );
                SelectObject(dc, old_pen);
                let _ = DeleteObject(pen.into());
                if label_h > 0 {
                    let bar_brush = CreateSolidBrush(tint);
                    let bar = RECT {
                        left: 0,
                        top: layout.label_y,
                        right: w,
                        bottom: layout.label_y + label_h,
                    };
                    FillRect(dc, &bar, bar_brush);
                    let _ = DeleteObject(bar_brush.into());
                    SetBkMode(dc, TRANSPARENT);
                    SetTextColor(dc, ink);
                    let mut wide: Vec<u16> = label.encode_utf16().take(128).collect();
                    let mut text_rect = RECT {
                        left: 4,
                        top: layout.label_y + 2,
                        right: w - 4,
                        bottom: layout.label_y + label_h,
                    };
                    let _ = DrawTextW(dc, &mut wide, &mut text_rect, Default::default());
                }
                let _ = ReleaseDC(Some(self.hwnd), dc);
            }
        }
        Ok(())
    }
}

impl Drop for LayeredOverlay {
    fn drop(&mut self) {
        unsafe {
            let _ = DestroyWindow(self.hwnd);
        }
    }
}

pub fn run_overlay_worker() -> Result<()> {
    unsafe {
        SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
    }
    // A top-level window must have its messages taken all the time: Windows calls one
    // that does not hung, and a broadcast sent to every window waits for it. So this
    // thread owns the window and only pumps, and another one reads commands.
    let mut message = MSG::default();
    let window_thread = unsafe {
        // Creates this thread's queue, so that no wake is posted before it exists.
        let _ = PeekMessageW(&mut message, None, WM_USER, WM_USER, PM_NOREMOVE);
        GetCurrentThreadId()
    };
    let (frames, incoming) = mpsc::channel::<(Option<OverlayFrame>, mpsc::Sender<Result<()>>)>();
    let commands = thread::spawn(move || {
        let served = serve_overlays(io::stdin().lock(), io::stdout(), |frame| {
            let stopped = || err("overlay_stopped", "The overlay window thread ended");
            let (reply, rendered) = mpsc::channel();
            frames.send((frame, reply)).map_err(|_| stopped())?;
            unsafe { PostThreadMessageW(window_thread, WM_APP, WPARAM(0), LPARAM(0)) }
                .map_err(native)?;
            rendered.recv().map_err(|_| stopped())?
        });
        let _ = unsafe { PostThreadMessageW(window_thread, WM_QUIT, WPARAM(0), LPARAM(0)) };
        served
    });
    let mut overlay: Option<LayeredOverlay> = None;
    let mut render = |frame: Option<OverlayFrame>| {
        let Some(frame) = frame else {
            overlay = None;
            return Ok(());
        };
        let window = match overlay.take() {
            Some(window) => window,
            None => LayeredOverlay::new()?,
        };
        window.show(&frame)?;
        overlay = Some(window);
        Ok(())
    };
    // Zero is WM_QUIT and -1 a failure; both end the pump.
    while unsafe { GetMessageW(&mut message, None, 0, 0) }.0 > 0 {
        if message.hwnd.is_invalid() && message.message == WM_APP {
            while let Ok((frame, reply)) = incoming.try_recv() {
                let _ = reply.send(render(frame));
            }
        } else {
            unsafe { DispatchMessageW(&message) };
        }
    }
    drop(incoming);
    commands
        .join()
        .map_err(|_| err("overlay_stopped", "The overlay command thread failed"))?
}

fn windows_key_input(
    vk: VIRTUAL_KEY,
    mut flags: windows::Win32::UI::Input::KeyboardAndMouse::KEYBD_EVENT_FLAGS,
) -> INPUT {
    // Navigation keys and the Windows key are extended keys. Without the flag
    // Windows takes them for the numeric keypad's, which cancels a held shift.
    if matches!(vk.0, 0x21..=0x28 | 0x2E | 0x5B) {
        flags |= KEYEVENTF_EXTENDEDKEY;
    }
    INPUT {
        r#type: INPUT_KEYBOARD,
        Anonymous: INPUT_0 {
            ki: KEYBDINPUT {
                wVk: vk,
                wScan: 0,
                dwFlags: flags,
                time: 0,
                dwExtraInfo: 0,
            },
        },
    }
}

fn windows_modifier_vk(token: &str) -> Result<VIRTUAL_KEY> {
    match token {
        "ctrl" => Ok(VIRTUAL_KEY(0x11)),  // VK_CONTROL
        "alt" => Ok(VIRTUAL_KEY(0x12)),   // VK_MENU
        "shift" => Ok(VIRTUAL_KEY(0x10)), // VK_SHIFT
        "meta" => Ok(VIRTUAL_KEY(0x5B)),  // VK_LWIN
        _ => Err(err(
            "invalid_action",
            "Unsupported key chord modifier token",
        )),
    }
}

fn windows_key_vk(token: &str) -> Result<VIRTUAL_KEY> {
    if token.len() == 1 {
        let b = token.as_bytes()[0];
        if b.is_ascii_lowercase() {
            return Ok(VIRTUAL_KEY(u16::from(b.to_ascii_uppercase())));
        }
        if b.is_ascii_digit() {
            return Ok(VIRTUAL_KEY(u16::from(b)));
        }
        let code = match b {
            b'+' | b'=' => 0xBB, // VK_OEM_PLUS
            b'-' => 0xBD,        // VK_OEM_MINUS
            b'[' => 0xDB,        // VK_OEM_4
            b']' => 0xDD,        // VK_OEM_6
            b'\\' => 0xDC,       // VK_OEM_5
            b';' => 0xBA,        // VK_OEM_1
            b'\'' => 0xDE,       // VK_OEM_7
            b',' => 0xBC,        // VK_OEM_COMMA
            b'.' => 0xBE,        // VK_OEM_PERIOD
            b'/' => 0xBF,        // VK_OEM_2
            b'`' => 0xC0,        // VK_OEM_3
            _ => return Err(err("invalid_action", "Unsupported key chord key token")),
        };
        return Ok(VIRTUAL_KEY(code));
    }
    let code = match token {
        "enter" => 0x0D,
        "tab" => 0x09,
        "escape" => 0x1B,
        "space" => 0x20,
        "backspace" => 0x08,
        "delete" => 0x2E,
        "up" => 0x26,
        "down" => 0x28,
        "left" => 0x25,
        "right" => 0x27,
        "home" => 0x24,
        "end" => 0x23,
        "page_up" => 0x21,
        "page_down" => 0x22,
        "f1" => 0x70,
        "f2" => 0x71,
        "f3" => 0x72,
        "f4" => 0x73,
        "f5" => 0x74,
        "f6" => 0x75,
        "f7" => 0x76,
        "f8" => 0x77,
        "f9" => 0x78,
        "f10" => 0x79,
        "f11" => 0x7A,
        "f12" => 0x7B,
        _ => return Err(err("invalid_action", "Unsupported key chord key token")),
    };
    Ok(VIRTUAL_KEY(code))
}
