//! UI Automation and Windows Graphics Capture (WGC/D3D11) are isolated in a
//! helper because providers may block.
use crate::{
    capture_checks,
    frame::{capture_window_wgc, wgc_available},
    gdi::print_window,
    identity::{format_process_identity, resolve_owner_pid},
    input_guard,
    overlay::is_guide_overlay,
    uia::{build_cache_request, reads_value},
};
use desktop_core::{
    ATTACH_SETTLE, Action, ActionKind, Attach, Bounds, CaptureSource, Delivery, DesktopError,
    InputStamp, MAX_DEPTH, MAX_IMAGE_PIXELS, MAX_NODES, Node, NodeHandle, PixelRect, Receipt,
    ReceiptTimings, ResolvedTarget, Result, Screenshot, SessionMode, TreeRead, VisualAnchor,
    VisualMatch, Window, WorkerRequest, background_text, bounded_utf16_text, check_chord_scope,
    check_unobscured, chord_key, chord_recipient, elapsed_ms, encode_screenshot, err,
    is_no_element, now_ms, observe_requested, read_back, revalidate_visual, same_target,
    settle_attach, validate_state,
};
use serde_json::{Value, json};
use std::{
    ffi::c_void,
    mem::size_of,
    thread,
    time::{Duration, Instant},
};
use windows::{
    Win32::{
        Foundation::{CloseHandle, FILETIME, HWND, LPARAM, POINT, RECT},
        Graphics::Dwm::{DWMWA_CLOAKED, DWMWA_EXTENDED_FRAME_BOUNDS, DwmGetWindowAttribute},
        System::{
            Com::{
                CLSCTX_INPROC_SERVER, COINIT_MULTITHREADED, CoCreateInstance, CoInitializeEx,
                CoUninitialize,
            },
            Threading::{
                GetProcessTimes, OpenProcess, PROCESS_NAME_WIN32,
                PROCESS_QUERY_LIMITED_INFORMATION, QueryFullProcessImageNameW,
            },
        },
        UI::{
            Accessibility::{
                CUIAutomation8, IUIAutomation, IUIAutomation2, IUIAutomationCacheRequest,
                IUIAutomationElement, IUIAutomationInvokePattern, IUIAutomationScrollPattern,
                IUIAutomationTogglePattern, IUIAutomationTreeWalker, IUIAutomationValuePattern,
                ScrollAmount_NoAmount, ScrollAmount_SmallDecrement, ScrollAmount_SmallIncrement,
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
                GetAsyncKeyState, INPUT, INPUT_0, INPUT_KEYBOARD, INPUT_MOUSE, KEYBD_EVENT_FLAGS,
                KEYBDINPUT, KEYEVENTF_EXTENDEDKEY, KEYEVENTF_KEYUP, KEYEVENTF_UNICODE,
                MOUSEEVENTF_ABSOLUTE, MOUSEEVENTF_LEFTDOWN, MOUSEEVENTF_LEFTUP, MOUSEEVENTF_MOVE,
                MOUSEEVENTF_VIRTUALDESK, MOUSEEVENTF_WHEEL, MOUSEINPUT, SendInput, VIRTUAL_KEY,
                VK_CONTROL, VK_DELETE, VK_DOWN, VK_LWIN, VK_MENU, VK_PRIOR, VK_RWIN, VK_SHIFT,
                VkKeyScanW,
            },
            WindowsAndMessaging::{
                EnumChildWindows, EnumWindows, GA_ROOT, GW_HWNDPREV, GetAncestor, GetClassNameW,
                GetForegroundWindow, GetSystemMetrics, GetWindow, GetWindowRect, GetWindowTextW,
                GetWindowThreadProcessId, IsIconic, IsWindowVisible, SM_CXVIRTUALSCREEN,
                SM_CYVIRTUALSCREEN, SM_XVIRTUALSCREEN, SM_YVIRTUALSCREEN, SetForegroundWindow,
                WindowFromPoint,
            },
        },
    },
    core::{BOOL, BSTR, Interface},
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
fn process_image_path(pid: u32) -> Result<String> {
    unsafe {
        let process = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid).map_err(native)?;
        let result = (|| -> Result<String> {
            let mut name = vec![0u16; 32_768];
            let mut length = name.len() as u32;
            QueryFullProcessImageNameW(
                process,
                PROCESS_NAME_WIN32,
                windows::core::PWSTR(name.as_mut_ptr()),
                &mut length,
            )
            .map_err(native)?;
            Ok(String::from_utf16_lossy(&name[..length as usize]))
        })();
        CloseHandle(process).map_err(native)?;
        result
    }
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
            Ok(format_process_identity(
                pid,
                created,
                &String::from_utf16_lossy(&name[..length as usize]),
            ))
        })();
        CloseHandle(process).map_err(native)?;
        result
    }
}

unsafe extern "system" fn collect_child_window(handle: HWND, param: LPARAM) -> BOOL {
    let children = unsafe { &mut *(param.0 as *mut Vec<(u32, String)>) };
    if children.len() >= 1024 {
        return false.into();
    }
    let mut pid = 0u32;
    unsafe {
        GetWindowThreadProcessId(handle, Some(&mut pid));
    }
    let mut class_buf = [0u16; 256];
    let len = unsafe { GetClassNameW(handle, &mut class_buf) };
    let class_name = String::from_utf16_lossy(&class_buf[..len.max(0) as usize]);
    children.push((pid, class_name));
    true.into()
}

fn effective_window_pid(handle: HWND) -> Result<u32> {
    let mut host_pid = 0u32;
    unsafe {
        GetWindowThreadProcessId(handle, Some(&mut host_pid));
    }
    if host_pid == 0 {
        return Ok(0);
    }
    let Ok(host_image) = process_image_path(host_pid) else {
        return Ok(host_pid);
    };
    if !crate::identity::is_application_frame_host(&host_image) {
        return Ok(host_pid);
    }
    let mut children = Vec::<(u32, String)>::new();
    let _ = unsafe {
        EnumChildWindows(
            Some(handle),
            Some(collect_child_window),
            LPARAM((&mut children as *mut Vec<(u32, String)>) as isize),
        )
    };
    let borrowed: Vec<(u32, &str)> = children
        .iter()
        .map(|(pid, cls)| (*pid, cls.as_str()))
        .collect();
    Ok(resolve_owner_pid(host_pid, &host_image, &borrowed))
}

fn is_cloaked(handle: HWND) -> bool {
    let mut cloaked: u32 = 0;
    let ok = unsafe {
        DwmGetWindowAttribute(
            handle,
            DWMWA_CLOAKED,
            (&mut cloaked as *mut u32).cast(),
            size_of::<u32>() as u32,
        )
        .is_ok()
    };
    ok && cloaked != 0
}

fn dwm_extended_bounds(handle: HWND) -> Result<RECT> {
    let mut rect = RECT::default();
    let dwm_ok = unsafe {
        DwmGetWindowAttribute(
            handle,
            DWMWA_EXTENDED_FRAME_BOUNDS,
            (&mut rect as *mut RECT).cast(),
            size_of::<RECT>() as u32,
        )
        .is_ok()
    };
    if !dwm_ok || rect.right <= rect.left || rect.bottom <= rect.top {
        unsafe {
            GetWindowRect(handle, &mut rect).map_err(native)?;
        }
    }
    Ok(rect)
}

fn window_info(handle: HWND) -> Result<Window> {
    unsafe {
        let pid = effective_window_pid(handle)?;
        if pid == 0
            || !IsWindowVisible(handle).as_bool()
            || IsIconic(handle).as_bool()
            || is_cloaked(handle)
        {
            return Err(err(
                "window_missing",
                "Window is hidden, minimized, cloaked, or unavailable",
            ));
        }
        let rect = dwm_extended_bounds(handle)?;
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
        let Ok(pid) = effective_window_pid(handle) else {
            continue;
        };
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
/// A provider that cannot answer is treated as a password field: its value is
/// not read.
fn cached_is_password(element: &IUIAutomationElement) -> bool {
    unsafe { element.CachedIsPassword() }.map_or(true, |b| b.as_bool())
}
struct Automation {
    client: IUIAutomation,
    walker: IUIAutomationTreeWalker,
    cache: IUIAutomationCacheRequest,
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
            let cache = build_cache_request(&client)?;
            Ok(Self {
                client,
                walker,
                cache,
                _apartment: apartment,
            })
        }
    }
    fn root(&self, window: &Window) -> Result<IUIAutomationElement> {
        unsafe {
            self.client
                .ElementFromHandleBuildCache(hwnd(window.window_id)?, &self.cache)
                .map_err(native)
        }
    }
    fn children(&self, element: &IUIAutomationElement) -> Result<Vec<IUIAutomationElement>> {
        unsafe {
            let mut children = Vec::new();
            let mut child = walked(
                self.walker
                    .GetFirstChildElementBuildCache(element, &self.cache),
            )?;
            while let Some(current) = child {
                if children.len() >= MAX_NODES {
                    return Err(err("node_limit", "Child array exceeds limit"));
                }
                child = walked(
                    self.walker
                        .GetNextSiblingElementBuildCache(&current, &self.cache),
                )?;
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
        ancestor_is_password: bool,
    ) -> Result<(Node, bool)> {
        unsafe {
            let control = element.CachedControlType().map_err(native)?;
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
            } else if control == UIA_MenuBarControlTypeId {
                "menu_bar"
            } else if control == UIA_MenuControlTypeId {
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
            let is_password = cached_is_password(element);
            let under_password = is_password || ancestor_is_password;
            let name = bounded_utf16_text(&element.CachedName().map_err(native)?)?;
            let identifier = bounded_utf16_text(&element.CachedAutomationId().map_err(native)?)?;
            let rect = element.CachedBoundingRectangle().map_err(native)?;
            // Like the value, the state is read when asked for and not cached.
            let toggle_state = element
                .GetCachedPatternAs::<IUIAutomationTogglePattern>(UIA_TogglePatternId)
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
            let value_pattern = element
                .GetCachedPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                .ok();
            let editable = match &value_pattern {
                Some(p) => !p.CachedIsReadOnly().map_err(native)?.as_bool(),
                None => false,
            };
            // ValuePattern.Value is strictly uncached and never read for
            // password fields or any descendant under a password field.
            let value = if reads_value(is_password, ancestor_is_password, value_pattern.is_some()) {
                value_pattern
                    .as_ref()
                    .map(|p| {
                        p.CurrentValue()
                            .map_err(native)
                            .and_then(|v| bounded_utf16_text(&v))
                    })
                    .transpose()?
            } else {
                None
            };
            let mut actions = Vec::new();
            if element
                .GetCachedPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
                .is_ok()
            {
                actions.push("press".into());
            }
            if editable {
                actions.extend(["set_value".into(), "type_text".into()]);
            }
            Ok((
                Node {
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
                    enabled: element.CachedIsEnabled().map_err(native)?.as_bool(),
                    editable,
                    actions,
                    handle: NodeHandle::os_path(path),
                    secure: under_password,
                    source: None,
                    toggle_state,
                    focused: element.CachedHasKeyboardFocus().map_err(native)?.as_bool(),
                },
                under_password,
            ))
        }
    }
    fn walk(
        &self,
        element: &IUIAutomationElement,
        path: Vec<u32>,
        parent: Option<String>,
        ancestor_is_password: bool,
        nodes: &mut Vec<Node>,
        complete: &mut bool,
    ) -> Result<()> {
        if path.len() > MAX_DEPTH || nodes.len() >= MAX_NODES {
            *complete = false;
            return Ok(());
        }
        let id = format!("n{}", nodes.len());
        let (node, under_password) = self.describe(
            element,
            path.clone(),
            id.clone(),
            parent,
            ancestor_is_password,
        )?;
        nodes.push(node);
        for (index, child) in self.children(element)?.into_iter().enumerate() {
            let mut next = path.clone();
            next.push(index as u32);
            self.walk(
                &child,
                next,
                Some(id.clone()),
                under_password,
                nodes,
                complete,
            )?;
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
        self.walk(&root, vec![], None, false, &mut nodes, &mut complete)?;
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
        let mut ancestor_is_password = cached_is_password(&element);
        for index in path {
            element = self
                .children(&element)?
                .into_iter()
                .nth(*index as usize)
                .ok_or_else(|| err("target_missing", "Target path disappeared"))?;
            if cached_is_password(&element) {
                ancestor_is_password = true;
            }
        }
        let (fresh, _) = self.describe(
            &element,
            path.to_vec(),
            node.id.clone(),
            node.parent.clone(),
            ancestor_is_password,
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
fn unobscured(window: &Window) -> Result<()> {
    let target = hwnd(window.window_id)?;
    let mut above_bounds = Vec::new();
    let mut current = target;
    let mut steps = 0usize;
    loop {
        if steps >= 8192 {
            return Err(err(
                "visibility_unknown",
                "Window Z-order traversal exceeded bound",
            ));
        }
        steps += 1;
        let Ok(prev) = (unsafe { GetWindow(current, GW_HWNDPREV) }) else {
            break;
        };
        if prev.0.is_null() || prev == current {
            break;
        }
        current = prev;
        if current == target {
            continue;
        }
        unsafe {
            if !IsWindowVisible(current).as_bool()
                || IsIconic(current).as_bool()
                || is_cloaked(current)
                || is_guide_overlay(current)
            {
                continue;
            }
            // Visible frame, not GetWindowRect: a neighbour's invisible resize
            // border covers nothing.
            let Ok(rect) = dwm_extended_bounds(current) else {
                continue;
            };
            let b = Bounds {
                x: rect.left as f64,
                y: rect.top as f64,
                width: (rect.right - rect.left) as f64,
                height: (rect.bottom - rect.top) as f64,
            };
            if b.valid() {
                above_bounds.push(b);
            }
        }
    }
    check_unobscured(window.bounds, above_bounds)
}

fn capture(window: &Window) -> Result<Screenshot> {
    unobscured(window)?;
    let handle = hwnd(window.window_id)?;
    let width = window.bounds.width.max(0.0).round() as u32;
    let height = window.bounds.height.max(0.0).round() as u32;
    if width == 0 || height == 0 || width as usize * height as usize > MAX_IMAGE_PIXELS {
        return Err(err("image_limit", "Invalid screenshot dimensions"));
    }
    let frame = if wgc_available() {
        capture_window_wgc(handle, width, height)?
    } else {
        // PrintWindow draws the whole window rectangle, whose invisible resize
        // borders are outside the bounds reported for the window.
        let mut outer = RECT::default();
        unsafe { GetWindowRect(handle, &mut outer) }.map_err(native)?;
        print_window(
            handle,
            outer.right.saturating_sub(outer.left),
            outer.bottom.saturating_sub(outer.top),
        )?
        .crop(PixelRect {
            x: (window.bounds.x as i32).saturating_sub(outer.left).max(0) as u32,
            y: (window.bounds.y as i32).saturating_sub(outer.top).max(0) as u32,
            width,
            height,
        })?
    };
    unobscured(window)?;
    let rgba = frame.to_rgba()?;
    capture_checks::verify_non_blank_rgba(&rgba)?;
    encode_screenshot(width, height, rgba)
}

/// Live Win32/UIA reads backing `desktop_core::settle_attach` and
/// `desktop_core::observe_bracketed`.
struct LiveSource<'a> {
    automation: &'a Automation,
    window_id: u64,
}

impl CaptureSource for LiveSource<'_> {
    fn window(&mut self) -> Result<Window> {
        window_info(hwnd(self.window_id)?)
    }
    fn tree(&mut self, window: &Window) -> Result<TreeRead> {
        let fresh = window_info(hwnd(window.window_id)?)?;
        if fresh.process_identity != window.process_identity {
            return Err(err(
                "process_changed",
                "Application process identity changed",
            ));
        }
        let (nodes, complete) = self.automation.tree(&fresh)?;
        Ok(TreeRead {
            nodes,
            complete,
            foreground: fresh.foreground,
        })
    }
    fn image(&mut self, window: &Window) -> Result<(Window, Screenshot)> {
        let screenshot = capture(window)?;
        let captured = window_info(hwnd(window.window_id)?)?;
        Ok((captured, screenshot))
    }
    fn now_ms(&self) -> u64 {
        now_ms()
    }
    fn pause_ms(&mut self, ms: u64) {
        thread::sleep(Duration::from_millis(ms));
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

/// The baseline after input this helper sent. `SendInput` moves the last-input
/// tick exactly like a person does, so without a new baseline the next
/// observation would refuse our own click as external interaction. The input is
/// already delivered here, so a failure is uncertain, never "not sent".
fn own_input_baseline() -> Result<InputStamp> {
    input_guard::snapshot().map_err(DesktopError::uncertain)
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
        let root = GetAncestor(hit, GA_ROOT);
        let pid = effective_window_pid(root).unwrap_or(0);
        if hit.0.is_null() || pid != window.pid || root != expected {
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
    expected_input: &InputStamp,
    mode: SessionMode,
) -> Result<Receipt> {
    input_guard::check(expected_input)?;
    let fresh = window_info(hwnd(window.window_id)?)?;
    if fresh.process_identity != window.process_identity
        || !fresh.bounds.near(window.bounds, 0.0)
        || fresh.scale != window.scale
        || (mode != SessionMode::DryRun && !fresh.foreground)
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
    let (x, y) = revalidate_visual(&fresh, &image, expected_nodes, anchor, visual, action)?;
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action));
    }
    visual_recipient(&fresh, x, y)?;
    let events = pointer_events(x, y, &ActionKind::Click, None)?;
    let dispatched_at_ms = now_ms();
    let dispatch_started = Instant::now();
    input_guard::check(expected_input)?;
    send(&events[..1])?;
    // SendInput updates Win32 GetLastInputInfo, so re-baseline immediately
    // after our own pointer move and verify no intervening input arrives
    // before dispatching the click.
    let after_move_input = input_guard::snapshot().map_err(DesktopError::uncertain)?;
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
    revalidate_visual(&after_move, &image, expected_nodes, anchor, visual, action)
        .map_err(DesktopError::uncertain)?;
    visual_recipient(&after_move, x, y).map_err(DesktopError::uncertain)?;
    input_guard::check(&after_move_input).map_err(DesktopError::uncertain)?;
    send(&events[1..])?;
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: false,
        // Windows GetLastInputInfo refuses every tick change rather than
        // distinguishing bare pointer motion.
        pointer_motion: false,
        input_stamp: Some(own_input_baseline()?),
        script_result: None,
        timings: ReceiptTimings::dispatched(dispatch_started),
        readback: None,
    })
}

/// Typing and scrolling through UI Automation alone.
fn act_in_background(
    automation: &Automation,
    element: &IUIAutomationElement,
    target: &Node,
    action: &Action,
    expected_input: &InputStamp,
) -> Result<()> {
    match action.kind {
        ActionKind::TypeText => {
            // A password field answers with an empty value, which would then
            // replace what is in it.
            let pattern = unsafe {
                element.GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
            }
            .ok()
            .filter(|p| {
                !target.secure && unsafe { p.CurrentIsReadOnly() }.is_ok_and(|r| !r.as_bool())
            })
            .ok_or_else(|| {
                err(
                    "foreground_mismatch",
                    "Background typing needs an editable field that is not a password",
                )
            })?;
            let existing = bounded_utf16_text(&unsafe { pattern.CurrentValue() }.map_err(native)?)?;
            let text = BSTR::from(background_text(Some(existing), action.text.as_deref())?);
            input_guard::check(expected_input)?;
            unsafe { pattern.SetValue(&text) }.map_err(|e| native(e).uncertain())
        }
        ActionKind::Scroll => {
            input_guard::check(expected_input)?;
            scroll_in_background(automation, element, action.scroll_y.unwrap_or(0))
        }
        _ => Err(err(
            "foreground_mismatch",
            "A background session cannot use the pointer",
        )),
    }
}

/// Scrolls the nearest container that scrolls vertically.
fn scroll_in_background(
    automation: &Automation,
    element: &IUIAutomationElement,
    lines: i32,
) -> Result<()> {
    let amount = if lines < 0 {
        ScrollAmount_SmallIncrement
    } else {
        ScrollAmount_SmallDecrement
    };
    let mut cursor = Some(element.clone());
    for _ in 0..8 {
        let Some(current) = cursor else {
            break;
        };
        let pattern = unsafe {
            current.GetCurrentPatternAs::<IUIAutomationScrollPattern>(UIA_ScrollPatternId)
        }
        .ok()
        .filter(|p| unsafe { p.CurrentVerticallyScrollable() }.is_ok_and(|v| v.as_bool()));
        if let Some(pattern) = pattern {
            for _ in 0..lines.unsigned_abs() {
                unsafe { pattern.Scroll(ScrollAmount_NoAmount, amount) }
                    .map_err(|e| native(e).uncertain())?;
            }
            return Ok(());
        }
        cursor = walked(unsafe { automation.walker.GetParentElement(&current) })?;
    }
    Err(err(
        "foreground_mismatch",
        "A background scroll needs UI Automation scroll support",
    ))
}

#[allow(clippy::too_many_arguments)]
fn act(
    automation: &Automation,
    window: &Window,
    target: &Node,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
    mode: SessionMode,
) -> Result<Receipt> {
    input_guard::check(expected_input)?;
    action.validate()?;
    if matches!(action.kind, ActionKind::KeyChord) {
        check_chord_scope(
            action.modifiers.as_deref().unwrap_or_default(),
            chord_key(action.key.as_deref())?,
        )?;
    }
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
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action));
    }
    let dispatched_at_ms = now_ms();
    let dispatch_started = Instant::now();
    let background = mode == SessionMode::Background;
    let physical = !background
        && matches!(
            action.kind,
            ActionKind::TypeText | ActionKind::Click | ActionKind::Scroll | ActionKind::KeyChord
        );
    unsafe {
        match action.kind {
            ActionKind::Press => {
                input_guard::check(expected_input)?;
                element
                    .GetCurrentPatternAs::<IUIAutomationInvokePattern>(UIA_InvokePatternId)
                    .map_err(native)?
                    .Invoke()
                    .map_err(|e| native(e).uncertain())?;
            }
            ActionKind::SetValue => {
                let text = BSTR::from(
                    action
                        .text
                        .as_deref()
                        .ok_or_else(|| err("invalid_action", "Text required"))?,
                );
                input_guard::check(expected_input)?;
                element
                    .GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
                    .map_err(native)?
                    .SetValue(&text)
                    .map_err(|e| native(e).uncertain())?;
            }
            ActionKind::TypeText | ActionKind::Click | ActionKind::Scroll if background => {
                act_in_background(automation, &element, target, action, expected_input)?;
            }
            ActionKind::DomQuery
            | ActionKind::DomWrite
            | ActionKind::DomReadback
            | ActionKind::DomFrameState => {
                return Err(err(
                    "unsupported_action",
                    "DOM actions require a browser DOM adapter",
                ));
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
                    input_guard::check(expected_input)?;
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
                    let events = pointer_events(x, y, &action.kind, action.scroll_y)?;
                    input_guard::check(expected_input)?;
                    send(&events)?;
                }
            }
            ActionKind::RunCommand | ActionKind::RunScript | ActionKind::EvalBrowserScript => {
                return Err(err("invalid_action", "Scripts run in the sandbox only"));
            }
            ActionKind::KeyChord => {
                if background
                    || !fresh.foreground
                    || GetForegroundWindow() != hwnd(window.window_id)?
                {
                    return Err(err(
                        "foreground_mismatch",
                        "A key chord requires the exact foreground window",
                    ));
                }
                let events = chord_events(
                    action.modifiers.as_deref().unwrap_or_default(),
                    chord_key(action.key.as_deref())?,
                )?;
                chord_recipient(
                    target,
                    element.CurrentHasKeyboardFocus().map_err(native)?.as_bool(),
                )?;
                // Whatever the person holds down would become part of the chord.
                if [VK_SHIFT, VK_CONTROL, VK_MENU, VK_LWIN, VK_RWIN]
                    .into_iter()
                    .any(|key| GetAsyncKeyState(i32::from(key.0)) < 0)
                {
                    return Err(err(
                        "keyboard_busy",
                        "Modifiers are held; the key chord is refused",
                    ));
                }
                input_guard::check(expected_input)?;
                if let Err(failure) = send(&events) {
                    // A partial insertion must not leave keys held down. The
                    // second half of the events releases them all.
                    let _released = send(&events[events.len() / 2..]);
                    return Err(failure);
                }
            }
        }
    }
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: false,
        pointer_motion: false,
        input_stamp: if physical {
            Some(own_input_baseline()?)
        } else {
            None
        },
        script_result: None,
        timings: ReceiptTimings::dispatched(dispatch_started),
        readback: None,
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
    let started = Instant::now();
    unsafe {
        SetThreadDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);
    }
    if request.op == "probe" {
        let _automation = Automation::new()?;
        let guard_state = if input_guard::snapshot().is_ok() {
            "available"
        } else {
            "unavailable"
        };
        let capture_backend = if wgc_available() {
            "wgc_d3d11"
        } else {
            "gdi_print_window"
        };
        return Ok(json!({
            "protocol_version": 1,
            "action_readback": true,
            "sensitive_action_hint": true,
            "platform": "windows",
            "ocr": {"backend": "windows_media_ocr", "state": if crate::ocr::WindowsOcrEngine::is_available() { "available" } else { "unavailable" }},
            "architecture": std::env::consts::ARCH,
            "accessibility": {
                "backend": "uia",
                "state": "available"
            },
            "screen_capture": {
                "backend": capture_backend,
                "scope": "window",
                "state": "not_tested",
                "pre_encode_password_masking": true
            },
            "external_input": {
                "implementation": "bounded_last_input_tick",
                "state": guard_state,
                "hardware_qualification": "not_tested",
                "synthetic_sources": "unclassified",
                "continuous": false,
                "stored_data": "timestamp_only"
            },
            "qualification": "not_tested"
        }));
    }
    let automation = Automation::new()?;
    match request.op.as_str() {
        "attach" => {
            let payload = request
                .attach
                .ok_or_else(|| err("invalid_request", "Attach payload required"))?;
            let window = attach(&payload)?;
            automation.root(&window)?;
            let mut window = if payload.focus {
                focus_window(&window)?
            } else {
                window
            };
            let settled = settle_attach(
                &mut LiveSource {
                    automation: &automation,
                    window_id: window.window_id,
                },
                &window,
                ATTACH_SETTLE,
                payload.focus,
            )?;
            window.foreground = settled.foreground;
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
            let input_stamp = input_guard::snapshot()?;
            if let Some(expected) = request.expected_input.as_ref() {
                input_guard::compare(expected, &input_stamp)?;
            }
            let expected = request
                .window
                .as_ref()
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let mut observation = observe_requested(
                &mut LiveSource {
                    automation: &automation,
                    window_id: expected.window_id,
                },
                &crate::ocr::WindowsOcrEngine,
                &request,
            )?;
            input_guard::check(&input_stamp)?;
            observation.input_stamp = Some(input_stamp);
            serde_json::to_value(observation).map_err(|e| err("serialization", e.to_string()))
        }
        "act" => {
            let expected_input = request.expected_input.ok_or_else(|| {
                err(
                    "input_guard_missing",
                    "External-input admission baseline required",
                )
            })?;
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
            request.mode.admit(&target)?;
            let mut receipt = match &target {
                ResolvedTarget::Semantic { node } => act(
                    &automation,
                    &window,
                    node,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    &expected_input,
                    request.mode,
                )?,
                ResolvedTarget::Visual { visual } => visual_act(
                    &automation,
                    &window,
                    visual,
                    &request
                        .visual_anchor
                        .ok_or_else(|| err("invalid_request", "Visual anchor required"))?,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    &expected_input,
                    request.mode,
                )?,
            };
            read_back(
                &mut LiveSource {
                    automation: &automation,
                    window_id: window.window_id,
                },
                &window,
                &expected_nodes,
                &target,
                &action,
                elapsed_ms(started),
                &mut receipt,
            );
            serde_json::to_value(receipt).map_err(|e| err("serialization", e.to_string()))
        }
        _ => Err(err("unknown_operation", "Unknown native helper operation")),
    }
}

/// The key and shift state that type a character on the current layout.
fn character_key(character: u8) -> Result<(VIRTUAL_KEY, bool)> {
    let [low, state] = unsafe { VkKeyScanW(u16::from(character)) }.to_le_bytes();
    // Neither -1 (no such key) nor anything that takes Ctrl or Alt as well.
    if state > 1 {
        return Err(err(
            "keyboard_mapping_unavailable",
            "The current keyboard layout has no key for this chord",
        ));
    }
    Ok((VIRTUAL_KEY(u16::from(low)), state == 1))
}

fn chord_events(modifiers: &[String], key: &str) -> Result<Vec<INPUT>> {
    let mut held = Vec::with_capacity(modifiers.len() + 1);
    for modifier in modifiers {
        held.push(match modifier.as_str() {
            "ctrl" => VK_CONTROL,
            "alt" => VK_MENU,
            "shift" => VK_SHIFT,
            _ => return Err(err("invalid_action", "Unsupported key chord modifier")),
        });
    }
    let key = if let [character] = key.as_bytes() {
        let (key, shifted) = character_key(*character)?;
        if shifted && !held.contains(&VK_SHIFT) {
            held.push(VK_SHIFT);
        }
        key
    } else {
        named_key(key)?
    };
    let event = |key: VIRTUAL_KEY, up: bool| {
        let mut flags = KEYBD_EVENT_FLAGS::default();
        if up {
            flags |= KEYEVENTF_KEYUP;
        }
        // Without this the navigation keys are those of the numeric keypad,
        // which type digits or cancel a held shift.
        if (VK_PRIOR.0..=VK_DOWN.0).contains(&key.0) || key == VK_DELETE {
            flags |= KEYEVENTF_EXTENDEDKEY;
        }
        INPUT {
            r#type: INPUT_KEYBOARD,
            Anonymous: INPUT_0 {
                ki: KEYBDINPUT {
                    wVk: key,
                    dwFlags: flags,
                    ..KEYBDINPUT::default()
                },
            },
        }
    };
    let down = held.iter().chain([&key]).map(|k| event(*k, false));
    let up = held.iter().chain([&key]).rev().map(|k| event(*k, true));
    Ok(down.chain(up).collect())
}

fn named_key(token: &str) -> Result<VIRTUAL_KEY> {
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
